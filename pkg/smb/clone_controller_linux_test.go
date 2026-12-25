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
	"testing"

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
