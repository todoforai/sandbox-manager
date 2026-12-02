package userhome

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// CompatLevel is the data generation this release can run on. It must equal the
// repo's COMPAT file, which the host-owned activation gate
// (backend/scripts/host/todoforai-compat-gate, installed at
// /usr/local/sbin/todoforai-compat-gate)
// compares with the floor before any release is activated or started.
const CompatLevel = 1

// ErrCompatFloor: the host floor is missing, unreadable or above this release.
// Absorb then refuses, so no absorbed data exists until the host gate is
// installed and the floor set (fail closed).
var ErrCompatFloor = errors.New("host compatibility floor not set for this release")

// floorFormat is the floor file format the gate accepts (1-6 digits).
var floorFormat = regexp.MustCompile(`^[0-9]{1,6}$`)

// CompatDir holds <service>.min (the floor) and <service>.lock (serializes
// floor changes, activations and absorbs). COMPAT_DIR overrides it in tests.
func CompatDir() string {
	if d := os.Getenv("COMPAT_DIR"); d != "" {
		return d
	}
	return "/etc/todoforai/compat"
}

// WithActivationLock runs fn holding the host activation lock, after checking
// 1 <= floor <= CompatLevel. A deploy, rollback or start holds the same lock,
// so none can interleave with fn. ErrInUse when ctx ends before the lock frees.
func WithActivationLock(ctx context.Context, fn func() error) error {
	dir := CompatDir()
	f, err := os.OpenFile(filepath.Join(dir, "sandbox-manager.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrCompatFloor, err)
	}
	defer f.Close() // also releases the flock
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("compat lock: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: deploy in progress (compat lock held)", ErrInUse)
		case <-time.After(100 * time.Millisecond):
		}
	}
	if err := CheckCompatFloor(); err != nil {
		return err
	}
	return fn()
}

// CheckCompatFloor verifies 1 <= host floor <= CompatLevel without the lock:
// for read-only answers and boots that rely on absorbed data.
func CheckCompatFloor() error {
	raw, err := os.ReadFile(filepath.Join(CompatDir(), "sandbox-manager.min"))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrCompatFloor, err)
	}
	// Same format the gate accepts: 1-6 digits, trailing newlines only, <= 4096 bytes.
	v := strings.TrimRight(string(raw), "\n")
	floor, err := strconv.Atoi(v)
	if err != nil || len(raw) > 4096 || !floorFormat.MatchString(v) || floor < 1 || floor > CompatLevel {
		return fmt.Errorf("%w: floor %q, release %d", ErrCompatFloor, v, CompatLevel)
	}
	return nil
}
