package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/todoforai/sandbox-manager/internal/store"
	"github.com/todoforai/sandbox-manager/internal/userhome"
	"github.com/todoforai/sandbox-manager/internal/vm"
)

func unmoved(t *testing.T, root string) {
	t.Helper()
	for p, want := range map[string]string{"u/home.img": "personal", "u/orgs/o/home.img": "team"} {
		if b, _ := os.ReadFile(filepath.Join(root, p)); string(b) != want {
			t.Fatalf("%s = %q", p, b)
		}
	}
}

func TestAbsorbSyncsGuestBeforeKill(t *testing.T) {
	s, mgr, _ := absorbService(t)
	runningSandbox(t, s, "team", "o")
	mgr.live = vm.LiveYes
	var execsAtDelete int
	mgr.deleteFn = func() error { execsAtDelete = len(mgr.execs); mgr.live = vm.LiveNo; return nil }
	if res, err := s.AbsorbPrivate(context.Background(), store.Identity{Role: "admin"}, "u", "o"); err != nil || !res.Moved {
		t.Fatalf("%+v %v", res, err)
	}
	if execsAtDelete != 1 || !strings.Contains(strings.Join(mgr.execs[0], " "), "sync -f /root") {
		t.Fatalf("sync before kill: %d %q", execsAtDelete, mgr.execs)
	}
}

func TestAbsorbRefusesWhenFlushUnconfirmed(t *testing.T) {
	for name, set := range map[string]func(*recoveryVM){
		"sync fails":       func(m *recoveryVM) { m.live, m.execCode = vm.LiveYes, 1 },
		"liveness unknown": func(m *recoveryVM) { m.live = vm.LiveUnknown },
	} {
		t.Run(name, func(t *testing.T) {
			s, mgr, root := absorbService(t)
			runningSandbox(t, s, "team", "o")
			set(mgr)
			if _, err := s.AbsorbPrivate(context.Background(), store.Identity{Role: "admin"}, "u", "o"); !errors.Is(err, ErrConflict) {
				t.Fatalf("want ErrConflict, got %v", err)
			}
			if len(mgr.deleted) != 0 {
				t.Fatalf("killed unflushed VM: %v", mgr.deleted)
			}
			unmoved(t, root)
		})
	}
}

func TestPreviouslyMovedNeedsCompatFloor(t *testing.T) {
	s, _, _ := absorbService(t)
	admin := store.Identity{Role: "admin"}
	if _, err := s.AbsorbPrivate(context.Background(), admin, "u", "o"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COMPAT_DIR", t.TempDir())
	if _, err := s.AbsorbPrivate(context.Background(), admin, "u", "o"); !errors.Is(err, userhome.ErrCompatFloor) {
		t.Fatalf("previously_moved without floor: %v", err)
	}
}

func TestAbsorbFlushesErrorStateSlotHolder(t *testing.T) {
	s, mgr, _ := absorbService(t)
	runningSandbox(t, s, "team", "o")
	sb, err := s.store.Get(context.Background(), "team")
	if err != nil {
		t.Fatal(err)
	}
	sb.State = store.StateError
	if err := s.store.Put(context.Background(), sb); err != nil {
		t.Fatal(err)
	}
	mgr.live = vm.LiveYes
	mgr.deleteFn = func() error { mgr.live = vm.LiveNo; return nil }
	if res, err := s.AbsorbPrivate(context.Background(), store.Identity{Role: "admin"}, "u", "o"); err != nil || !res.Moved {
		t.Fatalf("%+v %v", res, err)
	}
	if len(mgr.execs) != 1 || !strings.Contains(strings.Join(mgr.execs[0], " "), "sync -f /root") {
		t.Fatalf("error holder killed unflushed: %q", mgr.execs)
	}
}
