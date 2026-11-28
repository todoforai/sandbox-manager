package userhome

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
)

// Store manages each user's persistent $HOME disk image. Each user gets one
// home.img (ext4) at <root>/<userId>/home.img, attached to their sandbox VM as
// an extra drive.
//
// Simpler than the old Rust version: NO flock / eviction machinery. The service
// layer guarantees one sandbox per user, so there is never a second mounter.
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
	return os.RemoveAll(dir)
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
	return os.RemoveAll(dir)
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

// ShrinkDiskFor tries to bring an existing image down to sizeMiB.
func (s *Store) ShrinkDiskFor(userID, orgID string, sizeMiB uint64) error {
	if s.DiskMiBFor(userID, orgID) <= sizeMiB {
		return nil
	}
	dir, err := s.dirFor(userID, orgID)
	if err != nil {
		return err
	}
	return shrinkDisk(filepath.Join(dir, "home.img"), int64(sizeMiB)*1024*1024)
}

// ShrinkDisk tries to bring the user's private home image down to sizeMiB.
func (s *Store) ShrinkDisk(userID string, sizeMiB uint64) error { return s.ShrinkDiskFor(userID, "", sizeMiB) }

// EnsureDisk returns the path to the user's private home.img.
func (s *Store) EnsureDisk(userID string, sizeMiB uint64) (string, error) {
	return s.EnsureDiskFor(userID, "", sizeMiB)
}

// EnsureDiskFor returns the path to home.img for (userID, orgID), creating +
// formatting it (sparse, size_mib ceiling) on first call. Idempotent: grows
// when smaller, never reformats or shrinks.
func (s *Store) EnsureDiskFor(userID, orgID string, sizeMiB uint64) (string, error) {
	dir, err := s.dirFor(userID, orgID)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "home.img")
	if st, err := os.Stat(path); err == nil {
		want := int64(sizeMiB) * 1024 * 1024
		if st.Size() < want {
			if err := growDisk(path, want); err != nil {
				return "", err
			}
		}
		return path, nil
	}
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	if err := f.Truncate(int64(sizeMiB) * 1024 * 1024); err != nil {
		f.Close()
		return "", err
	}
	f.Close()
	// lazy init keeps mkfs near-instant on a large sparse file.
	cmd := exec.Command("mkfs.ext4", "-F", "-E", "lazy_itable_init=1,lazy_journal_init=1", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		os.Remove(path)
		return "", fmt.Errorf("mkfs.ext4: %v: %s", err, out)
	}
	return path, nil
}
