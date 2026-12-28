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
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mount "k8s.io/mount-utils"
)

// Populate the fake mounted trees at mount time, so tests exercise the actual
// controller's isolated staging and ordering without requiring a CIFS server.
type cloneControllerMounter struct {
	*mount.FakeMounter
	populate func(string) error
	targets  []string
}

func (m *cloneControllerMounter) MountSensitive(source, target, fstype string, options, secrets []string) error {
	m.targets = append(m.targets, target)
	if err := m.populate(target); err != nil {
		return err
	}
	return m.FakeMounter.MountSensitive(source, target, fstype, options, secrets)
}

func TestCreateCloneConfinedController(t *testing.T) {
	for _, scenario := range []string{"normal", "destination-root-link", "destination-parent-link", "source-root-link", "source-parent-link", "empty-source-subdir"} {
		t.Run(scenario, func(t *testing.T) {
			d := NewFakeDriver()
			d.workingMountDir = t.TempDir()
			outside := t.TempDir()
			cloneTestWrite(t, filepath.Join(outside, "sentinel"), "outside")
			sourceSubdir, destinationSubdir := "src", "dst"
			switch scenario {
			case "source-parent-link":
				sourceSubdir = "src/child"
			case "destination-parent-link":
				destinationSubdir = "dst/child"
			case "empty-source-subdir":
				sourceSubdir = ""
			}
			m := &cloneControllerMounter{FakeMounter: mount.NewFakeMounter(nil)}
			m.populate = func(target string) error {
				if filepath.Base(target) == "source" {
					if scenario == "source-root-link" || scenario == "source-parent-link" {
						return os.Symlink(outside, filepath.Join(target, "src"))
					}
					cloneTestWrite(t, filepath.Join(target, sourceSubdir, "file"), "payload")
				} else if scenario == "destination-root-link" || scenario == "destination-parent-link" {
					return os.Symlink(outside, filepath.Join(target, "dst"))
				} else {
					cloneTestWrite(t, filepath.Join(target, destinationSubdir, "retained"), "keep")
				}
				return nil
			}
			d.mounter = &mount.SafeFormatAndMount{Interface: m}
			// A different share permits cloning the source share root.
			req := cloneRequest("//server/destination", destinationSubdir)
			req.VolumeContentSource.GetVolume().VolumeId = "server/source#" + sourceSubdir + "#same-id"
			response, err := d.CreateVolume(context.Background(), req)
			success := scenario == "normal" || scenario == "empty-source-subdir"
			if success {
				if err != nil {
					t.Fatal(err)
				}
				if response.Volume.VolumeContext[subDirField] != destinationSubdir {
					t.Fatal("missing cloned subdir")
				}
				cloneTestRead(t, filepath.Join(m.targets[1], destinationSubdir, "file"), "payload")
				cloneTestRead(t, filepath.Join(m.targets[1], destinationSubdir, "retained"), "keep")
			} else if err == nil {
				t.Fatal("accepted symlink component")
			}
			if len(m.targets) != 2 || m.targets[0] == m.targets[1] {
				t.Fatalf("mounts: %v", m.targets)
			}
			cloneTestRead(t, filepath.Join(outside, "sentinel"), "outside")
			entries, err := os.ReadDir(outside)
			if err != nil || len(entries) != 1 {
				t.Fatalf("outside changed: %v %v", entries, err)
			}
			// Fake unmount cannot remove nonempty simulated mounts; TempDir owns them.
		})
	}
}

// The channel gates keep both a mount and its late cleanup in flight. synctest
// provides a virtual timeout and a deterministic join of the cleanup goroutine;
// no sleeps, lock polling, or real mount timeout are needed.
type cloneLifecycleMounter struct {
	*mount.FakeMounter
	role           string
	mountStarted   chan struct{}
	mountRelease   chan struct{}
	unmountStarted chan struct{}
	unmountRelease chan struct{}
	mountBlocked   bool
	unmountBlocked bool
	failUnmount    bool
	mountError     error
	targets        []string
}

func (m *cloneLifecycleMounter) MountSensitive(source, target, fstype string, options, secrets []string) error {
	m.targets = append(m.targets, target)
	if filepath.Base(target) == m.role && !m.mountBlocked {
		m.mountBlocked = true
		close(m.mountStarted)
		<-m.mountRelease
		if m.mountError != nil {
			return m.mountError
		}
	}
	return m.FakeMounter.MountSensitive(source, target, fstype, options, secrets)
}

func (m *cloneLifecycleMounter) Unmount(target string) error {
	if filepath.Base(target) == m.role && !m.unmountBlocked {
		m.unmountBlocked = true
		close(m.unmountStarted)
		<-m.unmountRelease
	}
	if m.failUnmount && filepath.Base(target) == m.role {
		return fmt.Errorf("injected unmount failure")
	}
	// Simulate the empty remote destination disappearing when unmounted.
	if err := os.Remove(filepath.Join(target, "dst")); err != nil && !os.IsNotExist(err) {
		return err
	}
	return m.FakeMounter.Unmount(target)
}

func TestCloneMountLifecycle(t *testing.T) {
	for _, role := range []string{"source", "destination"} {
		for _, termination := range []string{"cancel", "timeout"} {
			for _, failCleanup := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/cleanup-fails-%t", role, termination, failCleanup), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						d := NewFakeDriver()
						d.workingMountDir = t.TempDir()
						m := &cloneLifecycleMounter{
							FakeMounter: mount.NewFakeMounter(nil), role: role,
							mountStarted: make(chan struct{}), mountRelease: make(chan struct{}),
							unmountStarted: make(chan struct{}), unmountRelease: make(chan struct{}),
							failUnmount: failCleanup,
						}
						d.mounter = &mount.SafeFormatAndMount{Interface: m}
						req := cloneRequest("//server/destination", "dst")
						req.VolumeContentSource.GetVolume().VolumeId = "server/source##original"
						ctx, cancel := context.WithCancel(context.Background())
						defer cancel()
						result := make(chan error, 1)
						go func() {
							_, err := d.CreateVolume(ctx, req)
							result <- err
						}()
						<-m.mountStarted
						if termination == "cancel" {
							cancel()
						}
						if err := <-result; err == nil {
							t.Fatal("expected interrupted mount")
						}
						synctest.Wait()
						mountCount := len(m.targets)
						target := m.targets[mountCount-1]
						work := filepath.Dir(target)
						// Changing the source must not bypass the retained operation lock.
						req.VolumeContentSource.GetVolume().VolumeId = "server/changed##different-id"
						assertBlocked := func() {
							t.Helper()
							if _, err := d.CreateVolume(context.Background(), req); status.Code(err) != codes.Aborted {
								t.Fatalf("retry was not blocked: %v", err)
							}
							if len(m.targets) != mountCount {
								t.Fatal("retry started another mount")
							}
						}
						assertBlocked()
						close(m.mountRelease)
						<-m.unmountStarted
						assertBlocked()
						// Both the operation and node mount locks cover late cleanup.
						key := filepath.Base(work) + "-" + role + "-" + target
						if d.volumeLocks.TryAcquire(key) {
							t.Fatal("node lock released before late unmount")
						}
						close(m.unmountRelease)
						synctest.Wait()
						if failCleanup {
							if _, err := os.Stat(target); err != nil {
								t.Fatalf("failed cleanup removed staging path: %v", err)
							}
							if _, err := d.CreateVolume(context.Background(), req); err == nil {
								t.Fatal("retry reused mount despite failed cleanup")
							}
							if len(m.targets) != mountCount {
								t.Fatal("retry mounted over failed cleanup")
							}
							m.failUnmount = false
						} else if _, err := os.Stat(work); !os.IsNotExist(err) {
							t.Fatalf("late cleanup left staging directory: %v", err)
						}
						response, err := d.CreateVolume(context.Background(), req)
						if err != nil {
							t.Fatalf("retry after cleanup: %v", err)
						}
						expected, err := newSMBVolume(req.Name, 0, req.Parameters, d.defaultOnDeletePolicy)
						if err != nil || response.Volume.VolumeId != expected.id {
							t.Fatalf("changed public volume identity: %v, %v", response.Volume, err)
						}
						if response.Volume.ContentSource.GetVolume().VolumeId != "server/changed##different-id" {
							t.Fatal("changed public content source identity")
						}
						if m.targets[len(m.targets)-2] != filepath.Join(work, "source") || m.targets[len(m.targets)-1] != filepath.Join(work, "destination") {
							t.Fatal("retry changed staging paths")
						}
						if _, err := os.Stat(work); !os.IsNotExist(err) {
							t.Fatalf("successful clone left staging directory: %v", err)
						}
					})
				})
			}
		}
	}
}

func TestCloneMountFailureCleanup(t *testing.T) {
	for _, role := range []string{"source", "destination"} {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/late-%t", role, late), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					d := NewFakeDriver()
					d.workingMountDir = t.TempDir()
					m := &cloneLifecycleMounter{
						FakeMounter: mount.NewFakeMounter(nil), role: role,
						mountStarted: make(chan struct{}), mountRelease: make(chan struct{}),
						unmountStarted: make(chan struct{}), unmountRelease: make(chan struct{}),
						mountError: fmt.Errorf("injected mount failure"),
					}
					close(m.unmountRelease)
					d.mounter = &mount.SafeFormatAndMount{Interface: m}
					req := cloneRequest("//server/destination", "dst")
					req.VolumeContentSource.GetVolume().VolumeId = "server/source##original"
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					result := make(chan error, 1)
					go func() {
						_, err := d.CreateVolume(ctx, req)
						result <- err
					}()
					<-m.mountStarted
					if late {
						cancel()
						if err := <-result; err == nil {
							t.Fatal("expected canceled mount")
						}
					}
					close(m.mountRelease)
					if !late {
						if err := <-result; err == nil {
							t.Fatal("expected failed mount")
						}
					}
					synctest.Wait()
					entries, err := os.ReadDir(d.workingMountDir)
					if err != nil || len(entries) != 0 {
						t.Fatalf("failed mount left staging directories: %v, %v", entries, err)
					}
					if _, err := d.CreateVolume(context.Background(), req); err != nil {
						t.Fatalf("retry after failed mount: %v", err)
					}
				})
			})
		}
	}
}

func TestCreateCloneSupportedCredentials(t *testing.T) {
	for _, tt := range cloneCredentialCases() {
		if !tt.valid {
			continue
		}
		t.Run(tt.name, func(t *testing.T) {
			d := NewFakeDriver()
			d.workingMountDir = t.TempDir()
			m := &cloneControllerMounter{FakeMounter: mount.NewFakeMounter(nil)}
			m.populate = func(target string) error {
				if filepath.Base(target) == "source" {
					cloneTestWrite(t, filepath.Join(target, "src", "file"), "payload")
				}
				return nil
			}
			d.mounter = &mount.SafeFormatAndMount{Interface: m}
			req := cloneRequest("//server/share", "dst", "vers=3.0", "serverino")
			req.Secrets[tt.field] = tt.value
			_, err := d.CreateVolume(context.Background(), req)
			if err != nil {
				t.Fatalf("supported credentials failed with code %s", status.Code(err))
			}
			if len(m.targets) != 2 {
				t.Fatal("expected both source and destination mounts")
			}
			cloneTestRead(t, filepath.Join(m.targets[1], "dst", "file"), "payload")
		})
	}
}

// The session must not mutate public volume identities, and both stale endpoints
// must be removed before mounting either new share. Successful mounts unwind in
// reverse order, even when the destination's public UUID matches the source's.
func TestCloneMountSession(t *testing.T) {
	for _, failStaleDestination := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale-destination-fails-%t", failStaleDestination), func(t *testing.T) {
			d := NewFakeDriver()
			d.workingMountDir = t.TempDir()
			ctx := context.Background()
			source := smbVolume{id: "source-id", source: "//server/source", uuid: "same-id"}
			destination := smbVolume{id: "destination-id", source: "//server/destination", subDir: "dst", uuid: "same-id"}
			originalSource, originalDestination := source, destination
			session, err := newCloneMountSession(d, "../request-name", &source, &destination)
			if err != nil {
				t.Fatal(err)
			}
			closed := false
			defer func() {
				if !closed {
					session.close(ctx)
				}
			}()
			if source != originalSource || destination != originalDestination {
				t.Fatal("session mutated caller-owned volumes")
			}
			if filepath.Dir(session.work) != d.workingMountDir || session.source.id == source.id || session.destination.id == destination.id {
				t.Fatal("session did not isolate untrusted staging identities")
			}
			sourcePath := getInternalMountPath(d.workingMountDir, &session.source)
			destinationPath := getInternalMountPath(d.workingMountDir, &session.destination)
			for _, path := range []string{sourcePath, destinationPath} {
				if err := os.MkdirAll(path, 0750); err != nil {
					t.Fatal(err)
				}
			}
			m := mount.NewFakeMounter([]mount.MountPoint{
				{Device: "//old/source", Path: sourcePath, Type: "cifs"},
				{Device: "//old/destination", Path: destinationPath, Type: "cifs"},
			})
			if failStaleDestination {
				m.UnmountFunc = func(path string) error {
					if path == destinationPath {
						return fmt.Errorf("injected stale destination cleanup failure")
					}
					return nil
				}
			}
			d.mounter = &mount.SafeFormatAndMount{Interface: m}
			req := cloneRequest(destination.source, destination.subDir)
			err = session.mount(ctx, req.VolumeCapabilities[0], req.Secrets)
			if failStaleDestination {
				if status.Code(err) != codes.Internal {
					t.Fatalf("expected stale cleanup failure, got %v", err)
				}
				for _, action := range m.GetLog() {
					if action.Action == mount.FakeActionMount {
						t.Fatal("mounted before both stale endpoints were cleaned")
					}
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if d.volumeLocks.TryAcquire(session.operationKey) {
					t.Fatal("session released operation lock before close")
				}
			}
			session.close(ctx)
			closed = true
			if !d.volumeLocks.TryAcquire(session.operationKey) {
				t.Fatal("session retained operation lock after close")
			}
			d.volumeLocks.Release(session.operationKey)
			if failStaleDestination {
				if _, err := os.Stat(destinationPath); err != nil {
					t.Fatalf("close removed failed stale mount: %v", err)
				}
				return
			}
			want := []mount.FakeAction{
				{Action: mount.FakeActionUnmount, Target: sourcePath},
				{Action: mount.FakeActionUnmount, Target: destinationPath},
				{Action: mount.FakeActionMount, Target: sourcePath},
				{Action: mount.FakeActionMount, Target: destinationPath},
				{Action: mount.FakeActionUnmount, Target: destinationPath},
				{Action: mount.FakeActionUnmount, Target: sourcePath},
			}
			got := m.GetLog()
			if len(got) != len(want) {
				t.Fatalf("unexpected mount actions: %+v", got)
			}
			for i := range want {
				if got[i].Action != want[i].Action || got[i].Target != want[i].Target {
					t.Fatalf("action %d: got %+v, want %+v", i, got[i], want[i])
				}
			}
			if _, err := os.Stat(session.work); !os.IsNotExist(err) {
				t.Fatalf("close left staging directory: %v", err)
			}
		})
	}
}

// While a clone mount is in flight, ordinary creates/deletes must not reach its
// private staging targets (or their ancestors), even with different lock keys.
func TestCloneMountNamespaceConcurrent(t *testing.T) {
	for _, role := range []string{"source", "destination"} {
		t.Run(role, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := NewFakeDriver()
				d.workingMountDir = t.TempDir()
				m := &cloneLifecycleMounter{
					FakeMounter: mount.NewFakeMounter(nil), role: role,
					mountStarted: make(chan struct{}), mountRelease: make(chan struct{}),
					unmountStarted: make(chan struct{}), unmountRelease: make(chan struct{}),
				}
				close(m.unmountRelease)
				d.mounter = &mount.SafeFormatAndMount{Interface: m}
				req := cloneRequest("//server/destination", "dst")
				req.VolumeContentSource.GetVolume().VolumeId = "server/source##original"
				result := make(chan error, 1)
				go func() {
					_, err := d.CreateVolume(context.Background(), req)
					result <- err
				}()
				<-m.mountStarted
				identity := fmt.Sprintf(".csi-clone-mount-%x", sha256.Sum256([]byte(req.Name)))
				target := filepath.Join(d.workingMountDir, identity, role)
				mountCount, actionCount := len(m.targets), len(m.GetLog())
				for _, name := range []string{identity, identity + "/" + role, "./" + identity + "/" + role, "other/../" + identity + "/" + role, "."} {
					for _, subdir := range []string{"ordinary", ""} {
						ordinary := cloneRequest("//server/ordinary", subdir)
						ordinary.VolumeContentSource = nil
						ordinary.Name = name
						if _, err := d.CreateVolume(context.Background(), ordinary); status.Code(err) != codes.InvalidArgument {
							t.Errorf("create name=%q subdir=%q: want InvalidArgument, got %v", name, subdir, err)
						}
					}
					for _, id := range []string{"server/ordinary#data#" + name, "server/ordinary#" + name} {
						if _, err := d.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: id, Secrets: req.Secrets}); err != nil {
							t.Errorf("delete invalid ID %q should be idempotent: %v", id, err)
						}
					}
				}
				if len(m.targets) != mountCount || len(m.GetLog()) != actionCount {
					t.Errorf("ordinary operations reached clone staging: mounts=%v actions=%v", m.targets, m.GetLog())
				}
				if _, err := os.Stat(target); err != nil {
					t.Errorf("ordinary operation removed active clone target: %v", err)
				}
				close(m.mountRelease)
				if err := <-result; err != nil {
					t.Errorf("clone after rejected ordinary operations: %v", err)
				}
				synctest.Wait()
				if entries, err := os.ReadDir(d.workingMountDir); err != nil || len(entries) != 0 {
					t.Errorf("clone cleanup: entries=%v err=%v", entries, err)
				}
			})
		})
	}
}
