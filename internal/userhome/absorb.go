package userhome

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Absorbing the private disk into the user's own-team slot leaves two durable
// markers, both written (fsynced) before any image moves:
//   - <uid>/absorbed-into: "<orgId> <private inode>". Fences the private slot:
//     no private disk may be created again (a later one would displace the
//     team disk on the next absorb). Written even when there was no private
//     disk. The inode tells an interrupted move (same file) from a new one.
//   - <uid>/orgs/<org>/absorbed-private-mib: the absorbed size, rounded up;
//     ShrinkDiskFor never goes below it.
const (
	absorbedIntoFile  = "absorbed-into"
	absorbedFloorFile = "absorbed-private-mib"
)

// ErrInUse: an image is still attached (loop device) or the layout is ambiguous.
var ErrInUse = errors.New("home image in use or ambiguous")

type AbsorbOutcome string

const (
	NoPrivateImage  AbsorbOutcome = "no_private_image"
	Moved           AbsorbOutcome = "moved"
	PreviouslyMoved AbsorbOutcome = "previously_moved"
)

// Absorbed describes one AbsorbPrivate run. Outcome is derived from durable
// state so a lost response never causes the backend to skip device migration.
type Absorbed struct {
	Outcome  AbsorbOutcome `json:"outcome"`
	Moved    bool          `json:"moved"`              // the private image became the team image now
	Archived string        `json:"archived,omitempty"` // previous team image, renamed (never deleted)
	DiskMiB  uint64        `json:"disk_mib"`           // absorbed image size (ceil); 0 means no private disk was absorbed
}

type intent struct {
	org   string
	ino   uint64
	phase string // "", "deleting", or "deleted"
}

type absorbLayout struct {
	intent
	private, team os.FileInfo
	floor         uint64
}

// ValidateCreate and AbsorbPrivate share one disk state validator. Errors in
// the named target disk do not prevent creating unrelated org VMs.
func (s *Store) ValidateCreate(userID, orgID string, absorb bool) error {
	state, err := s.absorbState(userID, orgID, absorb)
	if err != nil {
		return err
	}
	if orgID == "" && state.org != "" {
		return fmt.Errorf("%w: private slot fenced by team %s", ErrInUse, state.org)
	}
	if orgID != "" && orgID == state.org && state.private != nil && !absorb {
		return fmt.Errorf("%w: absorb into %s unfinished, retry with absorb_private", ErrInUse, orgID)
	}
	// A disk that was absorbed must not boot under a host that still allows a
	// rollback to a fence-unaware manager.
	if state.org != "" && state.phase != "deleted" && (orgID == "" || orgID == state.org) {
		return CheckCompatFloor()
	}
	return nil
}

// NeedsMove validates the same layout before the service stops either VM.
func (s *Store) NeedsMove(userID, orgID string) (bool, error) {
	state, err := s.absorbState(userID, orgID, true)
	return state.private != nil && err == nil, err
}

// ExistingAbsorb returns a result without writing when the target is already fenced.
func (s *Store) ExistingAbsorb(userID, orgID string) (Absorbed, error) {
	state, err := s.absorbState(userID, orgID, true)
	if err != nil {
		return Absorbed{}, err
	}
	res := state.existing()
	if res.Outcome != "" {
		err = s.syncSlots(userID, orgID)
	}
	return res, err
}

// syncSlots repeats the directory fsyncs of an earlier absorb before its
// result is acknowledged: the renames may have landed while a sync failed.
func (s *Store) syncSlots(userID, orgID string) error {
	for _, o := range []string{"", orgID} {
		dir, err := s.dirFor(userID, o)
		if err != nil {
			return err
		}
		if err := syncDir(dir); err != nil && !(o != "" && errors.Is(err, os.ErrNotExist)) {
			return fmt.Errorf("%w: sync %s: %v", ErrInUse, dir, err)
		}
	}
	return nil
}

func (state absorbLayout) existing() Absorbed {
	if state.private != nil || state.org == "" || state.phase == "deleted" {
		return Absorbed{}
	}
	if state.ino == 0 {
		return Absorbed{Outcome: NoPrivateImage}
	}
	return Absorbed{Outcome: PreviouslyMoved, DiskMiB: imageMiB(state.team)}
}

func (s *Store) absorbState(userID, orgID string, absorb bool) (state absorbLayout, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w: %v", ErrInUse, err)
		}
	}()
	privDir, err := s.dirFor(userID, "")
	if err != nil {
		return state, err
	}
	orgDir, err := s.dirFor(userID, orgID)
	if err != nil {
		return state, err
	}
	for _, dir := range []string{privDir, orgDir} {
		if err = s.realDirs(dir); err != nil {
			return state, err
		}
	}
	state.intent, err = readIntent(privDir)
	if err != nil {
		return state, err
	}
	if err = s.checkOrphanFloors(userID, orgID, state.intent, absorb); err != nil {
		return state, err
	}
	if !absorb && (orgID == "" || state.org != orgID) {
		return state, nil
	}
	if absorb && (orgID == "" || (state.org != "" && state.org != orgID && state.phase != "deleted")) {
		return state, fmt.Errorf("cannot absorb into %q (fenced by %q)", orgID, state.org)
	}
	if state.phase == "deleting" {
		return state, fmt.Errorf("deletion of team %s unfinished", orgID)
	}
	if absorb {
		for _, dir := range []string{privDir, orgDir} {
			if err = checkHomeMaint(dir); err != nil {
				return state, err
			}
		}
	}
	if state.private, err = imageInfo(filepath.Join(privDir, "home.img")); err != nil {
		return state, err
	}
	if state.team, err = imageInfo(filepath.Join(orgDir, "home.img")); err != nil {
		return state, err
	}
	if state.floor, err = readFloor(orgDir); err != nil {
		return state, err
	}
	if state.private != nil {
		if state.private.Size() == 0 || (state.org != "" && (state.phase == "deleted" || state.ino != inode(state.private))) ||
			(state.team != nil && os.SameFile(state.private, state.team)) {
			return state, fmt.Errorf("unexpected private image for team %s", orgID)
		}
		// A pending floor is written from this image; a bigger one is foreign
		// and the moved disk would fail its own floor check.
		if state.floor > imageMiB(state.private) {
			return state, fmt.Errorf("team %s floor %d MiB exceeds the pending private image", orgID, state.floor)
		}
	} else if state.phase == "" && state.ino != 0 {
		// A restored copy has a different inode. Fail closed until an
		// operator verifies the restored disk and repairs the fence; size
		// alone cannot tell the displaced team disk from the Personal disk.
		if state.team == nil || inode(state.team) != state.ino || state.floor == 0 || imageMiB(state.team) < state.floor {
			return state, fmt.Errorf("absorbed team %s image or floor missing or inconsistent", orgID)
		}
	} else if state.floor != 0 {
		return state, fmt.Errorf("team %s has an absorb floor without an absorbed image intent", orgID)
	}
	// renameat2 cannot cross mounts: find out before any VM is stopped.
	if absorb && state.private != nil {
		if err = sameMount(privDir, orgDir); err != nil {
			return state, err
		}
		for _, img := range []string{filepath.Join(privDir, "home.img"), filepath.Join(orgDir, "home.img")} {
			if err = checkMountpoints(img); err != nil {
				return state, err
			}
		}
	}
	return state, nil
}

// checkOrphanFloors: a floor is valid only under the fence that names its org
// (e.g. a partial restore brought the floor and team disk back without the
// fence). Private create and absorb refuse any orphan; a team create refuses
// one on its own target only.
func (s *Store) checkOrphanFloors(userID, orgID string, in intent, absorb bool) error {
	udir, err := s.dirFor(userID, "")
	if err != nil {
		return err
	}
	orgs, err := os.ReadDir(filepath.Join(udir, "orgs"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, e := range orgs {
		o := e.Name()
		if !ValidID(o) || (o == in.org && in.phase != "deleted") || (orgID != "" && !absorb && o != orgID) {
			continue
		}
		if err := s.realDirs(filepath.Join(udir, "orgs", o)); err != nil {
			return err
		}
		floor, err := readFloor(filepath.Join(udir, "orgs", o))
		if err != nil {
			return err
		}
		if floor != 0 {
			return fmt.Errorf("team %s has an absorb floor without a matching fence (restore incomplete?)", o)
		}
	}
	return nil
}

// realDirs refuses a symlink (or non-directory) at any existing component of
// dir below the homes root, so locks, markers and renames stay inside the
// slot they name. A missing tail is fine (created later by mkdirDurable).
func (s *Store) realDirs(dir string) error {
	rel, err := filepath.Rel(s.root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return fmt.Errorf("%s is outside the homes root", dir)
	}
	p := s.root
	for _, c := range strings.Split(rel, string(filepath.Separator)) {
		if c == "." {
			continue
		}
		p = filepath.Join(p, c)
		st, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !st.IsDir() {
			return fmt.Errorf("%s is not a real directory (%s)", p, st.Mode().Type())
		}
	}
	return nil
}

// sameMount compares the mounts holding a and b's nearest existing ancestor
// (statx mount id and st_dev; refuses without a mount id). Bind mounts of one
// filesystem also fail rename with EXDEV, hence the mount id.
func sameMount(a, b string) error {
	id := func(p string) (uint64, uint64, error) {
		for {
			var st unix.Statx_t
			err := unix.Statx(unix.AT_FDCWD, p, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &st)
			if err == nil {
				if st.Mask&unix.STATX_MNT_ID == 0 {
					return 0, 0, fmt.Errorf("kernel reports no mount id for %s; cannot prove an atomic move", p)
				}
				return st.Mnt_id, unix.Mkdev(st.Dev_major, st.Dev_minor), nil
			}
			if !errors.Is(err, unix.ENOENT) || p == filepath.Dir(p) {
				return 0, 0, err
			}
			p = filepath.Dir(p)
		}
	}
	am, ad, err := id(a)
	if err != nil {
		return err
	}
	bm, bd, err := id(b)
	if err != nil {
		return err
	}
	if ad != bd || am != bm {
		return fmt.Errorf("%s and %s are on different mounts: the image cannot be moved atomically", a, b)
	}
	return nil
}

func imageInfo(path string) (os.FileInfo, error) {
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return st, nil
}

func imageMiB(st os.FileInfo) uint64 { return (uint64(st.Size()) + (1 << 20) - 1) >> 20 }

// AbsorbPrivate uses atomic no-replace renames. The caller must have stopped
// both slots' VMs if NeedsMove reported a private image, and must hold
// LockAbsorbSlots. Both renames are atomic; the durable absorb fence, not
// .home-maint (reserved for in-place filesystem writes), journals retries.
func (s *Store) AbsorbPrivate(userID, orgID string) (Absorbed, error) {
	state, err := s.absorbState(userID, orgID, true)
	if err != nil {
		return Absorbed{}, err
	}
	if res := state.existing(); res.Outcome != "" {
		return res, s.syncSlots(userID, orgID)
	}
	privDir, _ := s.dirFor(userID, "")
	orgDir, _ := s.dirFor(userID, orgID)
	if state.private == nil {
		if err := s.mkdirDurable(privDir); err != nil {
			return Absorbed{}, err
		}
		if err := writeDurable(privDir, absorbedIntoFile, orgID+" 0"); err != nil {
			return Absorbed{}, err
		}
		return Absorbed{Outcome: NoPrivateImage}, nil
	}
	priv, team := filepath.Join(privDir, "home.img"), filepath.Join(orgDir, "home.img")
	if err := checkDetached(priv); err != nil {
		return Absorbed{}, err
	}
	if state.team != nil {
		if err := checkDetached(team); err != nil {
			return Absorbed{}, err
		}
	}
	// Re-check before anything is written: the layout must not have changed
	// under the VM teardown.
	for _, dir := range []string{privDir, orgDir} {
		if err := s.realDirs(dir); err != nil {
			return Absorbed{}, fmt.Errorf("%w: %v", ErrInUse, err)
		}
	}
	if err := s.mkdirDurable(orgDir); err != nil {
		return Absorbed{}, err
	}
	// Fence first: it alone marks the absorb pending for Create; a retry
	// recomputes the floor from the still-unmoved private image.
	if err := writeDurable(privDir, absorbedIntoFile, fmt.Sprintf("%s %d", orgID, inode(state.private))); err != nil {
		return Absorbed{}, err
	}
	privMiB := imageMiB(state.private)
	if err := writeDurable(orgDir, absorbedFloorFile, strconv.FormatUint(max(state.floor, privMiB), 10)); err != nil {
		return Absorbed{}, err
	}
	var res Absorbed
	if state.team != nil {
		if res.Archived, err = archive(team); err != nil {
			return Absorbed{}, err
		}
	}
	if err := renameNoReplace(priv, team); err != nil {
		return Absorbed{}, err
	}
	res.Outcome, res.Moved, res.DiskMiB = Moved, true, privMiB
	log.Printf("absorb %s -> %s (%d MiB), archived=%q", priv, team, res.DiskMiB, res.Archived)
	return res, nil
}

// archive renames img to img.archived-<unixts>, never replacing an existing
// archive (a taken name tries the next second).
func archive(img string) (string, error) {
	ts := time.Now().Unix()
	for i := int64(0); i < 100; i++ {
		dst := fmt.Sprintf("%s.archived-%d", img, ts+i)
		err := renameNoReplace(img, dst)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		return dst, err
	}
	return "", fmt.Errorf("archive %s: no free archive name", img)
}

// renameNoReplace: atomic rename that fails (EEXIST) instead of replacing dst,
// and EXDEV across filesystems; then fsyncs both directories.
func renameNoReplace(src, dst string) error {
	if err := unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", src, dst, err)
	}
	if err := syncDir(filepath.Dir(dst)); err != nil {
		return err
	}
	return syncDir(filepath.Dir(src))
}

func inode(st os.FileInfo) uint64 { return st.Sys().(*syscall.Stat_t).Ino }

// readMarker reads a marker file; nil when absent, error when it exists but
// isn't a readable regular file (e.g. a dangling symlink).
func readMarker(path string) ([]byte, error) {
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return os.ReadFile(path)
}

// readIntent also accepts the durable deletion phases, which retain the private fence.
func readIntent(dir string) (intent, error) {
	b, err := readMarker(filepath.Join(dir, absorbedIntoFile))
	if err != nil || b == nil {
		return intent{}, err
	}
	f := strings.Fields(string(b))
	bad := fmt.Errorf("bad %s in %s: %q", absorbedIntoFile, dir, b)
	if len(f) != 2 || !ValidID(f[0]) {
		return intent{}, bad
	}
	switch f[1] {
	case "deleting", "deleted":
		return intent{org: f[0], phase: f[1]}, nil
	}
	ino, err := strconv.ParseUint(f[1], 10, 64)
	if err != nil {
		return intent{}, bad
	}
	return intent{org: f[0], ino: ino}, nil
}

// readFloor parses <dir>/absorbed-private-mib; 0 when absent, error when unreadable or bad.
func readFloor(dir string) (uint64, error) {
	b, err := readMarker(filepath.Join(dir, absorbedFloorFile))
	if err != nil || b == nil {
		return 0, err
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	if err != nil || n == 0 { // 0 is reserved for "no floor file"
		return 0, fmt.Errorf("bad %s in %s: %q", absorbedFloorFile, dir, b)
	}
	return n, nil
}

// writeDurable atomically replaces <dir>/<name> with data and fsyncs it.
func writeDurable(dir, name, data string) error {
	f, err := os.CreateTemp(dir, name+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after the rename
	_, err = f.WriteString(data + "\n")
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, name))
	}
	if err != nil {
		return err
	}
	return syncDir(dir)
}

// mkdirDurable creates dir and fsyncs it and every parent up to the homes
// root, so markers written inside survive a power loss.
func (s *Store) mkdirDurable(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for d := dir; ; d = filepath.Dir(d) {
		if err := syncDir(d); err != nil {
			return err
		}
		if d == s.root || d == filepath.Dir(d) {
			return nil
		}
	}
}
