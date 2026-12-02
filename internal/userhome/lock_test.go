package userhome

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

	"golang.org/x/sys/unix"
)

func TestLockSlotExclusive(t *testing.T) {
	s := New(t.TempDir())
	unlock, err := s.LockSlot(context.Background(), "u1", "o1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := s.LockSlot(ctx, "u1", "o1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second lock while held: %v", err)
	}
	if u, err := s.LockSlot(context.Background(), "u1", "o2"); err != nil { // other team slot: independent
		t.Fatal(err)
	} else {
		u()
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel2()
	if _, err := s.LockSlot(ctx2, "u1", ""); !errors.Is(err, context.DeadlineExceeded) { // private slot = the user dir
		t.Fatalf("private slot lock while a team slot is held: %v", err)
	}
	unlock()
	if u, err := s.LockSlot(context.Background(), "u1", "o1"); err != nil {
		t.Fatalf("after unlock: %v", err)
	} else {
		u()
	}
}

func TestLockSlotReplacedDir(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	unlock, err := s.LockSlot(context.Background(), "u1", "")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		u, err := s.LockSlot(context.Background(), "u1", "")
		if err == nil {
			defer u()
			// the lock we got must be on the directory now at the path
			f, _ := os.Open(filepath.Join(root, "u1"))
			defer f.Close()
			if same, _ := sameDir(f, filepath.Join(root, "u1")); !same {
				err = errors.New("not same")
			}
		}
		got <- err
	}()
	time.Sleep(300 * time.Millisecond)
	// delete + recreate the slot while the waiter holds an fd on the old one;
	// someone else locks the new directory
	os.Rename(filepath.Join(root, "u1"), filepath.Join(root, "gone"))
	os.Mkdir(filepath.Join(root, "u1"), 0o755)
	other, _ := os.Open(filepath.Join(root, "u1"))
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	unlock()
	select {
	case err := <-got:
		t.Fatalf("waiter got the lock while the new directory is locked: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	other.Close()
	if err := <-got; err != nil {
		t.Fatal(err)
	}
}

func TestEnsureDiskRefusesMarker(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	os.MkdirAll(filepath.Join(root, "u1"), 0o755)
	os.WriteFile(filepath.Join(root, "u1", "home.img"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "u1", ".home-maint"), nil, 0o644)
	if _, err := s.EnsureDiskFor("u1", "", 0); err == nil {
		t.Fatal("returned an image with a leftover .home-maint")
	}
}

func TestMaintMarker(t *testing.T) {
	dir := t.TempDir()
	m := filepath.Join(dir, ".home-maint")
	if err := maint(dir, func() error {
		if _, err := os.Stat(m); err != nil {
			t.Fatalf("marker missing during fn: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m); !os.IsNotExist(err) {
		t.Fatal("marker left after success")
	}
	if err := maint(dir, func() error { return errors.New("boom") }); err == nil {
		t.Fatal("error swallowed")
	}
	if _, err := os.Stat(m); err != nil {
		t.Fatal("marker removed after failure")
	}
	ran := false
	if err := maint(dir, func() error { ran = true; return nil }); err == nil || ran {
		t.Fatalf("maintenance ran over a leftover marker: err=%v ran=%v", err, ran)
	}
	if _, err := os.Stat(m); err != nil {
		t.Fatal("leftover marker cleared without an operator")
	}
}

func TestDeleteWaitsForTeamCreate(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	unlock, err := s.LockSlot(context.Background(), "u1", "o1") // create in flight
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Delete("u1") }()
	select {
	case err := <-done:
		t.Fatalf("user delete ran during a team create: %v", err)
	case <-time.After(400 * time.Millisecond):
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(root); len(ents) != 0 {
		t.Fatalf("left behind: %v", ents)
	}
}

func TestDeleteRefusesAttached(t *testing.T) {
	root, sys := t.TempDir(), t.TempDir()
	old := sysBlock
	sysBlock = sys
	defer func() { sysBlock = old }()
	s := New(root)
	img := filepath.Join(root, "u1", "orgs", "o1", "home.img")
	if err := os.MkdirAll(filepath.Dir(img), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(img, nil, 0o644)
	os.MkdirAll(filepath.Join(sys, "loop7", "loop"), 0o755)
	os.WriteFile(filepath.Join(sys, "loop7", "loop", "backing_file"), []byte(img+"\n"), 0o644)
	for _, del := range []func() error{func() error { return s.DeleteOrg("u1", "o1") }, func() error { return s.Delete("u1") }} {
		if err := del(); err == nil || !strings.Contains(err.Error(), "loop7") {
			t.Fatalf("delete of an attached image: %v", err)
		}
		if _, err := os.Stat(img); err != nil {
			t.Fatal("attached image removed")
		}
	}
	os.RemoveAll(filepath.Join(sys, "loop7"))
	if err := s.Delete("u1"); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteOrgLongIDs(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	u, o := strings.Repeat("u", 128), strings.Repeat("o", 128)
	if err := os.MkdirAll(filepath.Join(root, u, "orgs", o), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteOrg(u, o); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(filepath.Join(root, u, "orgs")); len(ents) != 0 {
		t.Fatalf("left behind: %v", ents)
	}
}

func TestDeleteRefusesAttachedViaSymlinkRoot(t *testing.T) {
	real, sys, link := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "homes")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	old := sysBlock
	sysBlock = sys
	defer func() { sysBlock = old }()
	os.MkdirAll(filepath.Join(real, "u1"), 0o755)
	os.WriteFile(filepath.Join(real, "u1", "home.img"), nil, 0o644)
	os.MkdirAll(filepath.Join(sys, "loop3", "loop"), 0o755)
	os.WriteFile(filepath.Join(sys, "loop3", "loop", "backing_file"), []byte(filepath.Join(real, "u1", "home.img")+"\n"), 0o644)
	if err := New(link).Delete("u1"); err == nil {
		t.Fatal("deleted an attached image through a symlinked root")
	}
	sysBlock = filepath.Join(sys, "missing")
	os.RemoveAll(filepath.Join(sys, "loop3"))
	if err := New(link).Delete("u1"); err == nil {
		t.Fatal("deleted with an unreadable loop listing")
	}
}

func TestDeleteMissingSlot(t *testing.T) {
	s := New(t.TempDir())
	if err := s.Delete("nobody"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteOrg("nobody", "o"); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureDiskStatErrorFailsClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the mode-0 dir")
	}
	root := t.TempDir()
	s := New(root)
	dir := filepath.Join(root, "u1")
	os.MkdirAll(dir, 0o755)
	img := filepath.Join(dir, "home.img")
	os.WriteFile(img, []byte("data"), 0o644)
	os.Chmod(dir, 0)
	defer os.Chmod(dir, 0o755)
	if _, err := s.EnsureDiskFor("u1", "", 1); err == nil {
		t.Fatal("no error on an unreadable slot")
	}
	os.Chmod(dir, 0o755)
	if b, _ := os.ReadFile(img); string(b) != "data" {
		t.Fatal("image recreated")
	}
}

func TestInUseRelativeRoot(t *testing.T) {
	base, sys := t.TempDir(), t.TempDir()
	wd, _ := os.Getwd()
	defer os.Chdir(wd)
	os.Chdir(base)
	old := sysBlock
	sysBlock = sys
	defer func() { sysBlock = old }()
	os.MkdirAll(filepath.Join(base, "homes", "u1"), 0o755)
	os.MkdirAll(filepath.Join(sys, "loop2", "loop"), 0o755)
	real, _ := filepath.EvalSymlinks(base)
	os.WriteFile(filepath.Join(sys, "loop2", "loop", "backing_file"), []byte(filepath.Join(real, "homes", "u1", "home.img")+"\n"), 0o644)
	if err := New("homes").InUse("u1", ""); err == nil {
		t.Fatal("relative root missed the attached image")
	}
}

func TestMain(m *testing.M) {
	loopList = func() ([]byte, error) { return nil, nil } // no loops bound
	os.Exit(m.Run())
}

func withLoops(t *testing.T, j string) {
	old := loopList
	loopList = func() ([]byte, error) { return []byte(j), nil }
	t.Cleanup(func() { loopList = old })
}

func TestDeleteRefusesAttachedByInode(t *testing.T) { // e.g. attached via a bind-mount alias path
	root := t.TempDir()
	s := &Store{root: root}
	img := filepath.Join(root, "u1", "home.img")
	os.MkdirAll(filepath.Dir(img), 0o755)
	os.WriteFile(img, nil, 0o644)
	var st syscall.Stat_t
	syscall.Stat(img, &st)
	withLoops(t, fmt.Sprintf(`{"loopdevices":[{"name":"/dev/loop7","back-maj:min":"%d:%d","back-ino":%d}]}`,
		unix.Major(uint64(st.Dev)), unix.Minor(uint64(st.Dev)), st.Ino))
	if err := s.Delete("u1"); err == nil || !strings.Contains(err.Error(), "/dev/loop7") {
		t.Fatalf("want refusal naming /dev/loop7, got %v", err)
	}
	if _, err := os.Stat(img); err != nil {
		t.Fatal("image removed")
	}
}

func TestDeleteUnidentifiedLoopFailsClosed(t *testing.T) {
	root := t.TempDir()
	s := &Store{root: root}
	os.MkdirAll(filepath.Join(root, "u1"), 0o755)
	withLoops(t, `{"loopdevices":[{"name":"/dev/loop3","back-maj:min":null,"back-ino":null}]}`)
	if err := s.Delete("u1"); err == nil || !strings.Contains(err.Error(), "unreadable") {
		t.Fatalf("want fail-closed, got %v", err)
	}
}

// fakeMkfs puts a mkfs.ext4 running script first in PATH.
func fakeMkfs(t *testing.T, script string) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "mkfs.ext4"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
}

func TestFailedFormatRemovedClearsMarker(t *testing.T) { // e.g. a transient ENOSPC: the retry must work
	root := t.TempDir()
	s := New(root)
	fakeMkfs(t, "exit 1")
	if _, err := s.EnsureDiskFor("u1", "", 1); err == nil {
		t.Fatal("format failure swallowed")
	}
	for _, f := range []string{"home.img", ".home-maint"} {
		if _, err := os.Stat(filepath.Join(root, "u1", f)); !os.IsNotExist(err) {
			t.Fatalf("%s left after a failed, cleaned-up format: %v", f, err)
		}
	}
	fakeMkfs(t, "exit 0")
	if _, err := s.EnsureDiskFor("u1", "", 1); err != nil {
		t.Fatalf("retry refused: %v", err)
	}
}

func TestFailedFormatNotRemovedKeepsMarker(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only dir")
	}
	root := t.TempDir()
	s := New(root)
	dir := filepath.Join(root, "u1")
	fakeMkfs(t, "chmod 0555 "+dir+"; exit 1") // the image can't be removed afterwards
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	if _, err := s.EnsureDiskFor("u1", "", 1); err == nil {
		t.Fatal("format failure swallowed")
	}
	for _, f := range []string{"home.img", ".home-maint"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Fatalf("%s must stay when the new image could not be removed: %v", f, err)
		}
	}
}

func TestFailedOpenNothingCreatedClearsMarker(t *testing.T) { // e.g. ENOSPC on inodes
	root := t.TempDir()
	s := New(root)
	old := openNew
	openNew = func(string, int, os.FileMode) (*os.File, error) { return nil, syscall.ENOSPC }
	if _, err := s.EnsureDiskFor("u1", "", 1); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("want ENOSPC, got %v", err)
	}
	openNew = old
	for _, f := range []string{"home.img", ".home-maint"} {
		if _, err := os.Stat(filepath.Join(root, "u1", f)); !os.IsNotExist(err) {
			t.Fatalf("%s left after a failed open: %v", f, err)
		}
	}
	fakeMkfs(t, "exit 0")
	if _, err := s.EnsureDiskFor("u1", "", 1); err != nil {
		t.Fatalf("retry refused: %v", err)
	}
}

func TestFailedOpenSomethingThereKeepsMarker(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	dir := filepath.Join(root, "u1")
	os.MkdirAll(dir, 0o755)
	old := openNew
	t.Cleanup(func() { openNew = old })
	openNew = func(path string, flags int, mode os.FileMode) (*os.File, error) {
		// Simulate an entry appearing after the check but before exclusive open.
		if err := os.Symlink("nowhere", path); err != nil {
			return nil, err
		}
		return old(path, flags, mode)
	}
	if _, err := s.EnsureDiskFor("u1", "", 1); err == nil {
		t.Fatal("open failure swallowed")
	}
	if _, err := os.Stat(filepath.Join(dir, ".home-maint")); err != nil {
		t.Fatalf("marker must stay when absence is not proven: %v", err)
	}
}

func TestLoopIdentityNumeric(t *testing.T) {
	root := t.TempDir()
	s := &Store{root: root}
	img := filepath.Join(root, "u1", "home.img")
	os.MkdirAll(filepath.Dir(img), 0o755)
	os.WriteFile(img, nil, 0o644)
	var st syscall.Stat_t
	syscall.Stat(img, &st)
	maj, min := unix.Major(uint64(st.Dev)), unix.Minor(uint64(st.Dev))
	for _, mm := range []string{fmt.Sprintf("       %d:%d  ", maj, min), fmt.Sprintf("0%d:00%d", maj, min)} {
		withLoops(t, fmt.Sprintf(`{"loopdevices":[{"name":"/dev/loop7","back-maj:min":%q,"back-ino":%d}]}`, mm, st.Ino))
		if err := s.Delete("u1"); err == nil || !strings.Contains(err.Error(), "/dev/loop7") {
			t.Fatalf("%q: want refusal naming /dev/loop7, got %v", mm, err)
		}
	}
	for _, mm := range []string{"8-1", "8:1:0", ":1", "8:", "x:1", "-8:1", "+8:1", "8:99999999999"} {
		withLoops(t, fmt.Sprintf(`{"loopdevices":[{"name":"/dev/loop3","back-maj:min":%q,"back-ino":1}]}`, mm))
		if err := s.Delete("u1"); err == nil || !strings.Contains(err.Error(), "malformed") {
			t.Fatalf("%q: want fail-closed, got %v", mm, err)
		}
	}
	for _, j := range []string{`{"loopdevices":[{"name":"/dev/loop3","back-maj:min":"8:1","back-ino":"  1 "}]}`,
		`{"loopdevices":[{"name":"/dev/loop3","back-maj:min":"8:1","back-ino":18446744073709551616}]}`,
		`{}`, `null`, `{"loopdevices":null}`, `{"loopdevices":{}}`} {
		withLoops(t, j)
		if err := s.Delete("u1"); err == nil {
			t.Fatalf("%s: want fail-closed", j)
		}
	}
	if _, err := os.Stat(img); err != nil {
		t.Fatal("image removed")
	}
}
