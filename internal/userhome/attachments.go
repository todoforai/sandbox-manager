package userhome

import (
	"context"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Kata home drives and host ext4 image mounts use loop devices. Check the
// kernel rather than Redis: a running VM can outlive its inventory record.
var attachedLoops = func(path string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "losetup", "--list", "--noheadings", "--output", "NAME", "--associated", path).Output()
	return strings.Fields(string(out)), err
}

func checkLoopAttachments(path string) error {
	loops, err := attachedLoops(path)
	if err != nil {
		return fmt.Errorf("%w: losetup probe for %s: %v", ErrInUse, path, err)
	}
	if len(loops) != 0 {
		err := fmt.Errorf("%w: %s still attached to %s", ErrInUse, path, strings.Join(loops, ", "))
		log.Printf("WARNING: refusing home disk operation: %v", err)
		return err
	}
	return nil
}

func checkDetached(path string) error {
	if err := checkLoopAttachments(path); err != nil {
		return err
	}
	// Match file identity as well as pathname, including bind aliases.
	loop, err := attachedByInode(path)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInUse, err)
	}
	if loop != "" {
		return fmt.Errorf("%w: %s still attached to %s", ErrInUse, path, loop)
	}
	return checkMountpoints(path)
}

var readMountInfo = func() ([]byte, error) { return os.ReadFile("/proc/self/mountinfo") }

// Reject bind mounts at or below path as well. In particular RemoveAll must
// never cross into a mounted tree, even one that isn't loop-backed.
func checkMountpoints(path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("%w: resolve mount path: %v", ErrInUse, err)
	}
	data, err := readMountInfo()
	if err != nil {
		return fmt.Errorf("%w: read mountinfo: %v", ErrInUse, err)
	}
	return mountpointsUnder(path, string(data))
}

func mountpointsUnder(path, info string) error {
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for _, line := range strings.Split(strings.TrimSpace(info), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 10 {
			return fmt.Errorf("%w: invalid mountinfo", ErrInUse)
		}
		mount := unescape.Replace(fields[4])
		if mount == path || strings.HasPrefix(mount, path+"/") {
			return fmt.Errorf("%w: mounted at %s", ErrInUse, mount)
		}
	}
	return nil
}

func checkTreeDetached(dir string) error {
	if err := checkMountpoints(dir); err != nil {
		return err
	}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if name == "home.img" || strings.HasPrefix(name, "home.img.archived-") {
			if _, err := imageInfo(path); err != nil {
				return err
			}
			return checkLoopAttachments(path)
		}
		return nil
	})
	if err != nil {
		// Missing root is fine, but an error during a traversal is not.
		if pe, ok := err.(*os.PathError); ok && pe.Path == dir && os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("%w: %w", ErrInUse, err)
	}
	return nil
}
