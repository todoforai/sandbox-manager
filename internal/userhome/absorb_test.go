package userhome

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func absorbStore(t *testing.T) *Store {
	t.Helper()
	withLoops(t, `{"loopdevices":[]}`)
	orig := attachedLoops
	attachedLoops = func(string) ([]string, error) { return nil, nil }
	t.Cleanup(func() { attachedLoops = orig })
	return New(t.TempDir())
}

func put(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAbsorbPrivateArchivesTeamDiskAndIsIdempotent(t *testing.T) {
	s := absorbStore(t)
	priv, team := filepath.Join(s.root, "u", "home.img"), filepath.Join(s.root, "u", "orgs", "o", "home.img")
	put(t, priv, "personal")
	put(t, team, "team")

	res, err := s.AbsorbPrivate("u", "o")
	if err != nil || !res.Moved || res.Archived == "" {
		t.Fatalf("absorb: %+v %v", res, err)
	}
	if read(t, team) != "personal" || read(t, res.Archived) != "team" || exists(priv) {
		t.Fatal("wrong layout after absorb")
	}
	if pending, err := s.NeedsMove("u", "o"); pending || err != nil {
		t.Fatalf("absorb state %q %v %v", "o", pending, err)
	}
	again, err := s.AbsorbPrivate("u", "o")
	if err != nil || again.Moved || again.Archived != "" || read(t, team) != "personal" {
		t.Fatalf("re-run not a no-op: %+v %v", again, err)
	}
	if archives, _ := filepath.Glob(team + ".archived-*"); len(archives) != 1 {
		t.Fatalf("archives: %v", archives)
	}
}

func TestAbsorbPrivateWithoutTeamDisk(t *testing.T) {
	s := absorbStore(t)
	put(t, filepath.Join(s.root, "u", "home.img"), "personal")
	res, err := s.AbsorbPrivate("u", "o")
	if err != nil || !res.Moved || res.Archived != "" {
		t.Fatalf("%+v %v", res, err)
	}
	if read(t, filepath.Join(s.root, "u", "orgs", "o", "home.img")) != "personal" {
		t.Fatal("not moved")
	}
}

func TestAbsorbPrivateResumesAfterCrash(t *testing.T) {
	s := absorbStore(t)
	priv, team := filepath.Join(s.root, "u", "home.img"), filepath.Join(s.root, "u", "orgs", "o", "home.img")
	put(t, priv, "personal")
	put(t, team, "team")
	// Crash after the markers and the archive, before the move.
	st, _ := os.Lstat(priv)
	put(t, filepath.Join(s.root, "u", absorbedIntoFile), "o "+strconv.FormatUint(inode(st), 10))
	put(t, filepath.Join(filepath.Dir(team), absorbedFloorFile), "1")
	if _, err := archive(team); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.NeedsMove("u", "o"); !pending || err != nil {
		t.Fatalf("state %q %v %v", "o", pending, err)
	}
	res, err := s.AbsorbPrivate("u", "o")
	if err != nil || !res.Moved || res.Archived != "" || exists(priv) || read(t, team) != "personal" {
		t.Fatalf("%+v %v", res, err)
	}
	if pending, _ := s.NeedsMove("u", "o"); pending {
		t.Fatal("still pending")
	}
}

func TestAbsorbWithoutPrivateFencesPrivateSlot(t *testing.T) {
	s := absorbStore(t)
	team := filepath.Join(s.root, "u", "orgs", "o", "home.img")
	put(t, team, "team")
	if res, err := s.AbsorbPrivate("u", "o"); err != nil || res.Moved {
		t.Fatalf("%+v %v", res, err)
	}
	if err := s.ValidateCreate("u", "", false); !errors.Is(err, ErrInUse) {
		t.Fatalf("not fenced: %v", err)
	}
	put(t, filepath.Join(s.root, "u", "home.img"), "fresh") // e.g. a direct private create
	if _, err := s.AbsorbPrivate("u", "o"); !errors.Is(err, ErrInUse) || read(t, team) != "team" {
		t.Fatalf("fresh private displaced team disk: %v", err)
	}
	if _, err := s.AbsorbPrivate("u", "other"); !errors.Is(err, ErrInUse) {
		t.Fatalf("absorb into a second team: %v", err)
	}
}

func TestBadMarkersFailClosed(t *testing.T) {
	s := absorbStore(t)
	put(t, filepath.Join(s.root, "u", "orgs", "o", absorbedFloorFile), "garbage")
	if err := s.ShrinkDiskFor("u", "o", 1); err == nil {
		t.Fatal("shrink with unreadable floor")
	}
	put(t, filepath.Join(s.root, "u", "home.img"), "personal")
	if _, err := s.AbsorbPrivate("u", "o"); !errors.Is(err, ErrInUse) {
		t.Fatalf("absorb with bad floor: %v", err)
	}
	put(t, filepath.Join(s.root, "u", absorbedIntoFile), "garbage")
	if _, err := s.NeedsMove("u", "o"); err == nil {
		t.Fatal("bad intent accepted")
	}
}

func TestAbsorbPrivateFailsClosed(t *testing.T) {
	s := absorbStore(t)
	priv, team := filepath.Join(s.root, "u", "home.img"), filepath.Join(s.root, "u", "orgs", "o", "home.img")
	put(t, priv, "personal")
	put(t, team, "team")

	attachedLoops = func(p string) ([]string, error) {
		if p == team {
			return []string{"/dev/loop42"}, nil
		}
		return nil, nil
	}
	if _, err := s.AbsorbPrivate("u", "o"); !errors.Is(err, ErrInUse) {
		t.Fatalf("attached team disk: %v", err)
	}
	attachedLoops = func(string) ([]string, error) { return nil, errors.New("no losetup") }
	if _, err := s.AbsorbPrivate("u", "o"); !errors.Is(err, ErrInUse) {
		t.Fatalf("unknown attach state: %v", err)
	}
	if read(t, priv) != "personal" || read(t, team) != "team" {
		t.Fatal("disks touched on failure")
	}

	// After an absorb, a reappeared private disk must not displace the team disk.
	attachedLoops = func(string) ([]string, error) { return nil, nil }
	if _, err := s.AbsorbPrivate("u", "o"); err != nil {
		t.Fatal(err)
	}
	put(t, priv, "fresh")
	if _, err := s.AbsorbPrivate("u", "o"); !errors.Is(err, ErrInUse) {
		t.Fatalf("reappeared private: %v", err)
	}
	if read(t, team) != "personal" || read(t, priv) != "fresh" {
		t.Fatal("disks touched on refused re-absorb")
	}
}

func TestArchiveNeverReplaces(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "home.img")
	put(t, img, "a")
	first, err := archive(img)
	if err != nil {
		t.Fatal(err)
	}
	put(t, img, "b")
	second, err := archive(img)
	if err != nil || second == first || read(t, first) != "a" || read(t, second) != "b" {
		t.Fatalf("%s %s %v", first, second, err)
	}
}

func TestShrinkNeverBelowAbsorbedFloor(t *testing.T) {
	s := absorbStore(t)
	priv := filepath.Join(s.root, "u", "home.img")
	put(t, priv, "")
	if err := os.Truncate(priv, 100<<20+1); err != nil { // floor rounds up to 101
		t.Fatal(err)
	}
	if _, err := s.AbsorbPrivate("u", "o"); err != nil {
		t.Fatal(err)
	}
	if f, _ := readFloor(filepath.Join(s.root, "u", "orgs", "o")); f != 101 {
		t.Fatalf("floor %d", f)
	}
	// Floor >= image: no resize attempted (would fail on a non-ext4 file).
	if err := s.ShrinkDiskFor("u", "o", 64); err != nil {
		t.Fatal(err)
	}
	if got := s.DiskMiBFor("u", "o"); got != 100 {
		t.Fatalf("shrunk to %d MiB", got)
	}
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestDanglingMarkerFailsClosed(t *testing.T) {
	s := absorbStore(t)
	os.MkdirAll(filepath.Join(s.root, "u", "orgs", "o"), 0o755)
	os.Symlink("/nonexistent", filepath.Join(s.root, "u", absorbedIntoFile))
	if _, err := s.NeedsMove("u", "o"); err == nil {
		t.Fatal("dangling fence accepted")
	}
	os.Symlink("/nonexistent", filepath.Join(s.root, "u", "orgs", "o", absorbedFloorFile))
	if err := s.ShrinkDiskFor("u", "o", 1); err == nil {
		t.Fatal("dangling floor accepted")
	}
}

func TestCrashAfterFenceBeforeFloorIsPending(t *testing.T) {
	s := absorbStore(t)
	priv := filepath.Join(s.root, "u", "home.img")
	put(t, priv, "personal")
	st, _ := os.Lstat(priv)
	put(t, filepath.Join(s.root, "u", absorbedIntoFile), "o "+strconv.FormatUint(inode(st), 10))
	if pending, err := s.NeedsMove("u", "o"); !pending || err != nil {
		t.Fatalf("%q %v %v", "o", pending, err)
	}
	if res, err := s.AbsorbPrivate("u", "o"); err != nil || !res.Moved {
		t.Fatalf("%+v %v", res, err)
	}
	if f, err := readFloor(filepath.Join(s.root, "u", "orgs", "o")); f != 1 || err != nil {
		t.Fatalf("floor %d %v", f, err)
	}
}

// A team "image" that is a symlink or directory is ambiguous: nothing moves, no marker is written.
func TestAbsorbRefusesNonRegularTeamImage(t *testing.T) {
	s := absorbStore(t)
	priv, team := filepath.Join(s.root, "u", "home.img"), filepath.Join(s.root, "u", "orgs", "o", "home.img")
	put(t, priv, "personal")
	put(t, filepath.Join(s.root, "elsewhere.img"), "x")
	os.MkdirAll(filepath.Dir(team), 0o755)
	if err := os.Symlink(filepath.Join(s.root, "elsewhere.img"), team); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AbsorbPrivate("u", "o"); !errors.Is(err, ErrInUse) {
		t.Fatalf("symlinked team image: %v", err)
	}
	if read(t, priv) != "personal" || exists(filepath.Join(s.root, "u", absorbedIntoFile)) {
		t.Fatal("state changed")
	}
	// A stale marker temp file (even a symlink) is never written through.
	os.Remove(team)
	put(t, filepath.Join(s.root, "victim"), "keep")
	if err := os.Symlink(filepath.Join(s.root, "victim"), filepath.Join(s.root, "u", absorbedIntoFile+".tmp")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AbsorbPrivate("u", "o"); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(s.root, "victim")) != "keep" {
		t.Fatal("marker written through stale .tmp symlink")
	}
}

// After a completed move, a missing team image is an error (never a fresh disk);
// a diskless fence ("<org> 0") stays fine.
func TestAbsorbStateMissingAbsorbedDisk(t *testing.T) {
	s := absorbStore(t)
	put(t, filepath.Join(s.root, "u", "home.img"), "personal")
	if _, err := s.AbsorbPrivate("u", "o"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NeedsMove("u", "o"); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(s.root, "u", "orgs", "o", "home.img"))
	if _, err := s.NeedsMove("u", "o"); err == nil {
		t.Fatal("missing absorbed disk not reported")
	}
	s2 := absorbStore(t)
	if _, err := s2.AbsorbPrivate("u", "o"); err != nil {
		t.Fatal(err)
	}
	if err := s2.ValidateCreate("u", "", false); !errors.Is(err, ErrInUse) {
		t.Fatal(err)
	}
}

func TestAbsorbRetryAndCreateRejectInconsistentCompletion(t *testing.T) {
	for _, damage := range []string{"missing-image", "missing-floor", "zero-floor", "short-image", "symlink-image", "wrong-team-inode", "different-private-inode"} {
		t.Run(damage, func(t *testing.T) {
			s := absorbStore(t)
			priv := filepath.Join(s.root, "u", "home.img")
			team := filepath.Join(s.root, "u", "orgs", "o", "home.img")
			floor := filepath.Join(filepath.Dir(team), absorbedFloorFile)
			put(t, priv, "personal")
			if res, err := s.AbsorbPrivate("u", "o"); err != nil || res.Outcome != Moved || res.DiskMiB == 0 {
				t.Fatalf("first: %+v %v", res, err)
			}
			if res, err := s.AbsorbPrivate("u", "o"); err != nil || res.Outcome != PreviouslyMoved || res.DiskMiB == 0 {
				t.Fatalf("retry: %+v %v", res, err)
			}
			var err error
			switch damage {
			case "missing-image":
				err = os.Remove(team)
			case "missing-floor":
				err = os.Remove(floor)
			case "zero-floor":
				put(t, floor, "0")
			case "short-image":
				put(t, floor, "2")
			case "symlink-image":
				if err := os.Rename(team, team+".saved"); err != nil {
					t.Fatal(err)
				}
				err = os.Symlink(team+".saved", team)
			case "wrong-team-inode":
				if err := os.Rename(team, team+".saved"); err != nil {
					t.Fatal(err)
				}
				put(t, team, "teamdisk") // same size, wrong provenance
			case "different-private-inode":
				put(t, priv, "unexpected private")
			}
			if err != nil {
				t.Fatal(err)
			}
			if res, err := s.AbsorbPrivate("u", "o"); !errors.Is(err, ErrInUse) || res.Outcome != "" {
				t.Fatalf("absorb returned %+v, %v", res, err)
			}
			if err := s.ValidateCreate("u", "o", false); !errors.Is(err, ErrInUse) {
				t.Fatal(err)
			}
			if err := s.ValidateCreate("u", "unrelated", false); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDisklessOutcomeDoesNotClaimExistingTeamDisk(t *testing.T) {
	s := absorbStore(t)
	put(t, filepath.Join(s.root, "u", "orgs", "o", "home.img"), "team")
	for i := 0; i < 2; i++ {
		if res, err := s.AbsorbPrivate("u", "o"); err != nil || res.Outcome != NoPrivateImage || res.DiskMiB != 0 {
			t.Fatalf("attempt %d: %+v %v", i, res, err)
		}
	}
}

func TestDeleteAbsorbedOrgKeepsFenceAndUnblocksOtherSlots(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		t.Run(strconv.FormatBool(interrupted), func(t *testing.T) {
			s := absorbStore(t)
			dir := filepath.Join(s.root, "u")
			put(t, filepath.Join(dir, "home.img"), "personal")
			if _, err := s.AbsorbPrivate("u", "o"); err != nil {
				t.Fatal(err)
			}
			if interrupted {
				put(t, filepath.Join(dir, absorbedIntoFile), "o deleting")
				if err := s.ValidateCreate("u", "o", false); !errors.Is(err, ErrInUse) {
					t.Fatal(err)
				}
				if err := s.ValidateCreate("u", "other", false); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.DeleteOrg("u", "o"); err != nil {
				t.Fatal(err)
			}
			if exists(filepath.Join(dir, "orgs", "o")) || read(t, filepath.Join(dir, absorbedIntoFile)) != "o deleted\n" {
				t.Fatal("wrong delete transition")
			}
			if err := s.ValidateCreate("u", "", false); !errors.Is(err, ErrInUse) {
				t.Fatal(err)
			}
			if err := s.ValidateCreate("u", "other", false); err != nil {
				t.Fatal(err)
			}
			if res, err := s.AbsorbPrivate("u", "other"); err != nil || res.Outcome != NoPrivateImage {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
}

func TestOfflineDiskOperationsAndDeleteRejectAttachmentsOrProbeFailure(t *testing.T) {
	for _, probeFailure := range []bool{false, true} {
		t.Run(strconv.FormatBool(probeFailure), func(t *testing.T) {
			s := absorbStore(t)
			put(t, filepath.Join(s.root, "u", "home.img"), "personal")
			if _, err := s.AbsorbPrivate("u", "o"); err != nil {
				t.Fatal(err)
			}
			team := filepath.Join(s.root, "u", "orgs", "o", "home.img")
			if err := os.Truncate(team, 3<<20); err != nil {
				t.Fatal(err)
			}
			attachedLoops = func(path string) ([]string, error) {
				if path != team {
					return nil, nil
				}
				if probeFailure {
					return nil, errors.New("losetup failed")
				}
				return []string{"/dev/loop42"}, nil
			}
			for _, size := range []uint64{3, 4} { // second attach and grow
				if _, err := s.EnsureDiskFor("u", "o", size); !errors.Is(err, ErrInUse) {
					t.Fatalf("ensure: %v", err)
				}
			}
			if err := s.ShrinkDiskFor("u", "o", 1); !errors.Is(err, ErrInUse) {
				t.Fatalf("shrink: %v", err)
			}
			if err := s.DeleteOrg("u", "o"); !errors.Is(err, ErrInUse) {
				t.Fatalf("delete org: %v", err)
			}
			if err := s.Delete("u"); !errors.Is(err, ErrInUse) {
				t.Fatalf("delete user: %v", err)
			}
			if s.DiskMiBFor("u", "o") != 3 || !exists(filepath.Join(s.root, "u", absorbedIntoFile)) {
				t.Fatal("disk or fence was modified")
			}
		})
	}
}

func TestDeleteRejectsMountWithinTree(t *testing.T) {
	s := absorbStore(t)
	orig := readMountInfo
	t.Cleanup(func() { readMountInfo = orig })
	dir := filepath.Join(s.root, "u", "orgs", "o")
	put(t, filepath.Join(dir, "home.img"), "team")
	readMountInfo = func() ([]byte, error) {
		return []byte("22 11 0:1 / " + dir + `/mount\040point rw - tmpfs tmpfs rw` + "\n"), nil
	}
	if err := s.DeleteOrg("u", "o"); !errors.Is(err, ErrInUse) {
		t.Fatal(err)
	}
	readMountInfo = func() ([]byte, error) { return nil, errors.New("cannot read mountinfo") }
	if err := s.DeleteOrg("u", "o"); !errors.Is(err, ErrInUse) {
		t.Fatal(err)
	}
	if !exists(filepath.Join(dir, "home.img")) {
		t.Fatal("team disk removed")
	}
}

func TestDeleteOrgRefusesPendingAbsorb(t *testing.T) {
	s := absorbStore(t)
	priv := filepath.Join(s.root, "u", "home.img")
	put(t, priv, "personal")
	st, err := os.Stat(priv)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(filepath.Dir(priv), absorbedIntoFile)
	pending := "o " + strconv.FormatUint(inode(st), 10)
	put(t, marker, pending)
	if err := s.DeleteOrg("u", "o"); !errors.Is(err, ErrInUse) {
		t.Fatal(err)
	}
	if read(t, marker) != pending || read(t, priv) != "personal" {
		t.Fatal("pending absorb damaged")
	}
}

func TestDeleteUserResumesOnlyItsOwnTombstones(t *testing.T) {
	s := absorbStore(t)
	live := filepath.Join(s.root, "u")
	old := filepath.Join(s.root, "~del-u-123")
	other := filepath.Join(s.root, "~del-u-other-123", "home.img")
	put(t, filepath.Join(live, "home.img"), "personal")
	if _, err := s.AbsorbPrivate("u", "o"); err != nil {
		t.Fatal(err)
	}
	if err := renameNoReplace(live, old); err != nil {
		t.Fatal(err)
	}
	put(t, other, "other user")
	if exists(live) || ValidID(filepath.Base(old)) || !exists(filepath.Join(old, absorbedIntoFile)) {
		t.Fatal("partial deletion exposed the live namespace")
	}
	attachedLoops = func(string) ([]string, error) { return []string{"/dev/loop42"}, nil }
	if err := s.Delete("u"); !errors.Is(err, ErrInUse) || !exists(old) {
		t.Fatalf("attached tombstone: %v", err)
	}
	attachedLoops = func(string) ([]string, error) { return nil, nil }
	if err := s.Delete("u"); err != nil {
		t.Fatal(err)
	}
	if exists(old) || read(t, other) != "other user" {
		t.Fatal("wrong tombstones removed")
	}
	put(t, filepath.Join(live, "home.img"), "recreated user")
	if err := s.Delete("u"); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(s.root)
	if err != nil || len(entries) != 1 || entries[0].Name() != "~del-u-other-123" {
		t.Fatalf("clean delete: %v %v", entries, err)
	}
}

func TestDeleteResolvesSymlinkedHomesRootBeforeComparingMounts(t *testing.T) {
	s := absorbStore(t)
	orig := readMountInfo
	t.Cleanup(func() { readMountInfo = orig })
	real := filepath.Join(s.root, "real")
	alias := filepath.Join(s.root, "alias")
	put(t, filepath.Join(real, "u", "home.img"), "personal")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	readMountInfo = func() ([]byte, error) {
		return []byte("22 11 0:1 / " + filepath.Join(real, "u", "mounted") + " rw - tmpfs tmpfs rw\n"), nil
	}
	if err := New(alias).Delete("u"); !errors.Is(err, ErrInUse) {
		t.Fatalf("expected mount conflict: %v", err)
	}
	if !exists(filepath.Join(real, "u", "home.img")) {
		t.Fatal("removed image under mounted tree")
	}
}
