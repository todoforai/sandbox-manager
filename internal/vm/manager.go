package vm

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	runtimeoptions "github.com/containerd/containerd/api/types/runtimeoptions/v1"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/errdefs"
	gocni "github.com/containerd/go-cni"
	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/todoforai/sandbox-manager/internal/config"
)

// Manager is the entire VM lifecycle, delegated to containerd + Kata. This is
// what replaces the old firecracker.rs / network.rs / manager.rs reconcile:
// containerd owns the process, devmapper owns the rootfs, CNI owns networking.
type Manager struct {
	client *containerd.Client
	cfg    *config.Config
	net    *Network
	home   *homeDisk

	unpackMu  sync.Mutex
	unpacking *unpackJob // in-flight rootfs unpack, shared by all creates
}

type unpackJob struct {
	done chan struct{}
	err  error
}

func NewManager(cfg *config.Config) (*Manager, error) {
	client, err := containerd.New(cfg.ContainerdSock)
	if err != nil {
		return nil, fmt.Errorf("containerd connect: %w", err)
	}
	net, err := NewNetwork(cfg.CNIBinDir, cfg.CNIConfDir)
	if err != nil {
		return nil, fmt.Errorf("cni init: %w", err)
	}
	home := newHomeDisk(cfg.KataRuntimeBin, "/run/sandbox-manager/home-volumes")
	m := &Manager{client: client, cfg: cfg, net: net, home: home}
	// Fail loud at startup if the rootfs snapshotter isn't loaded, instead of
	// serving HTTP "healthy" and 500ing on the first createSandbox. The usual
	// cause is the loopback devmapper thin-pool missing after a reboot — see
	// scripts/sandbox-pool-up.sh (the boot-time restore unit). Retry briefly so
	// a manager started a hair before containerd finished loading its plugins
	// (PM2 has no ordering guarantee vs containerd) waits it out instead of
	// crash-looping on a transient.
	var lastErr error
	for i := 0; i < 10; i++ {
		if lastErr = m.checkSnapshotter(context.Background()); lastErr == nil {
			break
		}
		if i < 9 {
			time.Sleep(time.Second)
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return m, nil
}

// checkSnapshotter probes the configured snapshotter so a broken one surfaces
// at boot. A *loaded* snapshotter returns NotFound for the empty key — that's
// the one success case. Any other error (snapshotter not loaded, socket down,
// permission denied, namespace issues) is fatal: better a crash-loop that names
// the cause than a "healthy" process that 500s on the first createSandbox. The
// usual culprit is the devmapper thin-pool missing after a reboot.
func (m *Manager) checkSnapshotter(ctx context.Context) error {
	_, err := m.client.SnapshotService(m.cfg.Snapshotter).Stat(m.ctx(ctx), "")
	if err == nil || errdefs.IsNotFound(err) {
		return nil
	}
	hint := ""
	if strings.Contains(err.Error(), "snapshotter not loaded") {
		hint = " — devmapper thin-pool likely missing after reboot; run scripts/sandbox-pool-up.sh and restart containerd"
	}
	return fmt.Errorf("snapshotter %q unavailable: %w%s", m.cfg.Snapshotter, err, hint)
}

func (m *Manager) Close() error { return m.client.Close() }

// ctx scopes every containerd call to our namespace.
func (m *Manager) ctx(ctx context.Context) context.Context {
	return namespaces.WithNamespace(ctx, m.cfg.Namespace)
}

const (
	kataDefaultVCPUsAnnotation    = "io.katacontainers.config.hypervisor.default_vcpus"
	kataDefaultMaxVCPUsAnnotation = "io.katacontainers.config.hypervisor.default_max_vcpus"
	kataDefaultMemoryAnnotation   = "io.katacontainers.config.hypervisor.default_memory"
)

type machineResources struct {
	memoryMiB uint32
	vCPUs     uint32
}

// Purchasable resource ceilings: what a user's credit can buy on top of their
// plan's size. Requests above are clamped, never refused.
const (
	MaxMemoryMiB = 16 * 1024
	MaxVCPUs     = 4
	MaxDiskMiB   = 50 * 1024
)

// Resources are explicit per-VM overrides; zero fields keep the size's value.
type Resources struct {
	MemoryMiB uint32 `json:"memory_mib,omitempty"`
	VCPUs     uint32 `json:"vcpus,omitempty"`
	DiskMiB   uint64 `json:"disk_mib,omitempty"`
}

// Clamp bounds the overrides to the purchasable ceilings.
func (r Resources) Clamp() Resources {
	r.MemoryMiB = min(r.MemoryMiB, MaxMemoryMiB)
	r.VCPUs = min(r.VCPUs, MaxVCPUs)
	r.DiskMiB = min(r.DiskMiB, MaxDiskMiB)
	return r
}

// MemoryFor is the guest memory a VM of this size + overrides gets.
func MemoryFor(size string, r Resources) uint32 {
	return machineResourcesFor(size, r).memoryMiB
}

func machineResourcesFor(size string, r Resources) machineResources {
	m := machineResourcesForSize(size)
	m.memoryMiB = max(m.memoryMiB, r.MemoryMiB)
	m.vCPUs = max(m.vCPUs, r.VCPUs)
	return m
}

// machineResourcesForSize is the actual Firecracker allocation. Kata 3.10.1
// rejects VMs below 256 MiB, so small starts at that hard minimum.
func machineResourcesForSize(size string) machineResources {
	switch size {
	case "small":
		return machineResources{memoryMiB: 256, vCPUs: 1}
	case "large":
		return machineResources{memoryMiB: 1024, vCPUs: 2}
	case "xlarge":
		return machineResources{memoryMiB: 2048, vCPUs: 4}
	default: // medium and unknown values
		return machineResources{memoryMiB: 512, vCPUs: 1}
	}
}

func machineResourceAnnotations(size string, r Resources) map[string]string {
	resources := machineResourcesFor(size, r)
	vCPUs := strconv.FormatUint(uint64(resources.vCPUs), 10)
	return map[string]string{
		kataDefaultVCPUsAnnotation:    vCPUs,
		kataDefaultMaxVCPUsAnnotation: vCPUs,
		kataDefaultMemoryAnnotation:   strconv.FormatUint(uint64(resources.memoryMiB), 10),
	}
}

// Spec describes a microVM to create.
type Spec struct {
	ID          string
	UserID      string // owner — stamped as a container label for recovery
	OrgID       string // team slot ("" = private) — stamped as a container label
	Template    string // stamped as a container label
	Size        string // stamped as a container label
	Resources   Resources
	EnrollToken string // injected as ENROLL_TOKEN env — bridge redeems it
	HomeImg     string // host path to the user's home.img (attached as /root)
	DeviceName  string // friendly bridge device name (vm_<id8>)
}

// Created reports the live network address of a started microVM.
type Created struct {
	IP string
}

// unpackTimeout bounds one rootfs unpack (~40s for the 1.8 GiB image on a
// healthy pool).
const unpackTimeout = 10 * time.Minute

// ensureUnpacked unpacks the rootfs into the snapshotter if it isn't already.
//
// Incident 2026-10-02: the backend gives up on a create after 30s, the unpack
// takes ~40s, and a cancelled unpack leaked its ~5 GiB "extract-*" thin
// snapshot (containerd cleans up with the same cancelled ctx). Every retry
// leaked another one until the devmapper pool filled and all VMs got EIO.
//
// So: a single background unpack, independent of any request. Callers wait
// for it but can give up (ctx) without cancelling it; the next create finds
// the rootfs unpacked.
func (m *Manager) ensureUnpacked(ctx context.Context, image containerd.Image) error {
	if ok, err := image.IsUnpacked(ctx, m.cfg.Snapshotter); err != nil {
		return fmt.Errorf("check unpacked %s: %w", m.cfg.RootfsImage, err)
	} else if ok {
		return nil
	}
	m.unpackMu.Lock()
	job := m.unpacking
	if job == nil {
		job = &unpackJob{done: make(chan struct{})}
		m.unpacking = job
		go func() {
			job.err = m.unpack(image)
			m.unpackMu.Lock()
			m.unpacking = nil
			m.unpackMu.Unlock()
			close(job.done)
		}()
	}
	m.unpackMu.Unlock()
	select {
	case <-job.done:
		return job.err
	case <-ctx.Done():
		return fmt.Errorf("waiting for rootfs unpack: %w", ctx.Err())
	}
}

// unpack runs under an explicit lease released on a fresh ctx, so even if the
// unpack times out, its partial snapshots become unreferenced and containerd
// GC reclaims them (the implicit lease would pin them for 24h).
func (m *Manager) unpack(image containerd.Image) error {
	ctx, cancel := context.WithTimeout(m.ctx(context.Background()), unpackTimeout)
	defer cancel()
	ctx, release, err := m.client.WithLease(ctx)
	if err != nil {
		return fmt.Errorf("unpack lease: %w", err)
	}
	defer func() {
		rctx, rcancel := context.WithTimeout(m.ctx(context.Background()), 30*time.Second)
		defer rcancel()
		release(rctx)
	}()
	if err := image.Unpack(ctx, m.cfg.Snapshotter); err != nil {
		return fmt.Errorf("unpack %s into %s: %w", m.cfg.RootfsImage, m.cfg.Snapshotter, err)
	}
	return nil
}

// cleanupCtx is for rollback after a failed create: the request ctx may
// already be cancelled, and rollback must still release thin snapshots.
func (m *Manager) cleanupCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(m.ctx(context.Background()), 30*time.Second)
}

// Create boots a microVM: pull rootfs, create the container with the Kata-fc
// runtime + devmapper snapshot, start the task, and wire CNI networking.
func (m *Manager) Create(ctx context.Context, s Spec) (*Created, error) {
	ctx = m.ctx(ctx)

	// Use the locally-present rootfs image if we already have it; only pull
	// when it's missing. Avoids a registry round-trip on every create and
	// supports locally-imported images (dev / air-gapped hosts).
	image, err := m.client.GetImage(ctx, m.cfg.RootfsImage)
	if err != nil {
		// No WithPullUnpack: unpacking goes through ensureUnpacked below.
		image, err = m.client.Pull(ctx, m.cfg.RootfsImage)
		if err != nil {
			return nil, fmt.Errorf("pull %s: %w", m.cfg.RootfsImage, err)
		}
	}

	// A locally-imported image keeps its content+manifest across reboots, but
	// its devmapper snapshot chain does not survive (loop-backed pool). Without
	// the unpacked layers, NewContainer fails with "parent snapshot ... does
	// not exist". Unpack on demand so the first create after a reboot heals it.
	if err := m.ensureUnpacked(ctx, image); err != nil {
		return nil, err
	}

	// The bridge is the image entrypoint; we only inject env + the home disk.
	// home.img attaches as a real block device via Kata direct-volume (see
	// homedisk.go) — the volume path is what we bind to /root, and Kata
	// hot-plugs the disk as virtio-blk so the guest mounts its ext4 there.
	// Proven live: read/write persists across VMs (sandbox migration).
	mounts := []specs.Mount{}
	if s.HomeImg != "" {
		volPath, err := m.home.Attach(s.ID, s.HomeImg)
		if err != nil {
			return nil, fmt.Errorf("attach home disk: %w", err)
		}
		mounts = append(mounts, specs.Mount{
			Destination: "/root",
			Source:      volPath,
			Type:        "bind",
			Options:     []string{"rbind", "rw"},
		})
	}
	// On any failure after this point, release the home disk before returning.
	detachHome := func() {
		if s.HomeImg != "" {
			m.home.Detach(s.ID)
		}
	}
	env := []string{"DEVICE_NAME=" + s.DeviceName}
	if s.EnrollToken != "" {
		env = append(env, "ENROLL_TOKEN="+s.EnrollToken)
	}
	// Tell the in-VM bridge which Noise backend to enroll against. Unset in
	// prod (bridge uses its built-in default); set in dev to the host's CNI
	// gateway so the VM redeems against the local backend, not prod.
	if m.cfg.NoiseBackendHost != "" {
		env = append(env, "NOISE_BACKEND_HOST="+m.cfg.NoiseBackendHost)
	}
	if m.cfg.NoiseBackendPort != "" {
		env = append(env, "NOISE_BACKEND_PORT="+m.cfg.NoiseBackendPort)
	}
	// The daemon's WS port defaults to 80 for any non-localhost host, but the
	// dev backend serves WS on 4000. NOISE_BACKEND_HOST=10.88.0.1 is not
	// recognized as localhost, so without this the daemon hits :80 → 404 and
	// the device never comes online. Unset in prod (bridge default :80 is right).
	if m.cfg.BridgePort != "" {
		env = append(env, "BRIDGE_PORT="+m.cfg.BridgePort)
	}
	if m.cfg.XClientID != "" {
		env = append(env, "X_CLIENT_ID="+m.cfg.XClientID, "X_CLIENT_SECRET="+m.cfg.XClientSecret)
	}

	// Networking FIRST: create the netns + run CNI in it, then boot the VM
	// inside that netns. Proven on the spike box — the reverse (CNI on the
	// VM's PID after boot) does NOT wire the guest. Kata's tcfilter model
	// redirects the CNI veth to the Firecracker TAP.
	nsPath, ip, err := m.net.Setup(ctx, s.ID)
	if err != nil {
		detachHome()
		return nil, fmt.Errorf("network setup: %w", err)
	}
	teardownNet := func() { m.net.Teardown(ctx, s.ID) }

	// Select the Firecracker VMM via the Kata config TOML. The containerd
	// client API (unlike CRI) ignores the ConfigPath in containerd's config,
	// so we pass it through the runtime options — without this the kata shim
	// falls back to its default (QEMU). Verified on the spike box: nil opts
	// boot QEMU, this boots firecracker.
	runtimeOpts := &runtimeoptions.Options{ConfigPath: m.cfg.RuntimeConfig}
	container, err := m.client.NewContainer(ctx, s.ID,
		containerd.WithImage(image),
		containerd.WithSnapshotter(m.cfg.Snapshotter),
		containerd.WithNewSnapshot(s.ID+"-snap", image),
		containerd.WithRuntime(m.cfg.Runtime, runtimeOpts),
		// Stamp ownership on the container so containerd is a recoverable
		// source of truth — reconcile can rebuild/validate Redis from these,
		// and orphans are discoverable even if Redis loses state.
		containerd.WithContainerLabels(map[string]string{
			"todoforai.sandbox":  "true",
			"todoforai.user_id":  s.UserID,
			"todoforai.org_id":   s.OrgID, // "" = the private slot; the home backup keys running VMs by user+org
			"todoforai.template": s.Template,
			"todoforai.size":     s.Size,
		}),
		containerd.WithNewSpec(
			oci.WithImageConfig(image),
			// These are hypervisor overrides, not container cgroup limits. With
			// Kata's static resource management, cgroup limits would be added on
			// top of the 2 GiB default instead of replacing it.
			oci.WithAnnotations(machineResourceAnnotations(s.Size, s.Resources)),
			oci.WithEnv(env),
			oci.WithMounts(mounts),
			// DeviceName uses `vm_` (tool-alias suffix), but underscores are
			// invalid in RFC 1123 hostnames — keep the guest hostname DNS-safe.
			oci.WithHostname(strings.ReplaceAll(s.DeviceName, "_", "-")),
			oci.WithLinuxNamespace(specs.LinuxNamespace{
				Type: specs.NetworkNamespace,
				Path: nsPath,
			}),
			// FUSE for the entrypoint's rclone mount of the cloud workspace
			// (~/.todoforai/mnt/todoforai). Kata's guest kernel has fuse, but
			// the default spec gives the guest neither the /dev/fuse node nor
			// CAP_SYS_ADMIN (mount(2)), so fusermount3 failed silently at every
			// boot. Both are guest-VM-scoped: no host exposure.
			oci.WithLinuxDevice("/dev/fuse", "rwm"),
			oci.WithAddedCapabilities([]string{"CAP_SYS_ADMIN"}),
			// Top-level guest cgroup. Kata strips Linux.Resources.Devices before
			// handing the spec to kata-agent, so the fuse allow rule above never
			// reaches the guest; the entrypoint (allow_fuse) adds it itself.
			// cgroup v1 device rules are hierarchical, and containerd's default
			// /<namespace>/<id> path puts a fuse-less intermediate cgroup in
			// between — parenting directly under the root (a *:* rwm) keeps
			// that a single write.
			oci.WithCgroup("/"+s.ID),
		),
	)
	if err != nil {
		// NewContainer doesn't roll back a snapshot it prepared before failing.
		// AlreadyExists means the snapshot isn't ours — leave it.
		if !errdefs.IsAlreadyExists(err) {
			cctx, cancel := m.cleanupCtx()
			if rerr := m.client.SnapshotService(m.cfg.Snapshotter).Remove(cctx, s.ID+"-snap"); rerr != nil && !errdefs.IsNotFound(rerr) {
				log.Printf("[vm] rollback snapshot %s-snap: %v", s.ID, rerr)
			}
			cancel()
		}
		teardownNet()
		detachHome()
		return nil, fmt.Errorf("new container: %w", err)
	}

	// Guest stdout/stderr → a per-VM file on the host. A pipe (cio.NullIO's
	// default) has no reader, so a chatty guest would block after 64KB; a file
	// never blocks and keeps early-boot/entrypoint output inspectable when the
	// VM dies before /exec can reach it. Removed in Delete.
	task, err := container.NewTask(ctx, cio.LogFile(guestLogPath(s.ID)))
	if err != nil {
		cctx, cancel := m.cleanupCtx()
		container.Delete(cctx, containerd.WithSnapshotCleanup)
		cancel()
		teardownNet()
		detachHome()
		return nil, fmt.Errorf("new task: %w", err)
	}

	if err := task.Start(ctx); err != nil {
		cctx, cancel := m.cleanupCtx()
		task.Delete(cctx, containerd.WithProcessKill)
		container.Delete(cctx, containerd.WithSnapshotCleanup)
		cancel()
		teardownNet()
		detachHome()
		return nil, fmt.Errorf("task start: %w", err)
	}
	return &Created{IP: ip}, nil
}

var execEnvAllow = []string{"NOISE_BACKEND_HOST", "NOISE_BACKEND_PORT", "BRIDGE_PORT", "DEVICE_NAME", "AGENT_BROWSER_EXECUTABLE_PATH"}

// Exec runs argv inside a running microVM and returns combined output. This is
// the recovery-channel replacement (old SSH-CA + vsock) and the lite-style
// exec, unified into one containerd task.Exec.
func (m *Manager) Exec(ctx context.Context, id string, argv []string) ([]byte, int, error) {
	ctx = m.ctx(ctx)
	container, err := m.client.LoadContainer(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	task, err := container.Task(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	if len(argv) == 0 {
		return nil, 0, fmt.Errorf("exec: empty argv")
	}
	// Forward only the non-secret runtime vars the bridge itself sees, so
	// exec'd CLIs resolve the same backend. Allowlist, not denylist: anything
	// new (tokens, keys) stays out of /exec by default.
	env := []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root"}
	if spec, err := container.Spec(ctx); err == nil && spec.Process != nil {
		for _, kv := range spec.Process.Env {
			for _, k := range execEnvAllow {
				if strings.HasPrefix(kv, k+"=") {
					env = append(env, kv)
					break
				}
			}
		}
	}
	buf := &outputBuffer{}
	proc, err := task.Exec(ctx, "exec-"+randHex(6), &specs.Process{
		Args: argv,
		Cwd:  "/root",
		Env:  env,
	}, cio.NewCreator(cio.WithStreams(nil, buf, buf)))
	if err != nil {
		return nil, 0, err
	}
	defer proc.Delete(ctx)
	statusC, err := proc.Wait(ctx)
	if err != nil {
		return nil, 0, err
	}
	if err := proc.Start(ctx); err != nil {
		return nil, 0, err
	}
	status := <-statusC
	return buf.Bytes(), int(status.ExitCode()), nil
}

// Liveness is the result of IsLive: a VM is either definitively Live, known
// Dead (container/task gone, or task present but not Running), or Unknown when
// the query itself failed (socket down, shim slow, manager mid-restart).
// Reconcile must only tear down on a definitive Dead — treating Unknown as dead
// would delete a healthy VM's Device row on a transient blip.
type Liveness int

const (
	LiveUnknown Liveness = iota
	LiveYes
	LiveNo
)

// cleanupGrace shields in-flight creates from CleanupStopped: a container with
// no task (or a not-yet-started task) is a normal mid-boot state, and boot now
// runs concurrently with the reconcile loop. Longer than a whole create attempt
// (service.createTimeout), so only genuine orphans are reaped.
const cleanupGrace = 10 * time.Minute

// CleanupStopped removes non-running tasks/containers in our dedicated
// namespace older than cleanupGrace, including Redis-less orphans left by a
// manager/OOM crash. It never touches RUNNING tasks. Delete also reaps Kata's
// orphaned Firecracker VMM.
func (m *Manager) CleanupStopped(ctx context.Context) (int, error) {
	ctx = m.ctx(ctx)
	containers, err := m.client.Containers(ctx)
	if err != nil {
		return 0, err
	}
	cleaned := 0
	for _, container := range containers {
		info, err := container.Info(ctx)
		if err != nil {
			if errdefs.IsNotFound(err) {
				continue
			}
			return cleaned, err
		}
		if time.Since(info.CreatedAt) < cleanupGrace {
			continue
		}
		task, err := container.Task(ctx, nil)
		if err != nil && !errdefs.IsNotFound(err) {
			return cleaned, err
		}
		if err == nil {
			status, err := task.Status(ctx)
			if err != nil {
				return cleaned, err
			}
			if status.Status == containerd.Running {
				continue
			}
		}
		if err := m.Delete(ctx, container.ID()); err != nil && !errdefs.IsNotFound(err) {
			return cleaned, err
		}
		cleaned++
	}
	return cleaned, nil
}

// RunningCount returns the number of live tasks in the sandbox namespace.
// STOPPED tasks do not consume capacity: the reconcile loop reaps their
// orphaned Firecracker VMMs (see CleanupStopped).
func (m *Manager) RunningCount(ctx context.Context) (int, error) {
	ctx = m.ctx(ctx)
	containers, err := m.client.Containers(ctx)
	if err != nil {
		return 0, err
	}
	running := 0
	for _, container := range containers {
		task, err := container.Task(ctx, nil)
		if err != nil {
			if errdefs.IsNotFound(err) {
				continue
			}
			return 0, err
		}
		status, err := task.Status(ctx)
		if err != nil {
			return 0, err
		}
		if status.Status == containerd.Running {
			running++
		}
	}
	return running, nil
}

// IsLive reports whether a sandbox still has a running task under containerd.
// It distinguishes "not found" (definitively dead) from a failed query
// (unknown) so callers never tear down a VM they merely couldn't reach.
func (m *Manager) IsLive(ctx context.Context, id string) Liveness {
	ctx = m.ctx(ctx)
	container, err := m.client.LoadContainer(ctx, id)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return LiveNo
		}
		return LiveUnknown
	}
	task, err := container.Task(ctx, nil)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return LiveNo
		}
		return LiveUnknown
	}
	st, err := task.Status(ctx)
	if err != nil {
		return LiveUnknown
	}
	if st.Status == containerd.Running {
		return LiveYes
	}
	return LiveNo
}

// Delete tears down a microVM: kill task, delete container + snapshot, then
// reap the orphaned VMM, CNI and home disk. The host-side cleanup (firecracker/
// netns/loop) runs UNCONDITIONALLY — even when the container is already gone —
// so a retry or reconcile after a partial/crashed delete still leaves no
// residue.
const guestLogDir = "/run/sandbox-manager/guest-logs"

func guestLogPath(id string) string {
	os.MkdirAll(guestLogDir, 0o755)
	p := filepath.Join(guestLogDir, id+".log")
	// containerd creates it 0600 root; pre-create readable so operators can tail
	// it without sudo (same content /exec already exposes).
	if f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		f.Close()
		os.Chmod(p, 0o644) // umask-proof
	}
	return p
}

// GuestLogTail returns the last few lines of the guest's stdout/stderr — the
// only diagnostic left once a VM has died, and what the user gets told.
func (m *Manager) GuestLogTail(id string, maxBytes int) string {
	b, err := os.ReadFile(guestLogPath(id))
	if err != nil || len(b) == 0 {
		return ""
	}
	if len(b) > maxBytes {
		b = b[len(b)-maxBytes:]
	}
	return strings.TrimSpace(string(b))
}

func (m *Manager) Delete(ctx context.Context, id string) error {
	ctx = m.ctx(ctx)
	defer os.Remove(guestLogPath(id))
	var err error
	if container, lerr := m.client.LoadContainer(ctx, id); lerr == nil {
		if task, terr := container.Task(ctx, nil); terr == nil {
			// Kill is async: set up the exit channel first, SIGKILL, then wait
			// for the task to actually exit before deleting it — otherwise
			// Delete races the still-"running" task ("failed precondition").
			// Bounded: a hung shim answers neither Kill nor Wait, and would
			// otherwise eat the caller's whole deadline on every retry.
			killCtx, cancel := context.WithTimeout(ctx, taskKillTimeout)
			exitC, werr := task.Wait(killCtx)
			task.Kill(killCtx, syscall.SIGKILL)
			exited := werr == nil && (<-exitC).Error() == nil
			cancel()
			if !exited {
				// No exit through the shim: it is hung or gone. Kill it so
				// containerd can reap the task; a live shim is never needed
				// for a sandbox we are deleting.
				killShim(id)
			}
			task.Delete(ctx, containerd.WithProcessKill)
		}
		err = container.Delete(ctx, containerd.WithSnapshotCleanup)
	} else if !errdefs.IsNotFound(lerr) {
		err = lerr // a failed lookup must not authorize releasing a possibly live VM's slot
	}
	// This kata-fc version orphans the Firecracker VMM on task teardown: the
	// shim exits but firecracker reparents to init and lingers (verified — even
	// `ctr container delete` doesn't reap it). Kill it explicitly by its --id
	// (always the sandbox id). No-op if it already exited cleanly.
	killFirecracker(id)
	m.net.Teardown(ctx, id) // CNI remove + netns del (no-op if absent)
	m.home.Detach(id)       // release loop + direct-volume (no-op if no home disk)
	return err
}

// taskKillTimeout bounds SIGKILL + exit wait for one task in Delete.
const taskKillTimeout = 15 * time.Second

// killFirecracker SIGKILLs the Firecracker VMM launched with `--id <id>`.
func killFirecracker(id string) { killProcs("firecracker", "--id", id) }

// killShim SIGKILLs the Kata shim launched with `-id <id>`. A shim whose guest
// agent died can hang forever: it then answers no containerd call, so the task
// can never be deleted through it. (comm is the kernel's 15-char truncation of
// containerd-shim-kata-v2.)
func killShim(id string) { killProcs("containerd-shim", "-id", id) }

// killProcs SIGKILLs every process named comm whose argv has `flag id`, found
// by scanning /proc (robust: no pattern self-match like pkill -f, which
// matches its own argv). No-op if none is left.
func killProcs(comm, flag, id string) {
	procs, _ := filepath.Glob("/proc/[0-9]*")
	for _, p := range procs {
		if c, _ := os.ReadFile(p + "/comm"); strings.TrimSpace(string(c)) != comm {
			continue
		}
		cmdline, _ := os.ReadFile(p + "/cmdline")
		argv := strings.Split(string(cmdline), "\x00")
		i := slices.Index(argv, flag)
		if i < 0 || i+1 >= len(argv) || argv[i+1] != id {
			continue
		}
		if pid, err := strconv.Atoi(filepath.Base(p)); err == nil {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// --- networking (go-cni) ---

// Network wraps go-cni. Replaces the old 352-line hand-rolled ioctl
// TAP/bridge/IP code in network.rs. The conflist at
// /etc/cni/net.d/10-sandbox.conflist (bridge + host-local IPAM + firewall)
// declares everything; go-cni applies it into a per-sandbox netns.
//
// Proven flow on the spike box (NOT the old run-CNI-on-the-VM-PID approach):
//
//  1. create a netns
//  2. run CNI ADD in it  -> veth eth0 with 10.88.x.x + default route
//  3. boot the Kata VM *inside* that netns (OCI spec NetworkNamespace)
//
// Kata's internetworking_model=tcfilter then redirects the veth to the
// Firecracker TAP automatically — so the conflist must NOT include
// tc-redirect-tap (it would collide with Kata's own qdisc setup).
type Network struct {
	cni gocni.CNI
}

func NewNetwork(binDir, confDir string) (*Network, error) {
	c, err := gocni.New(
		gocni.WithPluginDir([]string{binDir}),
		gocni.WithPluginConfDir(confDir),
		gocni.WithDefaultConf, // loads 10-sandbox.conflist
	)
	if err != nil {
		return nil, err
	}
	return &Network{cni: c}, nil
}

func netnsPath(id string) string { return "/var/run/netns/" + id }

// Setup creates a netns named after the sandbox, wires CNI into it, and returns
// the netns path (to put on the OCI spec) and the allocated IPv4. Call BEFORE
// creating the container.
func (n *Network) Setup(ctx context.Context, id string) (nsPath, ip string, err error) {
	if out, err := exec.Command("ip", "netns", "add", id).CombinedOutput(); err != nil {
		return "", "", fmt.Errorf("netns add: %v: %s", err, out)
	}
	nsPath = netnsPath(id)
	res, err := n.cni.Setup(ctx, id, nsPath)
	if err != nil {
		// CNI may have partially allocated (IPAM lease, host veth, fw rules)
		// before failing — run Remove to release it, then drop the netns.
		n.cni.Remove(ctx, id, nsPath)
		exec.Command("ip", "netns", "del", id).Run()
		return "", "", fmt.Errorf("cni setup: %w", err)
	}
	for _, iface := range res.Interfaces {
		for _, ipc := range iface.IPConfigs {
			if ip4 := ipc.IP.To4(); ip4 != nil {
				return nsPath, ip4.String(), nil
			}
		}
	}
	return nsPath, "", nil // attached but no IPv4 surfaced; non-fatal
}

// Teardown removes CNI config and the netns. Idempotent (best-effort on delete).
func (n *Network) Teardown(ctx context.Context, id string) {
	_ = n.cni.Remove(ctx, id, netnsPath(id))
	_ = exec.Command("ip", "netns", "del", id).Run()
}

// --- home disk (Kata direct-volume) ---

// homeDisk attaches a user's persistent home.img to a microVM as /root.
//
// Firecracker can't bind-mount a host directory into the guest (no shared FS),
// and bind-mounting the raw .img *file* fails ("Is a directory"). The working
// path — proven live on the spike box — is a real block device fed through
// Kata's direct-volume API:
//
//  1. losetup the .img            -> /dev/loopN (a real block device)
//  2. kata-runtime direct-volume add --volume-path <P> --mount-info {block,...}
//  3. the container bind-mounts <P> -> /root; Kata hot-plugs the disk as
//     virtio-blk and the guest mounts its ext4 there.
//
// Detach reverses it. The .img is a standalone, durable artifact: destroy the
// VM, keep the home; re-attach the same .img to a new (or bigger) VM and the
// files are intact — that's sandbox migration.
type homeDisk struct {
	kataRuntime string // path to kata-runtime (direct-volume add/remove)
	volRoot     string // base dir for per-sandbox volume paths
}

func newHomeDisk(kataRuntime, volRoot string) *homeDisk {
	return &homeDisk{kataRuntime: kataRuntime, volRoot: volRoot}
}

// volumePath is the stable per-sandbox mount source Kata keys its metadata on.
func (h *homeDisk) volumePath(sandboxID string) string {
	return filepath.Join(h.volRoot, sandboxID)
}

// Attach loop-mounts img, registers it as a Kata direct-volume, and returns the
// volume path to bind to /root. Safe on retries: a stale registration/loop for
// this sandbox is cleared first.
func (h *homeDisk) Attach(sandboxID, img string) (string, error) {
	vp := h.volumePath(sandboxID)
	h.Detach(sandboxID) // clear any stale loop/registration from a crash

	if err := os.MkdirAll(vp, 0o755); err != nil {
		return "", fmt.Errorf("mkdir volume path: %w", err)
	}
	out, err := exec.Command("losetup", "--find", "--show", img).Output()
	if err != nil {
		return "", fmt.Errorf("losetup %s: %w", img, err)
	}
	loop := strings.TrimSpace(string(out))
	// Record the loop device ourselves so Detach doesn't depend on Kata's
	// private direct-volume metadata layout (which could change between
	// versions). The Kata readback stays as a fallback.
	os.WriteFile(filepath.Join(vp, "loop"), []byte(loop), 0o644)

	mountInfo, _ := json.Marshal(map[string]any{
		"volume-type": "block",
		"device":      loop,
		"fstype":      "ext4",
		"metadata":    map[string]any{},
		"options":     []string{},
	})
	if out, err := exec.Command(h.kataRuntime, "direct-volume", "add",
		"--volume-path", vp, "--mount-info", string(mountInfo)).CombinedOutput(); err != nil {
		// Add can fail after writing partial metadata; undo everything so the
		// caller (which installs its detach hook only after Attach returns)
		// isn't left with a leaked loop / stale registration / volume dir.
		exec.Command("losetup", "-d", loop).Run()
		exec.Command(h.kataRuntime, "direct-volume", "remove", "--volume-path", vp).Run()
		os.RemoveAll(vp)
		return "", fmt.Errorf("direct-volume add: %v: %s", err, out)
	}
	return vp, nil
}

// Detach releases everything Attach set up, given only the sandbox id: it reads
// the loop device back from Kata's mountInfo.json, detaches it, removes the
// registration, and deletes the volume dir. Best effort — every step no-ops if
// already gone (partial-create cleanup, double delete).
func (h *homeDisk) Detach(sandboxID string) {
	vp := h.volumePath(sandboxID)
	if loop := h.recordedLoop(vp); loop != "" {
		exec.Command("losetup", "-d", loop).Run()
	}
	exec.Command(h.kataRuntime, "direct-volume", "remove", "--volume-path", vp).Run()
	os.RemoveAll(vp)
}

// recordedLoop returns the loop device backing this volume. Prefers our own
// record (written at Attach); falls back to Kata's direct-volume metadata
// (keyed by base64(volumePath)) for sandboxes attached before this existed.
func (h *homeDisk) recordedLoop(volPath string) string {
	if b, err := os.ReadFile(filepath.Join(volPath, "loop")); err == nil {
		if loop := strings.TrimSpace(string(b)); loop != "" {
			return loop
		}
	}
	key := base64.StdEncoding.EncodeToString([]byte(volPath))
	data, err := os.ReadFile(filepath.Join(
		"/run/kata-containers/shared/direct-volumes", key, "mountInfo.json"))
	if err != nil {
		return ""
	}
	var info struct {
		Device string `json:"device"`
	}
	json.Unmarshal(data, &info)
	return info.Device
}

// --- exec output capture & helpers ---

// outputBuffer is a tiny thread-safe io.Writer for capturing exec output.
type outputBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *outputBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *outputBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]byte, len(b.buf))
	copy(out, b.buf)
	return out
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}
