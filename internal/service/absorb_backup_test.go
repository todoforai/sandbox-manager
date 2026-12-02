package service

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/todoforai/sandbox-manager/internal/store"
	"github.com/todoforai/sandbox-manager/internal/userhome"
	"github.com/todoforai/sandbox-manager/internal/vm"
)

func TestAbsorbContendsWithBackupHomesOnBothSlots(t *testing.T) {
	for _, tool := range []string{"bash", "flock"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(err)
		}
	}
	backup, err := os.ReadFile("../../scripts/backup-homes.sh")
	if err != nil {
		t.Fatal(err)
	}
	// Use the real backup per-image function without running the host-global
	// backup, freezes or restic. Pause its loop probe after it took the flock.
	_, body, ok := strings.Cut(string(backup), "\nslot_same()")
	body, _, end := strings.Cut(body, "\nlist=$(images)")
	if !ok || !end {
		t.Fatal("backup slot function not found")
	}
	for _, slot := range []string{"u", "u/orgs/o"} {
		t.Run(slot, func(t *testing.T) {
			s, mgr, root := absorbService(t)
			runningSandbox(t, s, "p", "")
			mgr.live = vm.LiveYes
			priv, team := filepath.Join(root, "u/home.img"), filepath.Join(root, "u/orgs/o/home.img")
			backupCtx, stopBackup := context.WithTimeout(context.Background(), 10*time.Second)
			defer stopBackup()
			cmd := exec.CommandContext(backupCtx, "bash", "-c", "slot_same()"+body+`
exec 3>&1
attached() { echo locked >&3; read -r _; return 1; }
reject() { :; }
img=$1/home.img
one 8<"$1"
`, "backup-homes", filepath.Join(root, slot))
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { in.Close(); stopBackup(); _ = cmd.Wait() }()
			if line, err := bufio.NewReader(out).ReadString('\n'); line != "locked\n" || err != nil {
				t.Fatalf("backup never acquired the slot: %q, %v", line, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
			defer cancel()
			admin := store.Identity{Role: "admin"}
			if _, err := s.AbsorbPrivate(ctx, admin, "u", "o"); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "lock absorb slots") {
				t.Fatalf("absorb with backup holding %s: %v", slot, err)
			}
			for path, want := range map[string]string{priv: "personal", team: "team"} {
				if b, err := os.ReadFile(path); string(b) != want || err != nil {
					t.Fatalf("image changed: %q, %v", b, err)
				}
			}
			if len(mgr.deleted) != 0 {
				t.Fatalf("absorb stopped a VM during backup: %v", mgr.deleted)
			}
			if _, err := os.Stat(filepath.Join(root, "u/absorbed-into")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("absorb wrote a fence during backup: %v", err)
			}
			_, _ = in.Write([]byte("release\n"))
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			if res, err := s.AbsorbPrivate(backupCtx, admin, "u", "o"); err != nil || res.Outcome != userhome.Moved {
				t.Fatalf("retry after backup: %+v, %v", res, err)
			}
		})
	}
}

func TestAbsorbRefusesInterruptedMaintenanceOnEitherSlot(t *testing.T) {
	for _, slot := range []string{"u", "u/orgs/o"} {
		t.Run(slot, func(t *testing.T) {
			s, mgr, root := absorbService(t)
			runningSandbox(t, s, "p", "")
			mgr.live = vm.LiveYes
			if err := os.WriteFile(filepath.Join(root, slot, ".home-maint"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := s.AbsorbPrivate(context.Background(), store.Identity{Role: "admin"}, "u", "o")
			if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), ".home-maint") || len(mgr.deleted) != 0 {
				t.Fatalf("interrupted maintenance: err=%v stopped=%v", err, mgr.deleted)
			}
		})
	}
}

func TestAbsorbCompletesAfterClientCancelsDuringTeardown(t *testing.T) {
	s, mgr, root := absorbService(t)
	runningSandbox(t, s, "private", "")
	runningSandbox(t, s, "team", "o")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.deleteFn = func() error { cancel(); return nil }
	res, err := s.AbsorbPrivate(ctx, store.Identity{Role: "admin"}, "u", "o")
	if ctx.Err() != context.Canceled || err != nil || res.Outcome != userhome.Moved || len(mgr.deleted) != 2 {
		t.Fatalf("cancel=%v, outcome=%+v, stopped=%v, err=%v", ctx.Err(), res, mgr.deleted, err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "u/orgs/o/home.img")); err != nil || string(b) != "personal" {
		t.Fatalf("team image=%q, err=%v", b, err)
	}
}
