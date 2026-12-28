//go:build linux

/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package smb

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestCloneVolumeProcPreflight(t *testing.T) {
	for _, procKind := range []string{"absent", "non-procfs", "proc-attr", "proc-fdinfo"} {
		for _, sourceKind := range []string{"empty", "directory", "file", "symlink"} {
			for _, existing := range []bool{false, true} {
				destination := "absent"
				if existing {
					destination = "existing"
				}
				t.Run(procKind+"/"+sourceKind+"/"+destination, func(t *testing.T) {
					root := t.TempDir()
					srcMount, dstMount := filepath.Join(root, "source"), filepath.Join(root, "destination")
					src, dst := filepath.Join(srcMount, "volume"), filepath.Join(dstMount, "parent", "volume")
					for _, dir := range []string{src, dstMount} {
						if err := os.MkdirAll(dir, 0755); err != nil {
							t.Fatal(err)
						}
					}
					switch sourceKind {
					case "directory":
						if err := os.Mkdir(filepath.Join(src, "nested"), 0755); err != nil {
							t.Fatal(err)
						}
					case "file":
						cloneTestWrite(t, filepath.Join(src, "data"), "source")
					case "symlink":
						if err := os.Symlink("target", filepath.Join(src, "link")); err != nil {
							t.Fatal(err)
						}
					}
					procPath := filepath.Join(root, "proc")
					switch procKind {
					case "non-procfs":
						if err := os.Mkdir(procPath, 0755); err != nil {
							t.Fatal(err)
						}
					case "proc-attr":
						procPath = "/proc/self/attr"
					case "proc-fdinfo":
						procPath = "/proc/self/fdinfo"
					}
					if strings.HasPrefix(procKind, "proc-") {
						var fs unix.Statfs_t
						if err := unix.Statfs(procPath, &fs); err != nil || fs.Type != unix.PROC_SUPER_MAGIC {
							t.Fatalf("test requires %s on procfs: %v", procPath, err)
						}
					}
					var before unix.Stat_t
					if existing {
						cloneTestWrite(t, filepath.Join(dst, "data"), "existing")
						cloneTestWrite(t, filepath.Join(dst, "unrelated"), "keep")
						if err := os.Chmod(dst, 0711); err != nil {
							t.Fatal(err)
						}
						stamp := time.Unix(1234567890, 0)
						if err := os.Chtimes(dst, stamp, stamp); err != nil {
							t.Fatal(err)
						}
						if err := unix.Stat(dst, &before); err != nil {
							t.Fatal(err)
						}
					}
					err := cloneVolumeFromProc(context.Background(), srcMount, "volume", dstMount, "parent/volume", cloneOptions{mode: 0777, uid: unsetOwner, gid: unsetOwner}, procPath)
					if err == nil || !strings.Contains(err.Error(), "preflight clone procfs") {
						t.Fatalf("expected procfs preflight failure, got %v", err)
					}
					if !existing {
						entries, err := os.ReadDir(dstMount)
						if err != nil || len(entries) != 0 {
							t.Fatalf("preflight created destination entries: %v, %v", entries, err)
						}
						return
					}
					var after unix.Stat_t
					if err := unix.Stat(dst, &after); err != nil {
						t.Fatal(err)
					}
					if before.Dev != after.Dev || before.Ino != after.Ino || before.Mode != after.Mode || before.Uid != after.Uid || before.Gid != after.Gid || before.Atim != after.Atim || before.Mtim != after.Mtim || before.Ctim != after.Ctim {
						t.Fatalf("preflight changed destination metadata: before=%+v after=%+v", before, after)
					}
					cloneTestRead(t, filepath.Join(dst, "data"), "existing")
					cloneTestRead(t, filepath.Join(dst, "unrelated"), "keep")
					entries, err := os.ReadDir(dst)
					if err != nil || len(entries) != 2 {
						t.Fatalf("preflight changed destination entries: %v, %v", entries, err)
					}
				})
			}
		}
	}
}

func TestCloneDirectoryRetainsProcDescriptor(t *testing.T) {
	root := t.TempDir()
	procPath := filepath.Join(root, "proc")
	if err := os.Symlink("/proc/self/fd", procPath); err != nil {
		t.Fatal(err)
	}
	proc, err := openCloneProc(procPath)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(proc)
	// Replacing the configured path cannot affect the already-validated fd,
	// including regular-file reopens in recursive directory copies.
	if err := os.Remove(procPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(procPath, 0755); err != nil {
		t.Fatal(err)
	}
	if invalid, err := openCloneProc(procPath); err == nil {
		unix.Close(invalid)
		t.Fatal("replacement unexpectedly passed procfs validation")
	}
	srcPath, dstPath := filepath.Join(root, "source"), filepath.Join(root, "destination")
	cloneTestWrite(t, filepath.Join(srcPath, "first"), "first")
	cloneTestWrite(t, filepath.Join(srcPath, "nested", "second"), "second")
	cloneTestWrite(t, filepath.Join(srcPath, "nested", "deeper", "third"), "third")
	if err := os.Mkdir(dstPath, 0755); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if err := cloneDirectoryFromProc(context.Background(), src, dst, cloneOptions{uid: unsetOwner, gid: unsetOwner}, proc); err != nil {
		t.Fatal(err)
	}
	cloneTestRead(t, filepath.Join(dstPath, "first"), "first")
	cloneTestRead(t, filepath.Join(dstPath, "nested", "second"), "second")
	cloneTestRead(t, filepath.Join(dstPath, "nested", "deeper", "third"), "third")
}
