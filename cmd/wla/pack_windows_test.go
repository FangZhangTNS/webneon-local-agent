package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestRestrictedPackWindowsShortPaths(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "long workspace name")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, len(root)+1)
	n, err := windows.GetShortPathName(p, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) >= len(buf) {
		t.Fatalf("GetShortPathName: length=%d err=%v", n, err)
	}
	short := windows.UTF16ToString(buf[:n])
	if strings.EqualFold(filepath.Base(root), filepath.Base(short)) {
		t.Skip("volume has no 8.3 aliases")
	}
	long, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	runFixtureFile(t, root, "input.txt", "approved")
	runFixtureFile(t, root, ".env", "protected")
	runFixtureFile(t, parent, "outside.txt", "outside")
	want, err := buildContextPack(long, []string{"input.txt"}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{short, long} {
		for _, spec := range []string{"*.txt", filepath.Join(short, "input.txt"), filepath.Join(long, "input.txt")} {
			got, err := buildContextPack(base, []string{spec}, true)
			if err != nil || !bytes.Equal(got.data, want.data) || len(got.paths) != 1 || got.paths[0] != want.paths[0] {
				t.Fatalf("base=%q spec=%q paths=%v err=%v", base, spec, got.paths, err)
			}
		}
		for _, spec := range []string{"../outside.txt", filepath.Join(short, ".env")} {
			if _, err := buildContextPack(base, []string{spec}, true); err == nil || !strings.Contains(err.Error(), "PATH_OUTSIDE_ROOT") {
				t.Fatalf("expected rejection of %q, got %v", spec, err)
			}
		}
	}
}
