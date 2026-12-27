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
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	mount "k8s.io/mount-utils"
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

func TestCloneVolumeMountGroup(t *testing.T) {
	for _, tt := range []struct {
		name, group string
		valid       bool
	}{
		{"unset", "", true},
		{"root", "0", true},
		{"numeric", "1000", true},
		{"leading zeros", "01000", true},
		{"uint32 maximum", "4294967295", true},
		{"uint32 overflow", "4294967296", false},
		{"large overflow", "18446744073709551616", false},
		{"path override", "1000,prefixpath=other", false},
		{"mount operation", "1000,bind", false},
		{"group name", "users", false},
		{"negative", "-1", false},
		{"positive sign", "+1000", false},
		{"hexadecimal", "0x3e8", false},
		{"leading space", " 1000", false},
		{"trailing space", "1000 ", false},
		{"newline", "1000\n", false},
		{"carriage return", "1000\r", false},
		{"NUL", "1000\x00", false},
		{"non-ASCII digits", "１０００", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Validate every capability, even when an explicit gid mount flag
			// would currently prevent NodeStageVolume from using this field.
			for _, flags := range [][]string{nil, {"gid=2000"}} {
				for _, capabilityIndex := range []int{0, 1} {
					req := cloneRequest("//server/share", "dst", flags...)
					if capabilityIndex == 1 {
						req.VolumeCapabilities = append(req.VolumeCapabilities, cloneRequest("//server/share", "dst", flags...).VolumeCapabilities[0])
					}
					req.VolumeCapabilities[capabilityIndex].GetMount().VolumeMountGroup = tt.group
					err := validateCloneMounts(&smbVolume{source: "//server/share", subDir: "src"}, &smbVolume{source: "//server/share", subDir: "dst"}, req.VolumeCapabilities)
					if (err == nil) != tt.valid {
						t.Fatalf("capability %d, flags %v: valid=%v, error=%v", capabilityIndex, flags, tt.valid, err)
					}
					if !tt.valid && runtime.GOOS == "linux" {
						assertCloneRejectedBeforeMount(t, req)
					}
				}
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

func TestCloneMountOperations(t *testing.T) {
	for _, operation := range []string{"bind", "rbind", "move", "remount", "shared", "rshared", "slave", "rslave", "private", "rprivate", "unbindable", "runbindable"} {
		for _, form := range []string{operation, "vers=3.0, " + strings.ToUpper(operation) + " ", " " + operation + " =ignored"} {
			t.Run(operation+"/"+form, func(t *testing.T) {
				req := cloneRequest("//etc/ssl", "dst", form)
				src := &smbVolume{source: "//etc/ssl", subDir: "src"}
				dst := &smbVolume{source: "//etc/ssl", subDir: "dst"}
				if err := validateCloneMounts(src, dst, req.VolumeCapabilities); err == nil {
					t.Fatal("accepted unsafe mount operation")
				}
				if runtime.GOOS != "linux" {
					return
				}
				// Both mounts use the request's first capability. Also check
				// all other supplied capabilities rather than allowing a bypass.
				for _, capabilityIndex := range []int{0, 1} {
					req = cloneRequest("//etc/ssl", "dst", "vers=3.0")
					unsafeCapability := cloneRequest("//etc/ssl", "dst", form).VolumeCapabilities[0]
					if capabilityIndex == 0 {
						req.VolumeCapabilities[0] = unsafeCapability
					} else {
						req.VolumeCapabilities = append(req.VolumeCapabilities, unsafeCapability)
					}
					req.VolumeContentSource.GetVolume().VolumeId = "etc/ssl#src#source-id"
					assertCloneRejectedBeforeMount(t, req)
				}
			})
		}
	}
}

func assertCloneRejectedBeforeMount(t *testing.T, req *csi.CreateVolumeRequest) {
	t.Helper()
	d := NewFakeDriver()
	d.workingMountDir = filepath.Join(t.TempDir(), "uncreated")
	m := mount.NewFakeMounter(nil)
	d.mounter = &mount.SafeFormatAndMount{Interface: m}
	_, err := d.CreateVolume(context.Background(), req)
	if status.Code(err) != codes.InvalidArgument {
		// Do not print request values or mount errors: they may contain secrets.
		t.Fatalf("expected InvalidArgument, got %s", status.Code(err))
	}
	if len(m.GetLog()) != 0 {
		t.Fatal("rejected clone performed mount actions")
	}
	if _, err := os.Stat(d.workingMountDir); !os.IsNotExist(err) {
		t.Fatal("rejected clone created its mount directory")
	}
}

// Names deliberately describe the format, not the secret value.
func cloneCredentialCases() []struct {
	name, field, value string
	valid              bool
} {
	return []struct {
		name, field, value string
		valid              bool
	}{
		{"username", usernameField, "test", true},
		{"qualified username", usernameField, `DOMAIN\user`, true},
		{"UPN username", usernameField, "user@realm", true},
		{"domain", domainField, "EXAMPLE", true},
		{"empty domain", domainField, "", true},
		{"password", passwordField, "test", true},
		{"password comma", passwordField, "test,with=commas", true},
		{"password equals", passwordField, "test=with=equals", true},
		{"password quotes", passwordField, "test\"with`quotes", true},
		{"username mount option", usernameField, "test,noserverino", false},
		{"domain mount option", domainField, "example,prefixpath=other", false},
		{"uppercase secret key", "USERNAME", "test,bind", false},
		{"username LF", usernameField, "test\ndomain=other", false},
		{"username CR", usernameField, "test\rdomain=other", false},
		{"username NUL", usernameField, "test\x00other", false},
		{"username equals", usernameField, "test=other", true},
		{"domain LF", domainField, "test\nother", false},
		{"domain CR", domainField, "test\rother", false},
		{"domain NUL", domainField, "test\x00other", false},
		{"domain equals", domainField, "test=other", true},
		{"password LF", passwordField, "test,\nusername=other", false},
		{"password CR", passwordField, "test,\rdomain=other", false},
		{"password NUL", passwordField, "test\x00other", false},
		{"trailing separator", usernameField, "test\n", false},
	}
}

func TestValidateCloneSecrets(t *testing.T) {
	for _, tt := range cloneCredentialCases() {
		t.Run(tt.name, func(t *testing.T) {
			err := validateCloneSecrets(map[string]string{tt.field: tt.value})
			if (err == nil) != tt.valid {
				t.Fatalf("credential validation success=%v, want %v", err == nil, tt.valid)
			}
			if err != nil && strings.Contains(err.Error(), tt.value) {
				t.Fatal("credential validation leaked secret")
			}
		})
	}
}

func TestCreateCloneRejectsCredentialSeparators(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux clone controller")
	}
	for _, tt := range cloneCredentialCases() {
		if tt.valid {
			continue
		}
		t.Run(tt.name, func(t *testing.T) {
			// Exercise both inline options and the credentials-file path.
			for _, password := range []string{"test", "test,comma"} {
				req := cloneRequest("//server/share", "dst")
				req.Secrets = map[string]string{usernameField: "test", passwordField: password, domainField: "EXAMPLE"}
				delete(req.Secrets, strings.ToLower(tt.field))
				req.Secrets[tt.field] = tt.value
				assertCloneRejectedBeforeMount(t, req)
			}
		})
	}
}

func TestCloneMountOptionOverrides(t *testing.T) {
	for _, key := range []string{"cred", "credentials", "prefixpath", "prepath", "unc", "target", "path"} {
		for _, flag := range []string{key + "=other", "rw," + key + "=other", "vers=3.0, " + strings.ToUpper(key) + " =other"} {
			t.Run(key+"/"+flag, func(t *testing.T) {
				req := cloneRequest("//server/share", "dst", flag)
				if err := validateCloneMounts(&smbVolume{source: "//server/share", subDir: "src"}, &smbVolume{source: "//server/share", subDir: "dst"}, req.VolumeCapabilities); err == nil {
					t.Fatal("accepted mount option override")
				}
				if runtime.GOOS == "linux" {
					assertCloneRejectedBeforeMount(t, req)
				}
			})
		}
	}
}
