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
	"runtime"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func cloneRequest(source, subdir string, flags ...string) *csi.CreateVolumeRequest {
	return &csi.CreateVolumeRequest{
		Name:                "clone-name",
		Parameters:          map[string]string{sourceField: source, subDirField: subdir},
		Secrets:             map[string]string{usernameField: "test", passwordField: "test"},
		VolumeCapabilities:  []*csi.VolumeCapability{{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{MountFlags: flags}}, AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}}},
		VolumeContentSource: &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Volume{Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: "server/share#src#source-id"}}},
	}
}

func TestValidateCloneMounts(t *testing.T) {
	for _, tt := range []struct {
		name, source, srcdir, destination, dstdir, flags string
		valid                                            bool
	}{
		{"siblings", "//server/share", "src", "//server/share", "dst", "", true},
		{"same", "//server/share", "src", "//server/share", "src", "", false},
		{"child", "//server/share", "src", "//server/share", "src/child", "", false},
		{"parent", "//server/share", "src/child", "//server/share", "src", "", false},
		{"case", "//SERVER./SHARE", "SRC", "//server/share", "src/Child", "", false},
		{"nested UNC", "//server/share/base", "src", "//server/share", "base/src/child", "", false},
		{"root", "//server/share", "", "//server/share", "dst", "", false},
		{"other share root", "//server/share", "", "//server/other", "dst", "", true},
		{"boundary", "//server/share", "src", "//server/share", "src-other", "", true},
		{"share boundary", "//server/share", "src", "//server/share-other", "src", "", true},
		{"dotdot", "//server/share", "src/../other", "//server/share", "dst", "", false},
		{"UNC dotdot", "//server/share/../other", "src", "//server/share", "dst", "", false},
		{"absolute", "//server/share", "src", "//server/share", "/dst", "", false},
		{"backslash", "//server/share", "src", "//server/share", "dst\\child", "", false},
		{"empty destination", "//server/share", "src", "//server/share", "", "", false},
		{"dot destination", "//server/share", "src", "//server/other", ".", "", false},
		{"server missing share", "//server", "src", "//server/share", "dst", "", false},
		{"noserverino", "//alias/share", "src", "//server/other", "dst", "vers=3.0, NoServerIno", false},
		{"prefixpath", "//server/share", "src", "//server/share", "dst", "prefixpath=src", false},
		{"UNC override", "//server/share", "src", "//server/share", "dst", "unc=//other/share", false},
		{"normal CIFS flags", "//server/share", "src", "//server/share", "dst", "vers=3.0,serverino,nounix,file_mode=0777,dir_mode=0777", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := cloneRequest(tt.destination, tt.dstdir, tt.flags)
			err := validateCloneMounts(&smbVolume{source: tt.source, subDir: tt.srcdir}, &smbVolume{source: tt.destination, subDir: tt.dstdir}, req.VolumeCapabilities)
			if (err == nil) != tt.valid {
				t.Fatalf("valid=%v, error=%v", tt.valid, err)
			}
		})
	}
}

func TestCreateCloneRejectsBeforeSideEffects(t *testing.T) {
	for _, tt := range []struct{ name, subdir, flag, sourceID string }{
		{"overlap", "src/child", "", "server/share#src#source-id"},
		{"case overlap", "SRC", "", "SERVER./SHARE#src#source-id"},
		{"noserverino", "dst", "noserverino", "server/share#src#source-id"},
		{"bad UNC", "dst", "", "server/share/../other#src#source-id"},
		{"source traversal", "dst", "", "server/share#../src#source-id"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := NewFakeDriver()
			d.workingMountDir = filepath.Join(t.TempDir(), "uncreated")
			req := cloneRequest("//server/share", tt.subdir, tt.flag)
			req.VolumeContentSource.GetVolume().VolumeId = tt.sourceID
			// A nil mounter would panic if validation reached a mount.
			d.mounter = nil
			_, err := d.CreateVolume(context.Background(), req)
			if err == nil {
				t.Fatal("accepted unsafe clone")
			}
			if _, err := os.Stat(d.workingMountDir); !os.IsNotExist(err) {
				t.Fatalf("created mount directory: %v", err)
			}
		})
	}
}

func TestClonePlatformCapabilities(t *testing.T) {
	found := false
	for _, capability := range controllerCapabilities() {
		if capability == csi.ControllerServiceCapability_RPC_CLONE_VOLUME {
			found = true
		}
	}
	if found != (runtime.GOOS == "linux") {
		t.Fatalf("clone advertised=%v on %s", found, runtime.GOOS)
	}
	if runtime.GOOS != "linux" {
		d := NewFakeDriver()
		err := d.copyFromVolume(context.Background(), cloneRequest("//server/share", "dst"), &smbVolume{source: "//server/share", subDir: "dst"})
		if status.Code(err) != codes.Unimplemented {
			t.Fatal(err)
		}
		if err := cloneVolume(context.Background(), "", "", "", "", cloneOptions{}); err == nil {
			t.Fatal("unsupported clone succeeded")
		}
	}
}

func TestCloneCanceledBeforeMount(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux clone controller")
	}
	d := NewFakeDriver()
	d.workingMountDir = filepath.Join(t.TempDir(), "uncreated")
	d.mounter = nil
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := d.CreateVolume(ctx, cloneRequest("//server/share", "dst"))
	if status.Code(err) != codes.Canceled {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(d.workingMountDir); !os.IsNotExist(err) {
		t.Fatalf("created mount directory: %v", err)
	}
}
