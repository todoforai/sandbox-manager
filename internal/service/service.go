package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/todoforai/sandbox-manager/internal/backend"
	"github.com/todoforai/sandbox-manager/internal/config"
	"github.com/todoforai/sandbox-manager/internal/sshrelay"
	"github.com/todoforai/sandbox-manager/internal/store"
	"github.com/todoforai/sandbox-manager/internal/userhome"
	"github.com/todoforai/sandbox-manager/internal/vm"
)

var (
	ErrQuota      = errors.New("user already has an active sandbox")
	ErrAnonymous  = errors.New("anonymous users cannot create VM sandboxes")
	ErrNotFound   = errors.New("sandbox not found")
	ErrForbidden  = errors.New("forbidden")
	ErrBadRequest = errors.New("bad request")
	ErrDiskFull   = errors.New("host disk capacity reached")
	ErrCapacity   = errors.New("host VM capacity reached")
	ErrSSH        = errors.New("cloud SSH unavailable")
	ErrConflict   = errors.New("conflict")
)

const enrollTTLSec = 300

// maxDiskPercent is the data-filesystem usage at/above which Create is refused,
// leaving headroom so the host never fills (which corrupts home.img writes).
const maxDiskPercent = 90

// Service is the transport-agnostic business logic: auth/quota decisions,
// then delegate VM lifecycle to vm.Manager and persistence to store.Store.
type Service struct {
	cfg              *config.Config
	store            *store.Store
	vm               vmManager
	homes            *userhome.Store
	backend          *backend.Client
	ssh              *sshrelay.Relay // nil unless SSH_PUBLIC_HOST + port range are set
	sshPrep          sync.Map        // sandbox id -> *sync.Mutex, serializes PrepareSSH per VM
	admissionMu      sync.Mutex      // guards pendingCreates and the admission check
	pendingCreates   int             // admitted creates whose VM hasn't finished booting
	pendingMiB       uint64          // their memory, at real size
	capacityRejected atomic.Uint64
	userLocks        sync.Map // user id -> chan struct{} (cap 1): Create, AbsorbPrivate, Delete*Data
}

// lockUser serializes one user's disk-touching operations (create, absorb,
// data deletion) across all their slots. Waits until ctx ends.
func (s *Service) lockUser(ctx context.Context, userID string) (unlock func(), err error) {
	v, _ := s.userLocks.LoadOrStore(userID, make(chan struct{}, 1))
	ch := v.(chan struct{})
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// vmManager keeps lifecycle recovery testable without a live containerd host.
type vmManager interface {
	Create(context.Context, vm.Spec) (*vm.Created, error)
	Delete(context.Context, string) error
	IsLive(context.Context, string) vm.Liveness
	GuestLogTail(string, int) string
	Exec(context.Context, string, []string) ([]byte, int, error)
	CleanupStopped(context.Context) (int, error)
	RunningCount(context.Context) (int, error)
}

func New(cfg *config.Config, st *store.Store, mgr *vm.Manager, homes *userhome.Store, be *backend.Client, ssh *sshrelay.Relay) *Service {
	return &Service{cfg: cfg, store: st, vm: mgr, homes: homes, backend: be, ssh: ssh}
}

// Create enforces per-slot quota (one active sandbox per (user, org) pair) and anonymity, mints an
// enrollment token, ensures the user's home.img, boots the microVM, and
// records it. The whole flow is linear because containerd owns recovery.
//
// absorbPrivate (admin, team slot only) verifies the private disk was already
// absorbed. Only the absorb endpoint may move it, so the caller can reconcile records before boot.
func (s *Service) Create(ctx context.Context, id store.Identity, template, size, orgID string, res vm.Resources, absorbPrivate bool) (*store.Sandbox, error) {
	if id.IsAnonymous {
		return nil, ErrAnonymous
	}
	if !userhome.ValidID(id.UserID) {
		return nil, fmt.Errorf("%w: invalid user_id", ErrBadRequest)
	}
	if orgID != "" && !userhome.ValidID(orgID) {
		return nil, fmt.Errorf("%w: invalid org_id", ErrBadRequest)
	}
	if absorbPrivate && (orgID == "" || !id.IsAdmin()) {
		return nil, fmt.Errorf("%w: absorb_private needs admin and org_id", ErrBadRequest)
	}
	unlock, err := s.lockUser(ctx, id.UserID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	// Once the private slot is absorbed (fenced, even without a disk), a
	// private VM would start a fresh disk that a later absorb can't take.
	// An unfinished absorb must not boot either slot on a half-moved disk.
	if err := s.homes.ValidateCreate(id.UserID, orgID, absorbPrivate); err != nil {
		return nil, homeError(err)
	}
	// Refuse new VMs once the data filesystem is ≥90% full, so provisioning
	// stops before the host fills (a full disk corrupts in-flight home.img
	// writes and wedges every VM). Fail closed — a safety cap that can't read
	// the disk shouldn't wave creates through. Checked before reserving the
	// slot so a rejected create leaves no state behind.
	if used, err := diskUsagePercent(s.cfg.UserHomesDir); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDiskFull, err)
	} else if used >= maxDiskPercent {
		return nil, fmt.Errorf("%w: %d%% used", ErrDiskFull, used)
	}

	// Host-wide admission: the lock covers only the capacity check + pending
	// reservation, never the VM boot, so one slow/stuck create can't block
	// every other create. STOPPED-orphan cleanup runs in ReconcileLoop.
	res = res.Clamp()
	release, err := s.admit(ctx, uint64(vm.MemoryFor(size, res)))
	if err != nil {
		s.capacityRejected.Add(1)
		return nil, err
	}
	defer release()

	// Bound the whole boot so a wedged containerd/CNI/pull call can't pin the
	// pending slot (and a user's quota slot) forever. Comfortably above a
	// worst-case cold-pull create. Cleanup on the error paths must still run
	// after this deadline fires (or the client disconnects), so it gets its
	// own short context detached from the create's cancellation — otherwise a
	// timed-out create could fail to release the user's quota slot, leaking it
	// with no sandbox record for reconcile to find.
	ctx, cancel := context.WithTimeout(ctx, createTimeout)
	defer cancel()
	cleanupCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	}
	if absorbPrivate {
		if _, err := s.absorbPrivateLocked(ctx, id.UserID, orgID, false); err != nil {
			return nil, err
		}
	}
	if size == "" {
		size = "medium"
	}
	sid := newID()
	deviceName := deviceNameFor(id.UserID, orgID)

	sb := &store.Sandbox{
		ID:           sid,
		UserID:       id.UserID,
		OrgID:        orgID,
		Template:     template,
		Size:         size,
		Kind:         "vm",
		State:        store.StateCreating,
		CostPerMin:   costPerMinute(size),
		Resources:    res,
		CreatedAt:    store.NowMillis(),
		LastActivity: store.NowMillis(),
	}

	// Atomic one-per-user gate. If the user already holds the slot, reject
	// before doing any expensive work. Released on every failure path below
	// and on delete.
	ok, err := s.store.ReserveUserSlot(ctx, sb)
	if err != nil {
		return nil, err
	}
	if !ok {
		// Slot is held. Self-heal the common "Recover hosted desktop" case:
		// the holder may be a dead sandbox (VM died, reconcile hasn't run, or
		// it's stuck in creating/terminating) — a real quota only counts a
		// LIVE VM. Reconcile any non-live holders (delete + release), then
		// retry the reservation once. Only a genuinely live VM yields ErrQuota.
		s.reconcileUserSlot(ctx, id.UserID, orgID)
		if ok, err = s.store.ReserveUserSlot(ctx, sb); err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrQuota
		}
	}
	releaseSlot := func() {
		rctx, rcancel := cleanupCtx()
		defer rcancel()
		if err := s.store.ReleaseUserSlot(rctx, id.UserID, sid, orgID); err != nil {
			log.Printf("create %s: release user slot %s: %v", sid, store.SlotKey(id.UserID, orgID), err)
		}
	}

	failCreate := func(err error) {
		sb.State = store.StateError
		sb.Error = err.Error()
		rctx, rcancel := cleanupCtx()
		defer rcancel()
		if putErr := s.store.Put(rctx, sb); putErr != nil {
			log.Printf("create %s: persist error: %v", sid, putErr)
		}
		releaseSlot()
	}

	// Held through vm.Create (the loop attach): a backup copy never overlaps a
	// create, resize or attach of this image (see userhome.LockSlot).
	unlockHome, err := s.homes.LockSlot(ctx, id.UserID, orgID)
	if err != nil {
		failCreate(err)
		return nil, fmt.Errorf("lock home disk: %w", err)
	}
	defer unlockHome()
	if err := s.homes.ValidateCreate(id.UserID, orgID, absorbPrivate); err != nil {
		failCreate(err)
		return nil, homeError(err)
	}

	// An explicit smaller disk is a request to shrink back: done only when the
	// files fit, otherwise the disk stays and the record reports its real size.
	if res.DiskMiB > 0 {
		if err := s.homes.ShrinkDiskFor(id.UserID, orgID, max(diskSizeMiBForTier(size), res.DiskMiB)); err != nil {
			if errors.Is(err, userhome.ErrInUse) {
				failCreate(err)
				return nil, homeError(err)
			}
			log.Printf("create %s: shrink home disk: %v", sid, err)
		}
	}
	homeImg, err := s.homes.EnsureDiskFor(id.UserID, orgID, max(diskSizeMiBForTier(size), res.DiskMiB))
	if err != nil {
		failCreate(err)
		return nil, homeError(err)
	}
	sb.DiskMiB = s.homes.DiskMiBFor(id.UserID, orgID)
	// NOTE: the token has a short TTL (enrollTTLSec) and is minted before
	// vm.Create — which includes the image pull. On a cold pull this can eat
	// into the redeem window; if that proves flaky in practice, pull/cache the
	// image before minting. Left simple until a live run shows it matters.
	token, err := s.backend.MintEnrollToken(ctx, id.UserID, sid, orgID, enrollTTLSec)
	if err != nil {
		failCreate(err)
		return nil, fmt.Errorf("mint enroll token: %w", err)
	}

	created, err := s.vm.Create(ctx, vm.Spec{
		ID: sid, UserID: id.UserID, OrgID: orgID, Template: template, Size: size, Resources: res,
		EnrollToken: token, HomeImg: homeImg, DeviceName: deviceName,
	})
	if err != nil {
		failCreate(err)
		return nil, err
	}

	sb.State = store.StateRunning
	sb.IPAddress = created.IP
	sb.LastActivity = store.NowMillis()
	if err := s.store.PutRunning(ctx, sb); err != nil {
		// We have a running VM we can't record — don't leak it. Tear it down
		// best-effort and free the slot, then surface the error. Teardown gets
		// a fresh context: the create's may already be expired here.
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		if err := s.finishTeardown(rctx, sb); err != nil {
			log.Printf("create %s: cleanup after persist failure: %v", sid, err)
		}
		rcancel()
		return nil, fmt.Errorf("persist running sandbox: %w", err)
	}
	s.store.IncCreated(ctx)
	return sb, nil
}

func (s *Service) Get(ctx context.Context, id store.Identity, sandboxID string) (*store.Sandbox, error) {
	sb, err := s.store.Get(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if sb == nil {
		return nil, ErrNotFound
	}
	if !id.IsAdmin() && sb.UserID != id.UserID {
		return nil, ErrForbidden
	}
	sb.SSHConnections = s.ssh.Connections(sb.ID)
	return sb, nil
}

// AttachDevice records the bridge's enrolled device on the sandbox. Called by
// the backend (admin) right after a successful enroll redeem; persisting via
// store.Put republishes the record on sandbox:events:<userId> so the backend's
// SandboxEventSubscriber can promote the device to the user's primary. The
// device_id also lets the backend find the VM that belongs to a device.
func (s *Service) AttachDevice(ctx context.Context, id store.Identity, sandboxID, deviceID string) error {
	if !id.IsAdmin() {
		return ErrForbidden
	}
	sb, err := s.store.Get(ctx, sandboxID)
	if err != nil {
		return err
	}
	if sb == nil {
		return ErrNotFound
	}
	sb.DeviceID = deviceID
	sb.LastActivity = store.NowMillis()
	return s.store.Put(ctx, sb)
}

func (s *Service) List(ctx context.Context, id store.Identity) ([]*store.Sandbox, error) {
	userID := id.UserID
	if id.IsAdmin() {
		userID = id.ScopeUserID // "" = all users
	}
	list, err := s.store.List(ctx, userID)
	if err != nil {
		return nil, err
	}
	// Reflect VM liveness in the reported state: a record may say running/
	// creating while its VM has actually died (reconcile hasn't run yet). The
	// backend's tier sync keys off state to decide "is my cloud alive?", so a
	// stale "running" makes it no-op instead of recovering. Surface dead VMs as
	// error here (read-only — teardown stays in Reconcile/reconcileUserSlot) so
	// the backend re-creates and Create heals the held slot. Copy-on-mutate so
	// we never touch the store's own object.
	for i, sb := range list {
		sb.SSHConnections = s.ssh.Connections(sb.ID)
		if s.staleDead(ctx, sb) {
			cp := *sb
			cp.State = store.StateError
			list[i] = &cp
		}
	}
	return list, nil
}

func (s *Service) Exec(ctx context.Context, id store.Identity, sandboxID string, argv []string) ([]byte, int, error) {
	if _, err := s.Get(ctx, id, sandboxID); err != nil {
		return nil, 0, err
	}
	return s.vm.Exec(ctx, sandboxID, argv)
}

// AbsorbPrivate moves the user's private disk into their (userID, orgID) team
// slot: stops every VM of both slots first, archives an existing team disk,
// then moves the private image (userhome.AbsorbPrivate). Admin only,
// idempotent: with no private image left it is a no-op that stops nothing.
// Fails closed if a VM can't be stopped or a disk is still attached.
func (s *Service) AbsorbPrivate(ctx context.Context, id store.Identity, userID, orgID string) (userhome.Absorbed, error) {
	if !id.IsAdmin() {
		return userhome.Absorbed{}, ErrForbidden
	}
	if !userhome.ValidID(userID) || !userhome.ValidID(orgID) {
		return userhome.Absorbed{}, fmt.Errorf("%w: invalid user_id or org_id", ErrBadRequest)
	}
	unlock, err := s.lockUser(ctx, userID)
	if err != nil {
		return userhome.Absorbed{}, err
	}
	defer unlock()
	return s.absorbPrivateLocked(ctx, userID, orgID, true)
}

func (s *Service) absorbPrivateLocked(ctx context.Context, userID, orgID string, allowMove bool) (userhome.Absorbed, error) {
	// Already-fenced slots don't mutate disk state and need not wait for a deploy.
	// An earlier result still needs the host floor: it may be read as proof
	// that the team slot can boot on absorbed data.
	if res, err := s.homes.ExistingAbsorb(userID, orgID); err != nil || res.Outcome != "" {
		if err == nil {
			err = userhome.CheckCompatFloor()
		}
		if err != nil {
			return userhome.Absorbed{}, homeError(err)
		}
		return res, nil
	}
	lockCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var res userhome.Absorbed
	err := userhome.WithActivationLock(lockCtx, func() error {
		unlock, err := s.homes.LockAbsorbSlots(lockCtx, userID, orgID)
		if err != nil {
			return fmt.Errorf("%w: lock absorb slots: %v", userhome.ErrInUse, err)
		}
		defer unlock()
		if err := lockCtx.Err(); err != nil {
			return err
		}
		move, err := s.homes.NeedsMove(userID, orgID)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if move {
			if !allowMove {
				return fmt.Errorf("%w: absorb and reconcile device records before creating the team VM", ErrConflict)
			}
			// Once teardown starts, a disconnected client must not strand stopped
			// VMs on the old disks. Bound teardown independently, then run the
			// synchronous, journaled disk move regardless of request cancellation.
			stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			defer stopCancel()
			if err := s.stopSlots(stopCtx, userID, "", orgID); err != nil {
				return err
			}
		}
		res, err = s.homes.AbsorbPrivate(userID, orgID)
		return err
	})
	return res, homeError(err)
}

// stopSlots deletes every active sandbox of the given slots and verifies the
// slots are free afterwards.
func (s *Service) stopSlots(ctx context.Context, userID string, orgIDs ...string) error {
	all, err := s.store.ListByUserScan(ctx, userID)
	if err != nil {
		return err
	}
	admin := store.Identity{Role: "admin"}
	for _, org := range orgIDs {
		for _, sb := range all {
			// An error record can still hold the slot with a live VM: flush it
			// here rather than let reconcileUserSlot kill it unflushed.
			if sb.OrgID == org && (sb.IsActive() || sb.State == store.StateError) {
				if err := s.flushGuest(ctx, sb.ID); err != nil {
					return err
				}
				if err := s.Delete(ctx, admin, sb.ID); err != nil && !errors.Is(err, ErrNotFound) {
					return fmt.Errorf("%w: stop %s: %v", ErrConflict, sb.ID, err)
				}
			}
		}
		s.reconcileUserSlot(ctx, userID, org)
		if holder, err := s.store.UserSlot(ctx, userID, org); err != nil || holder != "" {
			return fmt.Errorf("%w: slot %s still held by %q (err=%v)", ErrConflict, store.SlotKey(userID, org), holder, err)
		}
	}
	return nil
}

// flushGuest syncs the guest's page cache to its disks before the VM is
// killed. Writes after the sync are lost as with any kill; ext4's journal keeps
// the filesystem consistent. (A freeze would flush no more, and a crash could
// leave the VM frozen.) Only a definitively gone VM skips it.
func (s *Service) flushGuest(ctx context.Context, id string) error {
	switch s.vm.IsLive(ctx, id) {
	case vm.LiveNo:
		return nil
	case vm.LiveYes:
		syncCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		// sync(2) flushes every filesystem but reports no writeback error;
		// syncfs on the home filesystem does.
		out, code, err := s.vm.Exec(syncCtx, id, []string{"sh", "-c", "sync && sync -f /root"})
		if err == nil && code == 0 {
			return nil
		}
		return fmt.Errorf("%w: sync guest %s (exit %d, err=%v): %s", ErrConflict, id, code, err, strings.TrimSpace(string(out)))
	}
	return fmt.Errorf("%w: cannot tell whether %s is running; not killing it unflushed", ErrConflict, id)
}

// DeleteUserData permanently removes every sandbox and the persistent home.img
// for one user. The API exposes this only behind the admin role gate.
func (s *Service) DeleteUserData(ctx context.Context, id store.Identity, userID string) error {
	if !id.IsAdmin() {
		return ErrForbidden
	}
	if !userhome.ValidID(userID) {
		return fmt.Errorf("%w: invalid user_id", ErrBadRequest)
	}
	unlock, err := s.lockUser(ctx, userID)
	if err != nil {
		return err
	}
	defer unlock()
	all, err := s.store.ListByUserScan(ctx, userID)
	if err != nil {
		return err
	}
	for _, sb := range all {
		if err := s.Delete(ctx, id, sb.ID); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	// A create that raced the scan above: refuse before dropping its
	// reservation (homes.Delete re-checks under the lock).
	if err := s.homes.InUse(userID, ""); err != nil {
		return homeError(err)
	}
	if err := s.store.PurgeUserIndexes(ctx, userID); err != nil {
		return err
	}
	return homeError(s.homes.Delete(userID))
}

// DeleteOrgData tears down any sandbox for (userID, orgID), clears its slot,
// and deletes its persistent team home image. Admin-only (called when a member
// leaves or is removed from a team).
func (s *Service) DeleteOrgData(ctx context.Context, id store.Identity, userID, orgID string) error {
	if !id.IsAdmin() {
		return ErrForbidden
	}
	if !userhome.ValidID(userID) || !userhome.ValidID(orgID) {
		return fmt.Errorf("%w: invalid user_id or org_id", ErrBadRequest)
	}
	unlock, err := s.lockUser(ctx, userID)
	if err != nil {
		return err
	}
	defer unlock()
	all, err := s.store.ListByUserScan(ctx, userID)
	if err != nil {
		return err
	}
	for _, sb := range all {
		if sb.OrgID != orgID {
			continue
		}
		if err := s.Delete(ctx, id, sb.ID); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	if err := s.homes.InUse(userID, orgID); err != nil {
		return homeError(err)
	}
	if err := s.store.PurgeOrgSlot(ctx, userID, orgID); err != nil {
		return err
	}
	return homeError(s.homes.DeleteOrg(userID, orgID))
}

func homeError(err error) error {
	if errors.Is(err, userhome.ErrInUse) {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	return err
}

func (s *Service) Delete(ctx context.Context, id store.Identity, sandboxID string) error {
	sb, err := s.Get(ctx, id, sandboxID)
	if err != nil {
		return err
	}
	// Mark terminating (still counts as active, so quota stays held) and only
	// free the record + slot AFTER the VM is actually gone. If vm.Delete
	// fails, the sandbox stays terminating/active — the user can't create
	// another while a VM may still be running.
	sb.State = store.StateTerminating
	sb.LastActivity = store.NowMillis() // refresh so the grace window covers this delete
	if err := s.store.Put(ctx, sb); err != nil {
		return err
	}
	s.ssh.Close(sandboxID)
	s.sshPrep.Delete(sandboxID)

	return s.finishTeardown(ctx, sb)
}

// finishTeardown keeps quota held until the VM is definitively gone. Give the
// final Redis transaction a fresh deadline: VM cleanup can consume the caller's
// entire deadline, which previously stranded an error record and its slot.
func (s *Service) finishTeardown(ctx context.Context, sb *store.Sandbox) error {
	if err := s.vm.Delete(ctx, sb.ID); err != nil && s.vm.IsLive(ctx, sb.ID) != vm.LiveNo {
		return err
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	// The Device row and persistent home image survive stop/recovery.
	return s.store.Delete(cleanupCtx, sb.ID)
}

// staleDead reports whether an active sandbox record's VM is actually gone and
// the record is safe to reconcile. It honours the creating/terminating grace
// window so an in-flight create (VM not booted yet → IsLive LiveNo) or delete
// isn't torn down out from under itself. Shared by List (read-only state fix),
// reconcileUserSlot, and Reconcile so they agree on "dead".
func (s *Service) staleDead(ctx context.Context, sb *store.Sandbox) bool {
	if !sb.IsActive() {
		return false
	}
	if sb.State == store.StateCreating || sb.State == store.StateTerminating {
		if store.NowMillis()-sb.LastActivity < reconcileGraceMillis {
			return false
		}
	}
	// Only a definitive "not found" counts as dead. LiveUnknown (containerd
	// unreachable, shim slow, manager mid-restart) must NOT authorize teardown
	// — treating it as dead would tear down a healthy VM on a transient blip.
	return s.vm.IsLive(ctx, sb.ID) == vm.LiveNo
}

// reconcileUserSlot heals a single user's sandbox slot on the create/recover
// path: finish failed teardowns and remove definitively dead or missing holders
// so a retry of ReserveUserSlot can succeed. The
// grace window in staleDead protects a concurrent in-flight create whose VM
// hasn't booted yet.
func (s *Service) reconcileUserSlot(ctx context.Context, userID string, orgID ...string) {
	org := ""
	if len(orgID) > 0 {
		org = orgID[0]
	}
	sid, err := s.store.UserSlot(ctx, userID, org)
	if err != nil || sid == "" {
		return
	}
	sb, err := s.store.Get(ctx, sid)
	if err != nil {
		log.Printf("reconcileUserSlot get %s: %v", sid, err)
		return
	}
	if sb == nil {
		// Reservation and record are now atomic. Only definitive absence permits
		// cleanup; a containerd outage must never release a possibly live holder.
		if s.vm.IsLive(ctx, sid) != vm.LiveNo {
			return
		}
		if err := s.vm.Delete(ctx, sid); err != nil && s.vm.IsLive(ctx, sid) != vm.LiveNo {
			log.Printf("reconcileUserSlot cleanup %s: %v", sid, err)
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := s.store.ReleaseUserSlot(cleanupCtx, userID, sid, org); err != nil {
			log.Printf("reconcileUserSlot release %s: %v", sid, err)
		}
	} else if sb.State == store.StateError {
		if err := s.Delete(ctx, store.Identity{Role: "admin"}, sid); err != nil {
			log.Printf("reconcileUserSlot delete %s: %v", sid, err)
		}
	} else if s.staleDead(ctx, sb) {
		s.teardownDead(ctx, sb, "reconcileUserSlot")
	}
}

// teardownDead tears down an active record whose VM is gone: kill leftover
// container/netns/direct-volume, drop the record, free the slot. Shared by
// Reconcile and reconcileUserSlot so the paths stay identical. Before the
// delete it publishes an `error` state carrying the guest log tail — a VM that
// dies before its bridge attaches would otherwise vanish without the user (or
// the backend) ever learning why; the frontend surfaces `error` as a toast.
// The Device row survives — the next VM re-enrolls onto it via the persistent
// machine-id.
func (s *Service) teardownDead(ctx context.Context, sb *store.Sandbox, who string) {
	reason := s.vm.GuestLogTail(sb.ID, 512)
	if reason == "" {
		reason = "VM exited before it came online"
	}
	log.Printf("%s: sandbox %s (user %s) died: %s", who, sb.ID, sb.UserID, reason)
	dead := *sb
	dead.State = store.StateError
	dead.Error = reason
	dead.LastActivity = store.NowMillis()
	if err := s.store.Put(ctx, &dead); err != nil {
		log.Printf("%s publish error state %s: %v", who, sb.ID, err)
	}
	s.ssh.Close(sb.ID)
	s.sshPrep.Delete(sb.ID)
	if err := s.finishTeardown(ctx, sb); err != nil {
		log.Printf("%s cleanup %s: %v", who, sb.ID, err)
	}
}

// Reconcile re-syncs persisted state against containerd reality at startup.
// containerd owns process liveness across our restarts; this just catches the
// drift: an "active" record whose VM died while we were down is fully torn
// down and its quota slot released. Cheap — iterates only the active set.
func (s *Service) Reconcile(ctx context.Context) error {
	all, err := s.store.List(ctx, "")
	if err != nil {
		return err
	}
	for _, sb := range all {
		// An error can still own its slot after an interrupted teardown. Finish
		// cleanup immediately; unheld diagnostic tombstones keep their 24h lifetime.
		if sb.State == store.StateError {
			holder, err := s.store.UserSlot(ctx, sb.UserID, sb.OrgID)
			if err != nil {
				log.Printf("reconcile slot %s: %v", sb.UserID, err)
				continue
			}
			if holder == sb.ID {
				if err := s.Delete(ctx, store.Identity{Role: "admin"}, sb.ID); err != nil {
					log.Printf("reconcile cleanup error %s: %v", sb.ID, err)
				}
			} else if store.NowMillis()-sb.LastActivity > errorGCMillis {
				if err := s.store.Delete(ctx, sb.ID); err != nil {
					log.Printf("reconcile gc error %s: %v", sb.ID, err)
				}
			}
			continue
		}
		// staleDead honours the creating/terminating grace window so an
		// in-flight Create (VM not booted yet) or Delete isn't torn down.
		if !s.staleDead(ctx, sb) {
			continue
		}
		s.teardownDead(ctx, sb, "reconcile")
	}
	s.reconcileSSH(ctx)
	return nil
}

// reconcileSSH keeps relay listeners only for running sandboxes, and reopens
// (on the remembered port) listeners that a manager restart dropped.
func (s *Service) reconcileSSH(ctx context.Context) {
	if s.ssh == nil {
		return
	}
	all, err := s.store.List(ctx, "")
	if err != nil {
		return // keep current listeners; retry next pass
	}
	running := map[string]string{}
	for _, sb := range all {
		if sb.State == store.StateRunning && sb.IPAddress != "" {
			running[sb.ID] = sb.IPAddress
		}
	}
	s.ssh.Retain(running)
	for id, ip := range running {
		if port, err := s.store.SSHPort(ctx, id); err == nil && port > 0 {
			got, err := s.ssh.Ensure(id, ip, port)
			if err != nil {
				log.Printf("reconcile ssh %s: %v", id, err)
				continue
			}
			if got != port && s.store.SetSSHPort(ctx, id, got) != nil {
				s.ssh.Close(id) // unrecorded port: backend re-prepares
				continue
			}
			s.closeSSHUnlessRunning(ctx, id)
		}
	}
}

// closeSSHUnlessRunning re-reads the record after opening a listener: Delete
// persists `terminating` before closing the relay, so either Delete's Close
// runs after our Ensure, or we see the new state here and close ourselves.
func (s *Service) closeSSHUnlessRunning(ctx context.Context, id string) bool {
	if cur, err := s.store.Get(ctx, id); err == nil && cur != nil && cur.State == store.StateRunning {
		return true
	}
	s.ssh.Close(id)
	return false
}

// SSHEndpoint is the POST /sandbox/{id}/ssh response (backend contract).
type SSHEndpoint struct {
	Host          string `json:"host"`
	Port          int    `json:"port"`
	HostKey       string `json:"hostKey"`
	User          string `json:"user"`
	CloudDeviceID string `json:"cloudDeviceId"`
}

// sshPrepareTimeout bounds guest setup, independent of the caller's context.
const sshPrepareTimeout = 25 * time.Second

var hostKeyRe = regexp.MustCompile(`^ssh-ed25519 [A-Za-z0-9+/]{68}$`)

// PrepareSSH starts the guest's cloud sshd (idempotent) via exec, reads the
// sandbox's persistent host key from inside the VM (trusted channel, no
// keyscan), and opens the relay port. Admin only. Deliberately does not touch
// last_activity: the backend calls this periodically, and it must not keep an
// idle VM awake.
func (s *Service) PrepareSSH(ctx context.Context, id store.Identity, sandboxID string) (*SSHEndpoint, error) {
	if !id.IsAdmin() {
		return nil, ErrForbidden
	}
	if s.ssh == nil {
		return nil, fmt.Errorf("%w: SSH relay not configured", ErrNotFound)
	}
	sb, err := s.store.Get(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if sb == nil || sb.State != store.StateRunning || sb.IPAddress == "" || sb.DeviceID == "" {
		return nil, fmt.Errorf("%w: sandbox not running with an attached device", ErrNotFound)
	}
	// One prepare per VM at a time: the guest setup writes key/config files.
	mu, _ := s.sshPrep.LoadOrStore(sandboxID, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	ctx, cancel := context.WithTimeout(ctx, sshPrepareTimeout)
	defer cancel()
	out, code, err := s.vm.Exec(ctx, sandboxID, []string{"/usr/local/sbin/cloud-ssh-setup", s.cfg.SSHAuthURL})
	if err != nil || code != 0 {
		log.Printf("ssh setup %s: exit %d err %v: %s", sandboxID, code, err, lastLine(out))
		return nil, fmt.Errorf("%w: guest sshd not ready", ErrSSH)
	}
	hostKey := lastLine(out)
	if !hostKeyRe.MatchString(hostKey) {
		return nil, fmt.Errorf("%w: bad guest host key", ErrSSH)
	}
	preferred, _ := s.store.SSHPort(ctx, sandboxID)
	port, err := s.ssh.Ensure(sandboxID, sb.IPAddress, preferred)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSSH, err)
	}
	if port != preferred {
		// Unremembered port = not stable across a manager restart; fail.
		if err := s.store.SetSSHPort(ctx, sandboxID, port); err != nil {
			s.ssh.Close(sandboxID)
			return nil, fmt.Errorf("%w: remember port: %v", ErrSSH, err)
		}
	}
	// A concurrent delete may have run between the Get and Ensure; never leave
	// a listener pointing at a released IP.
	if !s.closeSSHUnlessRunning(ctx, sandboxID) {
		return nil, fmt.Errorf("%w: sandbox stopped", ErrNotFound)
	}
	return &SSHEndpoint{Host: s.ssh.Host(), Port: port, HostKey: hostKey, User: "root", CloudDeviceID: sb.DeviceID}, nil
}

func lastLine(b []byte) string {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// reconcileGraceMillis is how long a sandbox may sit in creating/terminating
// before reconcile assumes the operation crashed and cleans it up. Comfortably
// longer than a worst-case create (pull + boot).
const reconcileGraceMillis = 5 * 60 * 1000

// errorGCMillis is how long error tombstones stay around before reconcile
// garbage-collects them. Long enough to inspect a failed create; short enough
// that they don't pile up per user.
const errorGCMillis = 24 * 60 * 60 * 1000

// ReconcileLoop runs Reconcile on startup and then every interval until ctx is
// cancelled. containerd owns lifecycle truth; this keeps the Redis projection
// (state + quota slots) from drifting when a VM dies while we're running.
func (s *Service) ReconcileLoop(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		// Bound each pass so one wedged containerd call can't stall the loop
		// forever — the next tick gets a fresh timeout.
		tickCtx, cancel := context.WithTimeout(ctx, interval*2)
		if err := s.Reconcile(tickCtx); err != nil {
			log.Printf("reconcile: %v", err)
		}
		// Reap Redis-less STOPPED orphans (manager/OOM crash leftovers) so
		// their Firecracker VMMs free memory before the next admission check.
		if cleaned, err := s.vm.CleanupStopped(tickCtx); err != nil {
			log.Printf("cleanup stopped: %v", err)
		} else if cleaned > 0 {
			log.Printf("cleanup stopped: reaped %d orphan VMs", cleaned)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// createTimeout bounds one whole Create (pull + boot + CNI). On expiry the
// containerd/CNI calls abort, the error path runs, and the pending slot frees.
const createTimeout = 5 * time.Minute

// admissionTimeout bounds the capacity check itself, so a stalled containerd
// can't hold admissionMu (and with it every other create) indefinitely.
const admissionTimeout = 15 * time.Second

// admit reserves a pending-create slot iff running+pending VMs stay under
// MaxVMs and MemAvailable covers the reserve plus every in-flight VM. Fail
// closed: an unreadable count/meminfo rejects the create. The returned release
// MUST be called (success or failure) once the boot attempt is over.
func (s *Service) admit(ctx context.Context, vmMiB uint64) (release func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, admissionTimeout)
	defer cancel()
	s.admissionMu.Lock()
	defer s.admissionMu.Unlock()
	running, err := s.vm.RunningCount(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: count running VMs: %v", ErrCapacity, err)
	}
	if running+s.pendingCreates >= s.cfg.MaxVMs {
		return nil, fmt.Errorf("%w: %d running + %d pending of max %d", ErrCapacity, running, s.pendingCreates, s.cfg.MaxVMs)
	}
	availableMiB, err := memAvailableMiB("/proc/meminfo")
	if err != nil {
		return nil, fmt.Errorf("%w: read host memory: %v", ErrCapacity, err)
	}
	// Pending VMs haven't faulted their memory in yet, so MemAvailable doesn't
	// reflect them — budget each one at full size on top of the reserve.
	// Each VM is budgeted at its real size, never below the per-VM default.
	vmMiB = max(vmMiB, s.cfg.VMMemoryMiB)
	requiredMiB := s.cfg.HostMemoryReserveMiB + s.pendingMiB + vmMiB
	if availableMiB < requiredMiB {
		return nil, fmt.Errorf("%w: %d MiB available, %d MiB required", ErrCapacity, availableMiB, requiredMiB)
	}
	s.pendingCreates++
	s.pendingMiB += vmMiB
	return func() {
		s.admissionMu.Lock()
		s.pendingCreates--
		s.pendingMiB -= vmMiB
		s.admissionMu.Unlock()
	}, nil
}

func memAvailableMiB(path string) (uint64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "MemAvailable:" {
			kib, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return 0, err
			}
			return kib / 1024, nil
		}
	}
	return 0, errors.New("MemAvailable not found")
}

func (s *Service) Stats(ctx context.Context) (map[string]any, error) {
	total, err := s.store.TotalCreated(ctx)
	if err != nil {
		return nil, err
	}
	all, err := s.store.List(ctx, "")
	if err != nil {
		return nil, err
	}
	active := 0
	for _, sb := range all {
		if sb.IsActive() {
			active++
		}
	}
	running, err := s.vm.RunningCount(ctx)
	if err != nil {
		return nil, err
	}
	availableMiB, err := memAvailableMiB("/proc/meminfo")
	if err != nil {
		return nil, err
	}
	s.admissionMu.Lock()
	pending := s.pendingCreates
	s.admissionMu.Unlock()
	return map[string]any{
		"total_created":        total,
		"active":               active,
		"running_vms":          running,
		"pending_creates":      pending,
		"max_vms":              s.cfg.MaxVMs,
		"memory_available_mib": availableMiB,
		"memory_reserve_mib":   s.cfg.HostMemoryReserveMiB,
		"vm_memory_mib":        s.cfg.VMMemoryMiB,
		"capacity_rejected":    s.capacityRejected.Load(),
	}, nil
}

// VM tier pricing (USD/min), ported from the old vm/size.rs. Lite is gone.
func costPerMinute(size string) float64 {
	switch size {
	case "small":
		return 0.0025
	case "medium":
		return 0.005
	case "large":
		return 0.01
	case "xlarge":
		return 0.02
	default:
		return 0.005
	}
}

// VM tier persistent-home size (MiB). The home.img is sparse, so this is a
// ceiling/quota — a fresh disk costs ~nothing on host storage until filled.
// Never shrinks an existing disk (EnsureDisk leaves an existing image as-is).
func diskSizeMiBForTier(size string) uint64 {
	switch size {
	case "small":
		return 512
	case "medium":
		return 2 * 1024
	case "large":
		return 8 * 1024
	case "xlarge":
		return 20 * 1024
	default:
		return 2 * 1024
	}
}

// deviceNameFor is stable per (user, org) slot (private or team seat), so the hostname and the
// Device name survive stop/wake cycles instead of changing with every new
// sandbox ID. `vm_` (not `vm-`): the device name doubles as a tool-call alias
// suffix (`bash_<name>`) backend-side, so `_` keeps the displayed name
// identical to the alias.
func deviceNameFor(userID, orgID string) string {
	h := sha256.Sum256([]byte(store.SlotKey(userID, orgID)))
	return "vm_" + hex.EncodeToString(h[:])[:8]
}

func newID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// diskUsagePercent returns the used percentage (0–100) of the filesystem
// containing path, rounded up so we trip the cap a hair early rather than late.
// Uses available-to-unprivileged blocks (Bavail) for "free" — matching what df
// reports and what actually constrains writes once reserved blocks kick in.
func diskUsagePercent(path string) (int, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	total := st.Blocks
	if total == 0 {
		return 0, fmt.Errorf("statfs reported zero blocks for %s", path)
	}
	used := st.Blocks - st.Bavail
	return int((used*100 + total - 1) / total), nil
}
