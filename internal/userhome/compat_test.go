package userhome

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCompatLevelMatchesRepoFile(t *testing.T) {
	raw, err := os.ReadFile("../../COMPAT")
	if err != nil || strings.TrimSpace(string(raw)) != strconv.Itoa(CompatLevel) {
		t.Fatalf("COMPAT=%q err=%v, CompatLevel=%d", raw, err, CompatLevel)
	}
}

func TestWithActivationLock(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("COMPAT_DIR", dir)
	ran := false
	run := func() error { ran = true; return nil }
	floor := filepath.Join(dir, "sandbox-manager.min")

	for _, v := range []string{"", "0", "x", "+1", " 1", "1 ", "1\x00", "1" + strings.Repeat("\n", 4096), strconv.Itoa(CompatLevel + 1)} {
		if v != "" {
			os.WriteFile(floor, []byte(v+"\n"), 0o644)
		}
		if err := WithActivationLock(context.Background(), run); !errors.Is(err, ErrCompatFloor) || ran {
			t.Fatalf("floor %q: err=%v ran=%v", v, err, ran)
		}
	}
	os.WriteFile(floor, []byte("1\n"), 0o644)
	if err := WithActivationLock(context.Background(), run); err != nil || !ran {
		t.Fatalf("err=%v ran=%v", err, ran)
	}

	// A held lock (the deploy gate) blocks until ctx ends.
	f, _ := os.Open(filepath.Join(dir, "sandbox-manager.lock"))
	defer f.Close()
	syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	ran = false
	if err := WithActivationLock(ctx, run); !errors.Is(err, ErrInUse) || ran {
		t.Fatalf("held lock: err=%v ran=%v", err, ran)
	}
}
