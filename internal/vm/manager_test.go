package vm

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestMachineResourcesForSize(t *testing.T) {
	cases := map[string]machineResources{
		"small":   {memoryMiB: 256, vCPUs: 1},
		"medium":  {memoryMiB: 512, vCPUs: 1},
		"large":   {memoryMiB: 1024, vCPUs: 2},
		"xlarge":  {memoryMiB: 2048, vCPUs: 4},
		"":        {memoryMiB: 512, vCPUs: 1},
		"unknown": {memoryMiB: 512, vCPUs: 1},
	}
	for size, want := range cases {
		if got := machineResourcesForSize(size); got != want {
			t.Errorf("machineResourcesForSize(%q) = %+v, want %+v", size, got, want)
		}
	}
}

func TestMachineResourceAnnotations(t *testing.T) {
	got := machineResourceAnnotations("large", Resources{})
	want := map[string]string{
		kataDefaultVCPUsAnnotation:    "2",
		kataDefaultMaxVCPUsAnnotation: "2",
		kataDefaultMemoryAnnotation:   "1024",
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("annotation %q = %q, want %q", key, got[key], value)
		}
	}
}

func TestResourceOverrides(t *testing.T) {
	r := Resources{MemoryMiB: 64 * 1024, VCPUs: 1, DiskMiB: 100 * 1024}.Clamp()
	if r != (Resources{MemoryMiB: MaxMemoryMiB, VCPUs: 1, DiskMiB: MaxDiskMiB}) {
		t.Fatalf("Clamp = %+v", r)
	}
	// Overrides only raise: vCPUs 1 < large's 2 keeps 2.
	if got := machineResourcesFor("large", r); got != (machineResources{memoryMiB: MaxMemoryMiB, vCPUs: 2}) {
		t.Fatalf("machineResourcesFor = %+v", got)
	}
}

// A hung Kata shim is found by name + `-id <sandbox>` and killed; the shim of
// another sandbox is left alone.
func TestKillShimKillsOnlyThatSandbox(t *testing.T) {
	// A script's comm is its file name, so this stands in for the real shim.
	shim := filepath.Join(t.TempDir(), "containerd-shim-kata-v2")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\nread x\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := func(id string) chan error {
		cmd := exec.Command(shim, "-namespace", "sandbox", "-id", id)
		stdin, err := cmd.StdinPipe() // held open: the script blocks in read
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		t.Cleanup(func() { stdin.Close(); cmd.Process.Kill() })
		// exec() of the script sets comm; wait for it.
		for i := 0; ; i++ {
			if c, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid), "comm")); string(c) == "containerd-shim\n" {
				break
			}
			if i > 200 {
				t.Fatal("stand-in shim never started")
			}
			time.Sleep(10 * time.Millisecond)
		}
		return done
	}
	target, other := start("test-hung-shim-1"), start("test-hung-shim-10")

	killShim("test-hung-shim-1")

	select {
	case <-target:
	case <-time.After(5 * time.Second):
		t.Fatal("hung shim survived killShim")
	}
	select {
	case err := <-other:
		t.Fatalf("another sandbox's shim was killed: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
}
