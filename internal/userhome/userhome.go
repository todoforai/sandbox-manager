package userhome

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Store manages each user's persistent $HOME disk image. Each user gets one
// home.img (ext4) at <root>/<userId>/home.img, attached to their sandbox VM as
// an extra drive.
//
// The service serializes operations per user. LockSlot also excludes
// backup-homes.sh while it checks and copies a slot.
type Store struct {
	root string
}

func New(root string) *Store { return &Store{root: root} }

// Delete permanently removes a user's persistent home image(s) — both private
// and every team org image nested under <root>/<userId>/orgs/.
func (s *Store) Delete(userID string) error {
	dir, err := s.dirFor(userID, "")
	if err != nil {
		return err
	}
	// Reap this user's tombstones from interrupted deletions. A timestamp
	// suffix parsed as an integer prevents matching e.g. user "u-other".
	prefix := "~del-" + userID + "-"
	entries, err := os.ReadDir(s.root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), prefix)
		if !ok {
			continue
		}
		if _, err := strconv.ParseUint(suffix, 10, 64); err != nil {
			continue
		}
		old := filepath.Join(s.root, entry.Name())
		if err := inUse(old); err != nil {
			return err
		}
		if err := os.RemoveAll(old); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return syncDir(s.root)
	} else if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), deleteLockWait)
	defer cancel()
	unlock, err := s.LockSlot(ctx, userID, "")
	if err != nil {
		return err
	}
	defer unlock()
	if err := inUse(dir); err != nil {
		return err
	}
	// Atomically remove the entire layout from the live namespace before
	// removing any markers or images. '~' makes the tombstone unbootable.
	tombstone := filepath.Join(s.root, prefix+strconv.FormatInt(time.Now().UnixNano(), 10))
	if err := renameNoReplace(dir, tombstone); err != nil {
		return err
	}
	if err := os.RemoveAll(tombstone); err != nil {
		return err
	}
	return syncDir(s.root)
}

const deleteLockWait = 5 * time.Minute

// removeSlot refuses while any image under dir backs a loop device (a VM
// still uses it: the caller's teardown raced a create). Otherwise it renames
// dir to a short top-level <root>/~del-<ns> tombstone (one atomic step:
// scripts/backup-homes.sh never enumerates '~' entries, nor sees a half-deleted
// slot), then removes it. A tombstone left by a crash is inert.
func removeSlot(root, dir string) error {
	if err := inUse(dir); err != nil {
		return err
	}
	tomb := filepath.Join(root, fmt.Sprintf("~del-%d", time.Now().UnixNano()))
	if err := renameNoReplace(dir, tomb); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return os.RemoveAll(tomb)
}

// InUse fails if an image of the slot (user: all of the user's slots) backs a
// loop device, or if that cannot be determined.
func (s *Store) InUse(userID, orgID string) error {
	dir, err := s.dirFor(userID, orgID)
	if err != nil {
		return err
	}
	return inUse(dir)
}

func inUse(dir string) error {
	if err := checkTreeDetached(dir); err != nil {
		return err
	}
	loop, err := attachedUnder(dir)
	if err == nil && loop == "" {
		loop, err = attachedByInode(dir)
	}
	if err == nil && loop != "" {
		err = fmt.Errorf("%s: an image under it is attached to %s (a VM is using it)", dir, loop)
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInUse, err)
	}
	return nil
}

// loopList lists bound loops with their backing file identity (a var for tests).
var loopList = func() ([]byte, error) {
	return exec.Command("losetup", "-l", "-J", "-O", "NAME,BACK-MAJ:MIN,BACK-INO").Output()
}

// attachedByInode matches every file under dir against the device/inode of
// every bound loop's backing file, so bind-mount and other path aliases are
// covered. A loop whose backing identity can't be read fails closed.
func attachedByInode(dir string) (string, error) {
	out, err := loopList()
	if err != nil {
		return "", fmt.Errorf("losetup -l: %w", err)
	}
	type loopRow struct {
		Name   string  `json:"name"`
		MajMin *string `json:"back-maj:min"`
		Ino    *uint64 `json:"back-ino"`
	}
	var l struct {
		Loops *[]loopRow `json:"loopdevices"`
	}
	if len(bytes.TrimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &l); err != nil {
			return "", fmt.Errorf("losetup -l: %w", err)
		}
		if l.Loops == nil { // {}, null, {"loopdevices":null}: unknown, not "no loops"
			return "", fmt.Errorf("losetup -l: no loopdevices list in %q", bytes.TrimSpace(out))
		}
	}
	type fileID struct{ maj, min, ino uint64 }
	bound := map[fileID]string{}
	var loops []loopRow
	if l.Loops != nil {
		loops = *l.Loops
	}
	for _, lp := range loops {
		if lp.MajMin == nil || lp.Ino == nil {
			return "", fmt.Errorf("%s: backing file identity unreadable", lp.Name)
		}
		// Numeric: some util-linux versions pad BACK-MAJ:MIN.
		maj, min, ok := strings.Cut(strings.TrimSpace(*lp.MajMin), ":")
		a, errA := strconv.ParseUint(maj, 10, 32)
		b, errB := strconv.ParseUint(min, 10, 32)
		if !ok || errA != nil || errB != nil {
			return "", fmt.Errorf("%s: malformed backing file identity %q", lp.Name, *lp.MajMin)
		}
		bound[fileID{a, b, *lp.Ino}] = lp.Name
	}
	var found string
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if p == dir && errors.Is(err, os.ErrNotExist) {
				return filepath.SkipAll
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		var st syscall.Stat_t
		if err := syscall.Stat(p, &st); err != nil {
			return err
		}
		if n, ok := bound[fileID{uint64(unix.Major(uint64(st.Dev))), uint64(unix.Minor(uint64(st.Dev))), st.Ino}]; ok {
			found = n
			return filepath.SkipAll
		}
		return nil
	})
	return found, err
}

// sysBlock is the sysfs loop listing (a var for tests).
var sysBlock = "/sys/block"

// attachedUnder returns the first loop device whose backing file is under
// dir (symlinks in dir resolved: sysfs shows the kernel's path). Any read
// error fails closed.
func attachedUnder(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil // no slot, nothing to delete
	}
	if err != nil {
		return "", err
	}
	ents, err := os.ReadDir(sysBlock)
	if err != nil {
		return "", err
	}
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), "loop") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(sysBlock, e.Name(), "loop", "backing_file"))
		if errors.Is(err, os.ErrNotExist) {
			continue // unbound or detached meanwhile
		}
		if err != nil {
			return "", err
		}
		if p := strings.TrimSuffix(string(b), "\n"); strings.HasPrefix(p, real+"/") || strings.HasPrefix(p, dir+"/") {
			return e.Name(), nil
		}
	}
	return "", nil
}

// DeleteOrg removes one team's persistent home image for a user (leaving their
// private home and other teams untouched).
func (s *Store) DeleteOrg(userID, orgID string) error {
	if orgID == "" {
		return fmt.Errorf("org_id required")
	}
	dir, err := s.dirFor(userID, orgID)
	if err != nil {
		return err
	}
	if err := s.realDirs(dir); err != nil {
		return fmt.Errorf("%w: %v", ErrInUse, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), deleteLockWait)
	defer cancel()
	unlock, err := s.LockSlot(ctx, userID, orgID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.realDirs(dir); err != nil {
		return fmt.Errorf("%w: %v", ErrInUse, err)
	}
	privDir, _ := s.dirFor(userID, "")
	fence, err := readIntent(privDir)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInUse, err)
	}
	if fence.org == orgID && fence.ino != 0 {
		if private, err := imageInfo(filepath.Join(privDir, "home.img")); err != nil || private != nil {
			return fmt.Errorf("%w: private image present or unverifiable during absorb into %s (err=%v)", ErrInUse, orgID, err)
		}
	}
	if err := inUse(dir); err != nil {
		return err
	}
	// Journal the deletion before changing the tree. A crash leaves the target
	// blocked until delete is retried; other orgs and the private fence survive.
	transition := fence.org == orgID && fence.phase != "deleted"
	if transition {
		if err := writeDurable(privDir, absorbedIntoFile, orgID+" deleting"); err != nil {
			return err
		}
	}
	if err := removeSlot(s.root, dir); err != nil {
		return err
	}
	if !transition {
		return nil
	}
	if err := syncDir(filepath.Dir(dir)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return writeDurable(privDir, absorbedIntoFile, orgID+" deleted")
}

// growDisk extends a sparse ext4 image and its filesystem to size bytes. The
// image is not mounted here (one sandbox per (user, org) slot, called before the VM
// attaches), so an offline resize2fs is safe; it requires a clean fs, hence
// the preen fsck first.
func growDisk(path string, size int64) error {
	if err := os.Truncate(path, size); err != nil {
		return fmt.Errorf("grow %s: %w", path, err)
	}
	if out, err := exec.Command("e2fsck", "-fp", path).CombinedOutput(); err != nil {
		// exit 1 = errors corrected; only ≥2 is a real failure
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() > 1 {
			return fmt.Errorf("e2fsck %s: %v: %s", path, err, out)
		}
	}
	if out, err := exec.Command("resize2fs", path).CombinedOutput(); err != nil {
		return fmt.Errorf("resize2fs %s: %v: %s", path, err, out)
	}
	return nil
}

var validID = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func ValidID(v string) bool {
	return v != "" && v != "." && v != ".." && len(v) <= 128 && validID.MatchString(v)
}

func (s *Store) dirFor(userID, orgID string) (string, error) {
	if !ValidID(userID) {
		return "", fmt.Errorf("invalid user_id %q", userID)
	}
	if orgID == "" {
		return filepath.Join(s.root, userID), nil
	}
	if !ValidID(orgID) {
		return "", fmt.Errorf("invalid org_id %q", orgID)
	}
	return filepath.Join(s.root, userID, "orgs", orgID), nil
}

func (s *Store) dir(userID string) (string, error) { return s.dirFor(userID, "") }

// shrinkHeadroom: a shrink must leave the fs at least this much bigger than
// its data, so the guest isn't left with a full home (fatal, see EnsureDisk).
const shrinkHeadroom = 1.2

// shrinkDisk shrinks an unmounted ext4 image to size bytes only when its data
// fits with headroom; otherwise it leaves the image untouched.
func shrinkDisk(path string, size int64) error {
	if out, err := exec.Command("e2fsck", "-fp", path).CombinedOutput(); err != nil {
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() > 1 {
			return fmt.Errorf("e2fsck %s: %v: %s", path, err, out)
		}
	}
	out, err := exec.Command("resize2fs", "-P", path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("resize2fs -P %s: %v: %s", path, err, out)
	}
	minBlocks, err := lastNumber(out)
	if err != nil {
		return fmt.Errorf("parse resize2fs -P %q: %v", out, err)
	}
	hdr, err := exec.Command("dumpe2fs", "-h", path).Output()
	if err != nil {
		return fmt.Errorf("dumpe2fs %s: %v", path, err)
	}
	blockSize, err := lastNumber(blockSizeLine.Find(hdr))
	if err != nil {
		return fmt.Errorf("parse block size: %v", err)
	}
	if float64(minBlocks*blockSize)*shrinkHeadroom > float64(size) {
		return nil
	}
	if out, err := exec.Command("resize2fs", path, fmt.Sprintf("%dK", size/1024)).CombinedOutput(); err != nil {
		return fmt.Errorf("resize2fs %s: %v: %s", path, err, out)
	}
	return os.Truncate(path, size)
}

var blockSizeLine = regexp.MustCompile(`(?m)^Block size:\s*\d+`)

func lastNumber(b []byte) (int64, error) {
	var n int64
	_, err := fmt.Sscanf(string(b[bytes.LastIndexAny(bytes.TrimSpace(b), ": ")+1:]), "%d", &n)
	return n, err
}

// DiskMiBFor is the current size of the home image for (userID, orgID) (0 if none yet).
func (s *Store) DiskMiBFor(userID, orgID string) uint64 {
	dir, err := s.dirFor(userID, orgID)
	if err != nil {
		return 0
	}
	st, err := os.Stat(filepath.Join(dir, "home.img"))
	if err != nil {
		return 0
	}
	return uint64(st.Size() / (1024 * 1024))
}

// DiskMiB is the current size of the user's private home image (0 if none yet).
func (s *Store) DiskMiB(userID string) uint64 { return s.DiskMiBFor(userID, "") }

// LockSlot locks the (user, org) slot, waiting until ctx is done: an exclusive
// flock on the slot directory (<root>/<user> for the private slot,
// <root>/<user>/orgs/<org> for a team), plus for a team slot a shared one on
// <root>/<user>, which Delete takes exclusively. scripts/backup-homes.sh takes
// the same exclusive lock while it checks and copies an image, so hold it from
// the first change to the image through its loop attach.
func (s *Store) LockSlot(ctx context.Context, userID, orgID string) (unlock func(), err error) {
	udir, err := s.dirFor(userID, "")
	if err != nil {
		return nil, err
	}
	if orgID == "" {
		return lockDir(ctx, udir, syscall.LOCK_EX)
	}
	dir, err := s.dirFor(userID, orgID)
	if err != nil {
		return nil, err
	}
	uu, err := lockDir(ctx, udir, syscall.LOCK_SH)
	if err != nil {
		return nil, err
	}
	ou, err := lockDir(ctx, dir, syscall.LOCK_EX)
	if err != nil {
		uu()
		return nil, err
	}
	return func() { ou(); uu() }, nil
}

// LockAbsorbSlots locks both slot directories in parent-first order. The
// private exclusive lock already covers the parent, so taking LockSlot for
// the team here would deadlock trying to acquire a second (shared) parent lock.
func (s *Store) LockAbsorbSlots(ctx context.Context, userID, orgID string) (func(), error) {
	if orgID == "" {
		return nil, fmt.Errorf("org_id required")
	}
	dir, err := s.dirFor(userID, orgID)
	if err != nil {
		return nil, err
	}
	privateUnlock, err := s.LockSlot(ctx, userID, "")
	if err != nil {
		return nil, err
	}
	teamUnlock, err := lockDir(ctx, dir, syscall.LOCK_EX)
	if err != nil {
		privateUnlock()
		return nil, err
	}
	return func() { teamUnlock(); privateUnlock() }, nil
}

// lockDir flocks dir (created if missing), retrying until ctx is done, and
// makes sure the lock is on the directory the path names now.
func lockDir(ctx context.Context, dir string, how int) (unlock func(), err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		if err == nil {
			if same, err := sameDir(f, dir); err != nil || !same {
				f.Close()
				if err != nil {
					return nil, err
				}
				// replaced (deleted and recreated) while we waited: lock the new one
				return lockDir(ctx, dir, how)
			}
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, fmt.Errorf("lock %s: %w", dir, err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, fmt.Errorf("home disk busy (backup copying it): %w", ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func sameDir(f *os.File, dir string) (bool, error) {
	a, err := f.Stat()
	if err != nil {
		return false, err
	}
	b, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, os.MkdirAll(dir, 0o755)
	}
	if err != nil {
		return false, err
	}
	return os.SameFile(a, b), nil
}

func checkHomeMaint(dir string) error {
	m := filepath.Join(dir, ".home-maint")
	if _, err := os.Lstat(m); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			err = fmt.Errorf("%s exists: verify the disk and clear the interrupted maintenance marker", m)
		}
		return fmt.Errorf("%w: %v", ErrInUse, err)
	}
	return nil
}

// maint runs fn, which modifies the image in dir in place, behind a durable
// .home-maint marker. The marker stays if fn fails or the process dies; then
// this slot refuses maintenance, and scripts/backup-homes.sh refuses the image,
// until an operator has checked the image and removed the marker. Only an
// undone error (fn durably restored the slot, e.g. removed the image it just
// created) clears the marker.
func maint(dir string, fn func() error) error {
	m := filepath.Join(dir, ".home-maint")
	f, err := os.OpenFile(m, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s exists: an earlier resize/create of this home disk was interrupted; check the image, then remove the marker", m)
	}
	if err != nil {
		return err
	}
	f.Close()
	if err := syncDir(dir); err != nil {
		return err
	}
	if err := fn(); err != nil {
		var u undone
		if errors.As(err, &u) && os.Remove(m) == nil {
			syncDir(dir) // best effort: a marker that comes back only blocks retries
		}
		return err
	}
	if err := os.Remove(m); err != nil {
		return err
	}
	return syncDir(dir)
}

// undone wraps a maintenance error after which the slot is durably as before.
type undone struct{ error }

func (u undone) Unwrap() error { return u.error }

// removeNew durably removes an image this create made, then reports err as undone.
func removeNew(path string, err error) error {
	if os.Remove(path) != nil || syncDir(filepath.Dir(path)) != nil {
		return err
	}
	return undone{err}
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// ShrinkDiskFor tries to bring an existing image down to sizeMiB.
func (s *Store) ShrinkDiskFor(userID, orgID string, sizeMiB uint64) error {
	dir, err := s.dirFor(userID, orgID)
	if err != nil {
		return err
	}
	floor, err := readFloor(dir)
	if err != nil {
		return err // unknown floor: never shrink
	}
	sizeMiB = max(sizeMiB, floor)
	path := filepath.Join(dir, "home.img")
	st, err := imageInfo(path)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInUse, err)
	}
	if st == nil || imageMiB(st) <= sizeMiB {
		return nil
	}
	if err := checkDetached(path); err != nil {
		return err
	}
	return maint(dir, func() error { return shrinkDisk(path, int64(sizeMiB)*1024*1024) })
}

// ShrinkDisk tries to bring the user's private home image down to sizeMiB.
func (s *Store) ShrinkDisk(userID string, sizeMiB uint64) error {
	return s.ShrinkDiskFor(userID, "", sizeMiB)
}

// EnsureDisk returns the path to the user's private home.img.
func (s *Store) EnsureDisk(userID string, sizeMiB uint64) (string, error) {
	return s.EnsureDiskFor(userID, "", sizeMiB)
}

// EnsureDiskFor returns the path to home.img for (userID, orgID), creating +
// formatting it (sparse, size_mib ceiling) on first call. Idempotent: grows
// when smaller, never reformats or shrinks.
// openNew creates a new image (a var for tests).
var openNew = os.OpenFile

func (s *Store) EnsureDiskFor(userID, orgID string, sizeMiB uint64) (string, error) {
	dir, err := s.dirFor(userID, orgID)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "home.img")
	if err := checkHomeMaint(dir); err != nil {
		return "", err
	}
	st, err := imageInfo(path)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInUse, err)
	}
	if st != nil {
		if err := checkDetached(path); err != nil {
			return "", err
		}
		want := int64(sizeMiB) * 1024 * 1024
		if st.Size() < want {
			if err := maint(dir, func() error { return growDisk(path, want) }); err != nil {
				return "", err
			}
		}
		return path, nil
	}
	err = maint(dir, func() error {
		f, err := openNew(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil { // e.g. ENOSPC on inodes: undone only if provably nothing was created
			if _, e := os.Lstat(path); errors.Is(e, os.ErrNotExist) && syncDir(dir) == nil {
				return undone{err}
			}
			return err
		}
		if err := f.Truncate(int64(sizeMiB) * 1024 * 1024); err != nil {
			f.Close()
			return removeNew(path, err)
		}
		f.Close()
		// lazy init keeps mkfs near-instant on a large sparse file.
		cmd := exec.Command("mkfs.ext4", "-F", "-E", "lazy_itable_init=1,lazy_journal_init=1", path)
		if out, err := cmd.CombinedOutput(); err != nil {
			return removeNew(path, fmt.Errorf("mkfs.ext4: %v: %s", err, out))
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return path, nil
}
