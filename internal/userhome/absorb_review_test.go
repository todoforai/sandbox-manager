package userhome

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func withCompatFloor(t *testing.T, floor string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("COMPAT_DIR", dir)
	if floor != "" {
		put(t, filepath.Join(dir, "sandbox-manager.min"), floor)
	}
}

// A partial restore brings back the team disk and its floor but not the fence.
func TestOrphanFloorWithoutFenceFailsClosed(t *testing.T) {
	withCompatFloor(t, "1\n")
	s := absorbStore(t)
	put(t, filepath.Join(s.root, "u", "home.img"), "personal")
	put(t, filepath.Join(s.root, "u", "orgs", "o", "home.img"), "team")
	if res, err := s.AbsorbPrivate("u", "o"); err != nil || !res.Moved {
		t.Fatalf("absorb: %+v %v", res, err)
	}
	if err := os.Remove(filepath.Join(s.root, "u", absorbedIntoFile)); err != nil {
		t.Fatal(err)
	}
	if err := s.ValidateCreate("u", "", false); !errors.Is(err, ErrInUse) {
		t.Fatalf("private create with orphan floor: %v", err)
	}
	if err := s.ValidateCreate("u", "o", false); !errors.Is(err, ErrInUse) {
		t.Fatalf("team create on orphan floor: %v", err)
	}
	if err := s.ValidateCreate("u", "other", false); err != nil {
		t.Fatalf("unrelated team create: %v", err)
	}
	// A new Personal disk must not be promoted over the survivor.
	put(t, filepath.Join(s.root, "u", "home.img"), "fresh")
	if _, err := s.AbsorbPrivate("u", "o"); !errors.Is(err, ErrInUse) {
		t.Fatalf("absorb over orphan floor: %v", err)
	}
	if read(t, filepath.Join(s.root, "u", "orgs", "o", "home.img")) != "personal" {
		t.Fatal("survivor displaced")
	}
}

func TestAbsorbRefusesSymlinkedSlotDirs(t *testing.T) {
	s := absorbStore(t)
	put(t, filepath.Join(s.root, "u", "home.img"), "personal")
	victim := filepath.Join(s.root, "v", "orgs", "x")
	put(t, filepath.Join(victim, "home.img"), "victim")
	if err := os.MkdirAll(filepath.Join(s.root, "u", "orgs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(s.root, "u", "orgs", "o")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NeedsMove("u", "o"); !errors.Is(err, ErrInUse) {
		t.Fatalf("NeedsMove through symlink: %v", err)
	}
	if _, err := s.AbsorbPrivate("u", "o"); !errors.Is(err, ErrInUse) {
		t.Fatalf("absorb through symlink: %v", err)
	}
	if read(t, filepath.Join(victim, "home.img")) != "victim" || !exists(filepath.Join(s.root, "u", "home.img")) {
		t.Fatal("layout changed")
	}
}

func TestAbsorbedSlotBootNeedsCompatFloor(t *testing.T) {
	withCompatFloor(t, "")
	s := absorbStore(t)
	put(t, filepath.Join(s.root, "u", "home.img"), "personal")
	if _, err := s.AbsorbPrivate("u", "o"); err != nil {
		t.Fatal(err)
	}
	if err := s.ValidateCreate("u", "o", false); !errors.Is(err, ErrCompatFloor) {
		t.Fatalf("absorbed team boot without floor: %v", err)
	}
	if err := s.ValidateCreate("u", "other", false); err != nil {
		t.Fatalf("unrelated team: %v", err)
	}
	withCompatFloor(t, "1\n")
	if err := s.ValidateCreate("u", "o", false); err != nil {
		t.Fatalf("with floor: %v", err)
	}
}

func TestSameMount(t *testing.T) {
	d := t.TempDir()
	if err := sameMount(d, filepath.Join(d, "orgs", "missing")); err != nil {
		t.Fatalf("same dir: %v", err)
	}
	if _, err := os.Stat("/proc/self"); err == nil {
		if err := sameMount(d, "/proc/self"); err == nil {
			t.Fatal("different mounts reported equal")
		}
	}
}

func TestPendingFloorAboveImageAndZeroFloorRejected(t *testing.T) {
	s := absorbStore(t)
	put(t, filepath.Join(s.root, "u", "home.img"), "personal") // 1 MiB rounded up
	floor := filepath.Join(s.root, "u", "orgs", "o", absorbedFloorFile)
	put(t, floor, "5\n")
	put(t, filepath.Join(s.root, "u", absorbedIntoFile), "o 0\n")
	if _, err := s.NeedsMove("u", "o"); err == nil {
		t.Fatal("pending floor above the private image accepted")
	}
	os.Remove(filepath.Join(s.root, "u", absorbedIntoFile))
	put(t, floor, "0\n")
	if err := s.ValidateCreate("u", "", false); err == nil {
		t.Fatal("zero floor treated as absent")
	}
}

func TestDeleteOrgRefusesSymlinkedOrgsDir(t *testing.T) {
	s := absorbStore(t)
	victim := filepath.Join(s.root, "v", "orgs")
	put(t, filepath.Join(victim, "o", "home.img"), "victim")
	os.MkdirAll(filepath.Join(s.root, "u"), 0o755)
	if err := os.Symlink(victim, filepath.Join(s.root, "u", "orgs")); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteOrg("u", "o"); !errors.Is(err, ErrInUse) {
		t.Fatalf("DeleteOrg through symlink: %v", err)
	}
	if read(t, filepath.Join(victim, "o", "home.img")) != "victim" {
		t.Fatal("victim touched")
	}
}
