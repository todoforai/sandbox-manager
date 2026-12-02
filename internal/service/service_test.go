package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/todoforai/sandbox-manager/internal/config"
	"github.com/todoforai/sandbox-manager/internal/store"
	"github.com/todoforai/sandbox-manager/internal/userhome"
	"github.com/todoforai/sandbox-manager/internal/vm"
)

func TestCostPerMinute(t *testing.T) {
	cases := map[string]float64{
		"small": 0.0025, "medium": 0.005, "large": 0.01, "xlarge": 0.02,
		"": 0.005, "bogus": 0.005, // unknown tiers fall back to medium
	}
	for size, want := range cases {
		if got := costPerMinute(size); got != want {
			t.Errorf("costPerMinute(%q) = %v, want %v", size, got, want)
		}
	}
}

func TestDiskSizeMiBForTier(t *testing.T) {
	cases := map[string]uint64{
		"small": 512, "medium": 2048, "large": 8192, "xlarge": 20480,
		"": 2048, "bogus": 2048,
	}
	for size, want := range cases {
		if got := diskSizeMiBForTier(size); got != want {
			t.Errorf("diskSizeMiBForTier(%q) = %v, want %v", size, got, want)
		}
	}
}

func TestDiskUsagePercent(t *testing.T) {
	got, err := diskUsagePercent(t.TempDir())
	if err != nil {
		t.Fatalf("diskUsagePercent: %v", err)
	}
	if got < 0 || got > 100 {
		t.Errorf("diskUsagePercent = %d, want 0..100", got)
	}
	if _, err := diskUsagePercent("/nonexistent-path-xyz"); err == nil {
		t.Error("diskUsagePercent on missing path: want error, got nil")
	}
}

func TestMemAvailableMiB(t *testing.T) {
	path := t.TempDir() + "/meminfo"
	if err := os.WriteFile(path, []byte("MemTotal: 131072000 kB\nMemAvailable: 25165824 kB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := memAvailableMiB(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != 24576 {
		t.Fatalf("got %d MiB, want 24576", got)
	}

	if err := os.WriteFile(path, []byte("MemTotal: 1 kB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := memAvailableMiB(path); err == nil {
		t.Fatal("missing MemAvailable should fail")
	}
}

func TestNewID(t *testing.T) {
	a, b := newID(), newID()
	if len(a) != 32 {
		t.Errorf("newID length = %d, want 32", len(a))
	}
	if a == b {
		t.Error("newID returned duplicates")
	}
}

type recoveryVM struct {
	vmManager
	live     vm.Liveness
	deleted  []string
	deleteFn func() error
	execs    [][]string
	execCode int
}

func (m *recoveryVM) Exec(_ context.Context, _ string, argv []string) ([]byte, int, error) {
	m.execs = append(m.execs, argv)
	return nil, m.execCode, nil
}

func (m *recoveryVM) RunningCount(context.Context) (int, error) { return 0, nil }

func (m *recoveryVM) IsLive(context.Context, string) vm.Liveness { return m.live }
func (m *recoveryVM) GuestLogTail(string, int) string            { return "" }
func (m *recoveryVM) Delete(_ context.Context, id string) error {
	m.deleted = append(m.deleted, id)
	if m.deleteFn != nil {
		return m.deleteFn()
	}
	return nil
}

func recoveryService(t *testing.T) (*Service, *miniredis.Miniredis, *recoveryVM) {
	t.Helper()
	redis := miniredis.RunT(t)
	st, err := store.New("redis://" + redis.Addr())
	if err != nil {
		t.Fatal(err)
	}
	mgr := &recoveryVM{live: vm.LiveNo}
	return &Service{store: st, vm: mgr}, redis, mgr
}

func reserveRecoverySandbox(t *testing.T, s *Service, state store.State, age int64) *store.Sandbox {
	t.Helper()
	sb := &store.Sandbox{ID: "sandbox", UserID: "user", State: store.StateCreating, LastActivity: store.NowMillis() - age}
	if ok, err := s.store.ReserveUserSlot(context.Background(), sb); err != nil || !ok {
		t.Fatal(ok, err)
	}
	sb.State = state
	if err := s.store.Put(context.Background(), sb); err != nil {
		t.Fatal(err)
	}
	return sb
}

func TestTeardownSurvivesExpiredCallerContext(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprint(explicit), func(t *testing.T) {
			s, _, mgr := recoveryService(t)
			sb := reserveRecoverySandbox(t, s, store.StateRunning, 0)
			ctx, cancel := context.WithCancel(context.Background())
			mgr.deleteFn = func() error { cancel(); return nil }
			if explicit {
				if err := s.Delete(ctx, store.Identity{Role: "admin"}, sb.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				s.teardownDead(ctx, sb, "test")
			}
			slot, _ := s.store.UserSlot(context.Background(), sb.UserID, "")
			record, _ := s.store.Get(context.Background(), sb.ID)
			if slot != "" || record != nil {
				t.Fatalf("expired cleanup left slot %q, record %+v", slot, record)
			}
		})
	}
}

func TestRecoverInterruptedTeardown(t *testing.T) {
	s, _, mgr := recoveryService(t)
	sb := reserveRecoverySandbox(t, s, store.StateError, 0)
	s.reconcileUserSlot(context.Background(), sb.UserID)
	slot, _ := s.store.UserSlot(context.Background(), sb.UserID, "")
	record, _ := s.store.Get(context.Background(), sb.ID)
	if slot != "" || record != nil || len(mgr.deleted) != 1 {
		t.Fatalf("recovery left slot %q, record %+v", slot, record)
	}
}

func TestRecoverMissingRecord(t *testing.T) {
	for _, live := range []vm.Liveness{vm.LiveNo, vm.LiveYes, vm.LiveUnknown} {
		t.Run(fmt.Sprint(live), func(t *testing.T) {
			s, redis, mgr := recoveryService(t)
			redis.Set("sandbox:user-slot:user", "legacy")
			mgr.live = live
			s.reconcileUserSlot(context.Background(), "user")
			slot, _ := s.store.UserSlot(context.Background(), "user", "")
			if live == vm.LiveNo {
				if slot != "" || len(mgr.deleted) != 1 {
					t.Fatalf("orphan not cleaned: slot %q, deleted %v", slot, mgr.deleted)
				}
			} else if slot != "legacy" || len(mgr.deleted) != 0 {
				t.Fatal("live/unknown holder was cleaned")
			}
		})
	}
}

func TestRecoverPreservesActiveCreateAndLiveVM(t *testing.T) {
	for _, state := range []store.State{store.StateCreating, store.StateRunning, store.StateTerminating} {
		t.Run(string(state), func(t *testing.T) {
			s, _, mgr := recoveryService(t)
			sb := reserveRecoverySandbox(t, s, state, 0)
			if state == store.StateRunning {
				mgr.live = vm.LiveYes
			}
			s.reconcileUserSlot(context.Background(), sb.UserID)
			slot, _ := s.store.UserSlot(context.Background(), sb.UserID, "")
			if slot != sb.ID || len(mgr.deleted) != 0 {
				t.Fatal("active holder was cleaned")
			}
		})
	}
}

func TestReconcileErrorSlotsAndGarbageCollection(t *testing.T) {
	for _, tc := range []struct {
		name        string
		age         int64
		replacement bool
		deleteErr   error
		wantRecord  bool
		wantSlot    string
	}{
		{name: "held error", wantSlot: ""},
		{name: "failed cleanup", deleteErr: errors.New("containerd unavailable"), wantRecord: true, wantSlot: "sandbox"},
		{name: "old unheld error", age: errorGCMillis + 1, replacement: true, wantSlot: "new"},
		{name: "recent unheld error", replacement: true, wantRecord: true, wantSlot: "new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, redis, mgr := recoveryService(t)
			sb := reserveRecoverySandbox(t, s, store.StateError, tc.age)
			if tc.replacement {
				redis.Set("sandbox:user-slot:user", "new")
			}
			if tc.deleteErr != nil {
				mgr.live = vm.LiveUnknown
			}
			mgr.deleteFn = func() error { return tc.deleteErr }
			if err := s.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			slot, _ := s.store.UserSlot(context.Background(), sb.UserID, "")
			record, _ := s.store.Get(context.Background(), sb.ID)
			if slot != tc.wantSlot || (record != nil) != tc.wantRecord {
				t.Fatalf("slot %q record %+v", slot, record)
			}
		})
	}
}

func TestCleanupFailureOnlyBlocksPossiblyLiveVM(t *testing.T) {
	for _, live := range []vm.Liveness{vm.LiveNo, vm.LiveYes, vm.LiveUnknown} {
		t.Run(fmt.Sprint(live), func(t *testing.T) {
			s, _, mgr := recoveryService(t)
			sb := reserveRecoverySandbox(t, s, store.StateError, 0)
			mgr.live = live
			mgr.deleteFn = func() error { return errors.New("snapshot busy") }
			s.reconcileUserSlot(context.Background(), sb.UserID)
			slot, _ := s.store.UserSlot(context.Background(), sb.UserID, "")
			if live == vm.LiveNo && slot != "" {
				t.Fatalf("dead VM holds slot %q", slot)
			}
			if live != vm.LiveNo && slot != sb.ID {
				t.Fatal("possibly live VM lost its slot")
			}
		})
	}
}

func TestErrorGarbageCollectionDoesNotDeleteVMOrReuseSlot(t *testing.T) {
	s, redis, mgr := recoveryService(t)
	sb := reserveRecoverySandbox(t, s, store.StateError, errorGCMillis+1)
	redis.Set("sandbox:user-slot:user", "new")
	mgr.deleteFn = func() error { t.Fatal("unheld error GC must not call containerd"); return nil }
	if err := s.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	slot, _ := s.store.UserSlot(context.Background(), sb.UserID, "")
	record, _ := s.store.Get(context.Background(), sb.ID)
	if slot != "new" || record != nil {
		t.Fatalf("GC left slot %q record %+v", slot, record)
	}
}

func TestDeviceNameForOrgSlots(t *testing.T) {
	priv := deviceNameFor("u1", "")
	orgA := deviceNameFor("u1", "orgA")
	orgB := deviceNameFor("u1", "orgB")
	if priv == orgA || orgA == orgB || priv == orgB {
		t.Fatalf("expected distinct device names: priv=%s orgA=%s orgB=%s", priv, orgA, orgB)
	}
	if deviceNameFor("u1", "orgA") != orgA {
		t.Fatal("deviceNameFor not deterministic")
	}
}

func TestCreateRejectsInvalidOrgID(t *testing.T) {
	svc, _, _ := recoveryService(t)
	_, err := svc.Create(context.Background(), store.Identity{UserID: "u1"}, "default", "medium", "../escape", vm.Resources{}, false)
	if !errors.Is(err, ErrBadRequest) {
		t.Fatalf("expected ErrBadRequest for bad org_id, got %v", err)
	}
}

func TestDeleteOrgDataRejectsInvalidIDs(t *testing.T) {
	svc, _, _ := recoveryService(t)
	admin := store.Identity{Role: "admin"}
	if err := svc.DeleteOrgData(context.Background(), admin, "u1", ""); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("expected ErrBadRequest for empty org_id, got %v", err)
	}
	if err := svc.DeleteOrgData(context.Background(), admin, "u1", "bad:org"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("expected ErrBadRequest for colon org_id, got %v", err)
	}
}

func absorbService(t *testing.T) (*Service, *recoveryVM, string) {
	t.Helper()
	// Unit fixtures have no loops; don't depend on unrelated host loop devices
	// or on whether this process may read their backing-file identities.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "losetup"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	compat := t.TempDir()
	t.Setenv("COMPAT_DIR", compat)
	if err := os.WriteFile(filepath.Join(compat, "sandbox-manager.min"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, _, mgr := recoveryService(t)
	root := t.TempDir()
	s.homes = userhome.New(root)
	for p, data := range map[string]string{"u/home.img": "personal", "u/orgs/o/home.img": "team"} {
		os.MkdirAll(filepath.Join(root, filepath.Dir(p)), 0o755)
		if err := os.WriteFile(filepath.Join(root, p), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return s, mgr, root
}

func runningSandbox(t *testing.T, s *Service, id, org string) {
	t.Helper()
	sb := &store.Sandbox{ID: id, UserID: "u", OrgID: org, State: store.StateCreating, LastActivity: store.NowMillis()}
	if ok, err := s.store.ReserveUserSlot(context.Background(), sb); err != nil || !ok {
		t.Fatal(ok, err)
	}
	sb.State = store.StateRunning
	if err := s.store.Put(context.Background(), sb); err != nil {
		t.Fatal(err)
	}
}

func TestAbsorbPrivateStopsBothSlotsFirst(t *testing.T) {
	s, mgr, root := absorbService(t)
	runningSandbox(t, s, "priv", "")
	runningSandbox(t, s, "team", "o")
	mgr.live = vm.LiveYes
	mgr.deleteFn = func() error { mgr.live = vm.LiveNo; return nil }
	admin := store.Identity{Role: "admin"}
	if _, err := s.AbsorbPrivate(context.Background(), store.Identity{UserID: "u"}, "u", "o"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-admin: %v", err)
	}
	res, err := s.AbsorbPrivate(context.Background(), admin, "u", "o")
	if err != nil || !res.Moved || res.Archived == "" {
		t.Fatalf("%+v %v", res, err)
	}
	if len(mgr.deleted) != 2 {
		t.Fatalf("stopped %v", mgr.deleted)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "u/orgs/o/home.img")); string(b) != "personal" {
		t.Fatalf("team disk = %q", b)
	}
	// Idempotent and harmless with a running team VM: nothing to absorb, nothing stopped.
	runningSandbox(t, s, "team2", "o")
	mgr.deleted, mgr.live = nil, vm.LiveYes
	if res, err := s.AbsorbPrivate(context.Background(), admin, "u", "o"); err != nil || res.Moved || len(mgr.deleted) != 0 {
		t.Fatalf("re-run: %+v %v stopped %v", res, err, mgr.deleted)
	}
}

func TestAbsorbPrivateFailsClosedWhenVMWontStop(t *testing.T) {
	s, mgr, root := absorbService(t)
	runningSandbox(t, s, "team", "o")
	mgr.live = vm.LiveYes
	mgr.deleteFn = func() error { return errors.New("containerd down") }
	if _, err := s.AbsorbPrivate(context.Background(), store.Identity{Role: "admin"}, "u", "o"); !errors.Is(err, ErrConflict) {
		t.Fatalf("want ErrConflict, got %v", err)
	}
	for p, want := range map[string]string{"u/home.img": "personal", "u/orgs/o/home.img": "team"} {
		if b, _ := os.ReadFile(filepath.Join(root, p)); string(b) != want {
			t.Fatalf("%s = %q", p, b)
		}
	}
}

func TestPrivateCreateRefusedAfterAbsorb(t *testing.T) {
	s, _, root := absorbService(t)
	if _, err := s.AbsorbPrivate(context.Background(), store.Identity{Role: "admin"}, "u", "o"); err != nil {
		t.Fatal(err)
	}
	_, err := s.Create(context.Background(), store.Identity{UserID: "u"}, "", "medium", "", vm.Resources{}, false)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("private create after absorb: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "u/home.img")); !os.IsNotExist(err) {
		t.Fatal("private disk recreated")
	}
	// The fence also holds when there was no private disk to absorb.
	s2, _, root2 := absorbService(t)
	os.Remove(filepath.Join(root2, "u/home.img"))
	if _, err := s2.AbsorbPrivate(context.Background(), store.Identity{Role: "admin"}, "u", "o"); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Create(context.Background(), store.Identity{UserID: "u"}, "", "medium", "", vm.Resources{}, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("private create after diskless absorb: %v", err)
	}
	if _, err := s.Create(context.Background(), store.Identity{UserID: "u"}, "", "medium", "o", vm.Resources{}, true); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("non-admin absorb_private: %v", err)
	}
}

func TestTeamCreateRefusedWhileAbsorbPending(t *testing.T) {
	s, _, root := absorbService(t)
	st, err := os.Lstat(filepath.Join(root, "u/home.img"))
	if err != nil {
		t.Fatal(err)
	}
	intent := fmt.Sprintf("o %d\n", st.Sys().(*syscall.Stat_t).Ino) // crash right after the markers
	if err := os.WriteFile(filepath.Join(root, "u/absorbed-into"), []byte(intent), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(context.Background(), store.Identity{UserID: "u"}, "", "medium", "o", vm.Resources{}, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("team create during pending absorb: %v", err)
	}
	if res, err := s.AbsorbPrivate(context.Background(), store.Identity{Role: "admin"}, "u", "o"); err != nil || !res.Moved {
		t.Fatalf("resume: %+v %v", res, err)
	}
}

// A private image behind a finished fence (booted by a fence-unaware manager)
// is refused before any VM is stopped: the team VM keeps running.
func TestAbsorbPrivateStrayDiskKeepsTeamVMRunning(t *testing.T) {
	s, mgr, root := absorbService(t)
	admin := store.Identity{Role: "admin"}
	if _, err := s.AbsorbPrivate(context.Background(), admin, "u", "o"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "u/home.img"), []byte("stray"), 0o644); err != nil {
		t.Fatal(err)
	}
	runningSandbox(t, s, "team", "o")
	mgr.deleted, mgr.live = nil, vm.LiveYes
	if _, err := s.AbsorbPrivate(context.Background(), admin, "u", "o"); !errors.Is(err, ErrConflict) || len(mgr.deleted) != 0 {
		t.Fatalf("stray: %v stopped %v", err, mgr.deleted)
	}
	if _, err := s.AbsorbPrivate(context.Background(), admin, "u", "other"); !errors.Is(err, ErrConflict) || len(mgr.deleted) != 0 {
		t.Fatalf("other org: %v stopped %v", err, mgr.deleted)
	}
}

func TestOrphanAttachmentBlocksCreateAndDataDeletesWithoutRedisHolder(t *testing.T) {
	for _, probe := range []string{"attached", "probe-error"} {
		t.Run(probe, func(t *testing.T) {
			s, mgr, root := absorbService(t)
			bin := t.TempDir()
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			writeProbe := func(body string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(bin, "losetup"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			writeProbe("exit 0")
			s.cfg = &config.Config{UserHomesDir: root, MaxVMs: 5}
			ctx, admin := context.Background(), store.Identity{Role: "admin", UserID: "u"}
			if _, err := s.AbsorbPrivate(ctx, admin, "u", "o"); err != nil {
				t.Fatal(err)
			}
			if probe == "attached" {
				writeProbe("echo /dev/loop42")
			} else {
				writeProbe("exit 1")
			}
			if err := s.DeleteOrgData(ctx, admin, "u", "o"); !errors.Is(err, ErrConflict) || (probe == "attached" && !strings.Contains(err.Error(), "/dev/loop42")) {
				t.Fatalf("delete org: %v", err)
			}
			if err := s.DeleteUserData(ctx, admin, "u"); !errors.Is(err, ErrConflict) || (probe == "attached" && !strings.Contains(err.Error(), "/dev/loop42")) {
				t.Fatalf("delete user: %v", err)
			}
			if _, err := s.Create(ctx, admin, "", "medium", "o", vm.Resources{}, true); !errors.Is(err, ErrConflict) || (probe == "attached" && !strings.Contains(err.Error(), "/dev/loop42")) {
				t.Fatalf("create: %v", err)
			}
			if b, _ := os.ReadFile(filepath.Join(root, "u/orgs/o/home.img")); string(b) != "personal" {
				t.Fatalf("image changed: %q", b)
			}
			if len(mgr.deleted) != 0 {
				t.Fatalf("unexpected Redis-backed VM: %v", mgr.deleted)
			}
		})
	}
}

func TestAbsorbWithoutCompatibilityFloorDoesNotStopVMs(t *testing.T) {
	s, mgr, root := absorbService(t)
	t.Setenv("COMPAT_DIR", t.TempDir())
	runningSandbox(t, s, "team", "o")
	mgr.live = vm.LiveYes
	if _, err := s.AbsorbPrivate(context.Background(), store.Identity{Role: "admin"}, "u", "o"); !errors.Is(err, userhome.ErrCompatFloor) {
		t.Fatalf("want compatibility floor error, got %v", err)
	}
	if len(mgr.deleted) != 0 {
		t.Fatalf("stopped VMs: %v", mgr.deleted)
	}
	if _, err := os.Stat(filepath.Join(root, "u", "absorbed-into")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private fence changed: %v", err)
	}
}

func TestCreateCannotMoveDiskBeforeBackendDeviceMigration(t *testing.T) {
	s, mgr, root := absorbService(t)
	s.cfg = &config.Config{UserHomesDir: root, MaxVMs: 5}
	runningSandbox(t, s, "team", "o")
	mgr.live = vm.LiveYes
	admin := store.Identity{Role: "admin", UserID: "u"}
	if _, err := s.Create(context.Background(), admin, "", "medium", "o", vm.Resources{}, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("want conflict, got %v", err)
	}
	if len(mgr.deleted) != 0 {
		t.Fatalf("stopped VMs: %v", mgr.deleted)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "u/home.img")); string(b) != "personal" {
		t.Fatalf("private disk changed: %q", b)
	}
}

func TestAbsorbActivationLockOnlyBlocksWrites(t *testing.T) {
	for _, state := range []string{"moved", "diskless", "unfenced"} {
		t.Run(state, func(t *testing.T) {
			s, mgr, root := absorbService(t)
			admin := store.Identity{Role: "admin", UserID: "u"}
			if state == "diskless" {
				if err := os.Remove(filepath.Join(root, "u/home.img")); err != nil {
					t.Fatal(err)
				}
			}
			if state != "unfenced" {
				if _, err := s.AbsorbPrivate(context.Background(), admin, "u", "o"); err != nil {
					t.Fatal(err)
				}
			}
			runningSandbox(t, s, "team", "o")
			mgr.live = vm.LiveYes
			lock, err := os.OpenFile(filepath.Join(os.Getenv("COMPAT_DIR"), "sandbox-manager.lock"), os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			res, err := s.AbsorbPrivate(ctx, admin, "u", "o")
			switch state {
			case "moved", "diskless":
				want := userhome.PreviouslyMoved
				if state == "diskless" {
					want = userhome.NoPrivateImage
				}
				if err != nil || res.Outcome != want || ctx.Err() != nil {
					t.Fatalf("read-only absorb waited on deploy: %+v, %v", res, err)
				}
			case "unfenced":
				if !errors.Is(err, ErrConflict) || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
					t.Fatalf("unfenced absorb must time out: %+v, %v", res, err)
				}
				if _, err := os.Stat(filepath.Join(root, "u/absorbed-into")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("private fence changed: %v", err)
				}
			}
			if len(mgr.deleted) != 0 {
				t.Fatalf("stopped VMs: %v", mgr.deleted)
			}
		})
	}
}
