/*
Copyright 2020 The Kubernetes Authors.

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
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-driver-smb/test/utils/testutil"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	mount "k8s.io/mount-utils"
	azcache "sigs.k8s.io/cloud-provider-azure/pkg/cache"
)

const (
	testServer    = "test-server/baseDir"
	testCSIVolume = "test-csi"
	testVolumeID  = "test-server/baseDir#test-csi##"
)

func TestControllerGetCapabilities(t *testing.T) {
	d := NewFakeDriver()
	controlCap := []*csi.ControllerServiceCapability{
		{
			Type: &csi.ControllerServiceCapability_Rpc{},
		},
	}
	d.Cap = controlCap
	req := csi.ControllerGetCapabilitiesRequest{}
	resp, err := d.ControllerGetCapabilities(context.Background(), &req)
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, resp.Capabilities, controlCap)
}

func TestCreateVolume(t *testing.T) {
	d := NewFakeDriver()

	blockVolCap := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Block{
				Block: &csi.VolumeCapability_BlockVolume{},
			},
		},
	}

	// Setup workingMountDir
	workingMountDir, err := os.Getwd()
	if err != nil {
		t.Errorf("failed to get current working directory")
	}
	d.workingMountDir = workingMountDir

	// Setup mounter
	mounter, err := NewFakeMounter()
	if err != nil {
		t.Fatalf("failed to get fake mounter: %v", err)
	}
	d.mounter = mounter

	sourceTest := testutil.GetWorkDirPath("test-csi", t)

	cases := []struct {
		name                     string
		req                      *csi.CreateVolumeRequest
		resp                     *csi.CreateVolumeResponse
		skipOnWindows            bool
		flakyWindowsErrorMessage string
		expectErr                bool
	}{
		{
			name: "valid defaults",
			req: &csi.CreateVolumeRequest{
				Name: testCSIVolume,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					sourceField: testServer,
				},
				Secrets: map[string]string{
					usernameField: "test",
					passwordField: "test",
					domainField:   "test_doamin",
				},
			},
			resp: &csi.CreateVolumeResponse{
				Volume: &csi.Volume{
					VolumeId: testVolumeID,
					VolumeContext: map[string]string{
						sourceField: testServer,
						subDirField: testCSIVolume,
					},
				},
			},
			skipOnWindows: true,
			flakyWindowsErrorMessage: fmt.Sprintf("volume(vol_1##) mount \"test-server\" on %#v failed with "+
				"smb mapping failed with error: rpc error: code = Unknown desc = NewSmbGlobalMapping failed.",
				sourceTest),
		},
		{
			name: "name empty",
			req: &csi.CreateVolumeRequest{
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					sourceField: testServer,
				},
			},
			expectErr: true,
		},
		{
			name: "Volume capabilities missing",
			req: &csi.CreateVolumeRequest{
				VolumeCapabilities: []*csi.VolumeCapability{},
			},
			expectErr: true,
		},
		{
			name: "block volume capability not supported",
			req: &csi.CreateVolumeRequest{
				VolumeCapabilities: blockVolCap,
			},
			expectErr: true,
		},
		{
			name: "invalid create context",
			req: &csi.CreateVolumeRequest{
				Name: testCSIVolume,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					"unknown-parameter": "foo",
				},
			},
			expectErr: true,
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if test.skipOnWindows && runtime.GOOS == "windows" {
				return
			}
			// Setup
			_ = os.MkdirAll(filepath.Join(d.workingMountDir, testCSIVolume), os.ModePerm)

			// Run
			resp, err := d.CreateVolume(context.TODO(), test.req)

			// Verify
			if test.expectErr && err == nil {
				t.Errorf("test %q failed; got success", test.name)
			}

			// separate assertion for flaky error messages
			if test.flakyWindowsErrorMessage != "" && runtime.GOOS == "windows" {
				fmt.Println("Skipping checks on Windows ENV") // nolint
			} else {
				if !test.expectErr && err != nil {
					t.Errorf("test %q failed: %v", test.name, err)
				}
				if !reflect.DeepEqual(resp, test.resp) {
					t.Errorf("test %q failed: got resp %+v, expected %+v", test.name, resp, test.resp)
				}
				if !test.expectErr {
					info, err := os.Stat(filepath.Join(d.workingMountDir, test.req.Name, test.req.Name))
					if err != nil {
						t.Errorf("test %q failed: couldn't find volume subdirectory: %v", test.name, err)
					}
					if !info.IsDir() {
						t.Errorf("test %q failed: subfile not a directory", test.name)
					}
				}
			}
		})
	}
}

func TestDeleteVolume(t *testing.T) {
	d := NewFakeDriver()

	// Setup workingMountDir
	workingMountDir, err := os.Getwd()
	if err != nil {
		t.Errorf("failed to get current working directory")
	}
	d.workingMountDir = workingMountDir

	// Setup mounter
	mounter, err := NewFakeMounter()
	if err != nil {
		t.Fatalf("failed to get fake mounter: %v", err)
	}
	d.mounter = mounter

	cases := []struct {
		desc        string
		req         *csi.DeleteVolumeRequest
		resp        *csi.DeleteVolumeResponse
		expectedErr error
	}{
		{
			desc:        "Volume ID missing",
			req:         &csi.DeleteVolumeRequest{},
			resp:        nil,
			expectedErr: status.Error(codes.InvalidArgument, "Volume ID missing in request"),
		},
		{
			desc: "Valid request",
			req: &csi.DeleteVolumeRequest{
				VolumeId: testVolumeID,
				Secrets: map[string]string{
					usernameField: "test",
					passwordField: "test",
					domainField:   "test_doamin",
				},
			},
			resp:        &csi.DeleteVolumeResponse{},
			expectedErr: nil,
		},
	}
	for _, test := range cases {
		t.Run(test.desc, func(t *testing.T) {
			// Setup
			_ = os.MkdirAll(filepath.Join(d.workingMountDir, testCSIVolume), os.ModePerm)
			_, _ = os.Create(filepath.Join(d.workingMountDir, testCSIVolume, testCSIVolume))
			// Run
			resp, err := d.DeleteVolume(context.TODO(), test.req)
			// Verify
			if runtime.GOOS == "windows" {
				// skip checks
				fmt.Println("Skipping checks on Windows ENV") // nolint
			} else {
				if test.expectedErr == nil && err != nil {
					t.Errorf("test %q failed: %v", test.desc, err)
				}
				if test.expectedErr != nil && err == nil {
					t.Errorf("test %q failed; expected error %v, got success", test.desc, test.expectedErr)
				}
				if !reflect.DeepEqual(resp, test.resp) {
					t.Errorf("test %q failed: got resp %+v, expected %+v", test.desc, resp, test.resp)
				}
				if _, err := os.Stat(filepath.Join(d.workingMountDir, testCSIVolume, testCSIVolume)); test.expectedErr == nil && !os.IsNotExist(err) {
					t.Errorf("test %q failed: expected volume subdirectory deleted, it still exists", test.desc)
				}
			}
		})
	}
}

func TestDeleteVolumeArchive(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Skipping test on Windows")
	}

	// no data means that the directory does not exist
	tests := []struct {
		desc                 string
		volumeData           string
		archivedData         string
		expectedArchivedData string
	}{
		{
			desc:                 "subdirectory is archived",
			volumeData:           "new",
			expectedArchivedData: "new",
		},
		{
			desc:                 "stale archived copy is replaced",
			volumeData:           "new",
			archivedData:         "old",
			expectedArchivedData: "new",
		},
		{
			desc:                 "archived copy is kept if the subdirectory was already archived",
			archivedData:         "old",
			expectedArchivedData: "old",
		},
	}

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			d := NewFakeDriver()
			d.workingMountDir = t.TempDir()
			d.removeArchivedVolumePath = true
			mounter, err := NewFakeMounter()
			assert.NoError(t, err)
			d.mounter = mounter

			volumePath := filepath.Join(d.workingMountDir, testCSIVolume, testCSIVolume)
			archivedPath := filepath.Join(d.workingMountDir, testCSIVolume, "archived-"+testCSIVolume)
			for path, data := range map[string]string{volumePath: test.volumeData, archivedPath: test.archivedData} {
				if data != "" {
					assert.NoError(t, os.MkdirAll(path, 0755))
					assert.NoError(t, os.WriteFile(filepath.Join(path, "data"), []byte(data), 0600))
				}
			}

			resp, err := d.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{
				VolumeId: "test-server/baseDir#test-csi##archive",
				Secrets: map[string]string{
					usernameField: "test",
					passwordField: "test",
				},
			})
			assert.NoError(t, err)
			assert.Equal(t, &csi.DeleteVolumeResponse{}, resp)

			assert.NoDirExists(t, volumePath)
			archivedData, err := os.ReadFile(filepath.Join(archivedPath, "data"))
			assert.NoError(t, err)
			assert.Equal(t, test.expectedArchivedData, string(archivedData))
		})
	}
}

func TestDeleteVolumeArchiveLookupError(t *testing.T) {
	d := NewFakeDriver()
	d.workingMountDir = t.TempDir()
	d.removeArchivedVolumePath = true
	// Treat the share as already mounted, without requiring CSI Proxy on Windows.
	d.mounter = &mount.SafeFormatAndMount{Interface: &fakeMounter{}}

	sourceDir := "loop"
	if runtime.GOOS == "windows" {
		// A symlink loop can report ENOENT on Windows. Instead, look up a
		// child of the reserved NUL device, which is not a directory.
		// The archive prefix makes archived-NUL an ordinary directory name.
		sourceDir = "NUL"
	}
	volumeID := "test-server/baseDir#" + sourceDir + "/volume#false_is_likely#archive"
	mountPath := filepath.Join(d.workingMountDir, "false_is_likely")
	archivedPath := filepath.Join(mountPath, "archived-"+sourceDir, "volume")
	if err := os.MkdirAll(archivedPath, 0755); err != nil {
		t.Fatalf("create archived directory: %v", err)
	}
	archivedFile := filepath.Join(archivedPath, "data")
	if err := os.WriteFile(archivedFile, []byte("old"), 0600); err != nil {
		t.Fatalf("write archived data: %v", err)
	}

	if runtime.GOOS != "windows" {
		// On Unix, a self-referential symlink produces ELOOP independently
		// of filesystem permissions, including when the test runs as root.
		if err := os.Symlink(sourceDir, filepath.Join(mountPath, sourceDir)); err != nil {
			t.Fatalf("create symlink loop: %v", err)
		}
	}
	_, err := os.Lstat(filepath.Join(mountPath, sourceDir, "volume"))
	if err == nil {
		t.Fatal("expected source lookup to fail")
	}
	if os.IsNotExist(err) {
		t.Fatalf("lookup error must not be ENOENT: %v", err)
	}

	resp, err := d.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{
		VolumeId: volumeID,
		Secrets: map[string]string{
			usernameField: "test",
			passwordField: "test",
		},
	})
	assert.Nil(t, resp)
	assert.Equal(t, codes.Internal, status.Code(err))
	assert.Contains(t, status.Convert(err).Message(), "failed to check subdirectory")

	archivedData, err := os.ReadFile(archivedFile)
	if err != nil {
		t.Fatalf("read archived data: %v", err)
	}
	assert.Equal(t, "old", string(archivedData))
	cache, err := d.volDeletionCache.Get(volumeID, azcache.CacheReadTypeDefault)
	if err != nil {
		t.Fatalf("read volume deletion cache: %v", err)
	}
	assert.Nil(t, cache, "failed deletion must not be cached as successful")
}

func TestValidateVolumeCapabilities(t *testing.T) {
	d := NewFakeDriver()
	mountVolCap := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		},
	}

	blockVolCap := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Block{
				Block: &csi.VolumeCapability_BlockVolume{},
			},
		},
	}

	tests := []struct {
		desc        string
		req         *csi.ValidateVolumeCapabilitiesRequest
		expectedErr error
	}{
		{
			desc:        "Volume ID missing",
			req:         &csi.ValidateVolumeCapabilitiesRequest{},
			expectedErr: status.Error(codes.InvalidArgument, "Volume ID missing in request"),
		},
		{
			desc:        "Volume capabilities missing",
			req:         &csi.ValidateVolumeCapabilitiesRequest{VolumeId: "vol_1"},
			expectedErr: status.Error(codes.InvalidArgument, "volume capabilities missing in request"),
		},
		{
			desc: "block volume capability not supported",
			req: &csi.ValidateVolumeCapabilitiesRequest{
				VolumeId:           "vol_1",
				VolumeCapabilities: blockVolCap,
			},
			expectedErr: status.Error(codes.InvalidArgument, "block volume capability not supported"),
		},
		{
			desc: "Valid request",
			req: &csi.ValidateVolumeCapabilitiesRequest{
				VolumeId:           "vol_1#f5713de20cde511e8ba4900#fileshare#diskname#",
				VolumeCapabilities: mountVolCap,
			},
			expectedErr: nil,
		},
	}

	for _, test := range tests {
		_, err := d.ValidateVolumeCapabilities(context.Background(), test.req)
		if !reflect.DeepEqual(err, test.expectedErr) {
			t.Errorf("[test: %s] Unexpected error: %v, expected error: %v", test.desc, err, test.expectedErr)
		}
	}
}

func TestControllerPublishVolume(t *testing.T) {
	d := NewFakeDriver()
	req := csi.ControllerPublishVolumeRequest{}
	resp, err := d.ControllerPublishVolume(context.Background(), &req)
	assert.Nil(t, resp)
	if !reflect.DeepEqual(err, status.Error(codes.Unimplemented, "")) {
		t.Errorf("Unexpected error: %v", err)
	}
}

func TestControllerUnpublishVolume(t *testing.T) {
	d := NewFakeDriver()
	req := csi.ControllerUnpublishVolumeRequest{}
	resp, err := d.ControllerUnpublishVolume(context.Background(), &req)
	assert.Nil(t, resp)
	if !reflect.DeepEqual(err, status.Error(codes.Unimplemented, "")) {
		t.Errorf("Unexpected error: %v", err)
	}
}

func TestGetCapacity(t *testing.T) {
	d := NewFakeDriver()
	req := csi.GetCapacityRequest{}
	resp, err := d.GetCapacity(context.Background(), &req)
	assert.Nil(t, resp)
	if !reflect.DeepEqual(err, status.Error(codes.Unimplemented, "")) {
		t.Errorf("Unexpected error: %v", err)
	}
}

func TestListVolumes(t *testing.T) {
	d := NewFakeDriver()
	req := csi.ListVolumesRequest{}
	resp, err := d.ListVolumes(context.Background(), &req)
	assert.Nil(t, resp)
	if !reflect.DeepEqual(err, status.Error(codes.Unimplemented, "")) {
		t.Errorf("Unexpected error: %v", err)
	}
}

func TestControllerExpandVolume(t *testing.T) {
	d := NewFakeDriver()

	testCases := []struct {
		name     string
		testFunc func(t *testing.T)
	}{
		{
			name: "volume ID missing",
			testFunc: func(t *testing.T) {
				req := &csi.ControllerExpandVolumeRequest{}
				_, err := d.ControllerExpandVolume(context.Background(), req)
				expectedErr := status.Error(codes.InvalidArgument, "Volume ID missing in request")
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
		{
			name: "Capacity Range missing",
			testFunc: func(t *testing.T) {
				req := &csi.ControllerExpandVolumeRequest{
					VolumeId: "unit-test",
				}
				_, err := d.ControllerExpandVolume(context.Background(), req)
				expectedErr := status.Error(codes.InvalidArgument, "Capacity Range missing in request")
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
		{
			name: "Error = nil",
			testFunc: func(t *testing.T) {
				req := &csi.ControllerExpandVolumeRequest{
					VolumeId: "unit-test",
					CapacityRange: &csi.CapacityRange{
						RequiredBytes: 10000,
					},
				}
				_, err := d.ControllerExpandVolume(context.Background(), req)
				if !reflect.DeepEqual(err, nil) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, nil)
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, tc.testFunc)
	}
}

func TestControllerGetVolume(t *testing.T) {
	d := NewFakeDriver()
	req := csi.ControllerGetVolumeRequest{}
	resp, err := d.ControllerGetVolume(context.Background(), &req)
	assert.Nil(t, resp)
	if !reflect.DeepEqual(err, status.Error(codes.Unimplemented, "")) {
		t.Errorf("Unexpected error: %v", err)
	}
}

func TestCreateSnapshot(t *testing.T) {
	d := NewFakeDriver()
	req := csi.CreateSnapshotRequest{}
	resp, err := d.CreateSnapshot(context.Background(), &req)
	assert.Nil(t, resp)
	if !reflect.DeepEqual(err, status.Error(codes.Unimplemented, "")) {
		t.Errorf("Unexpected error: %v", err)
	}
}

func TestDeleteSnapshot(t *testing.T) {
	d := NewFakeDriver()
	req := csi.DeleteSnapshotRequest{}
	resp, err := d.DeleteSnapshot(context.Background(), &req)
	assert.Nil(t, resp)
	if !reflect.DeepEqual(err, status.Error(codes.Unimplemented, "")) {
		t.Errorf("Unexpected error: %v", err)
	}
}

func TestListSnapshots(t *testing.T) {
	d := NewFakeDriver()
	req := csi.ListSnapshotsRequest{}
	resp, err := d.ListSnapshots(context.Background(), &req)
	assert.Nil(t, resp)
	if !reflect.DeepEqual(err, status.Error(codes.Unimplemented, "")) {
		t.Errorf("Unexpected error: %v", err)
	}
}

func TestGetSmbVolFromID(t *testing.T) {
	cases := []struct {
		desc      string
		volumeID  string
		source    string
		subDir    string
		uuid      string
		onDelete  string
		expectErr bool
	}{
		{
			desc:      "correct volume id",
			volumeID:  "smb-server.default.svc.cluster.local/share#pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
			source:    "//smb-server.default.svc.cluster.local/share",
			subDir:    "pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
			expectErr: false,
		},
		{
			desc:      "correct volume id with //",
			volumeID:  "//smb-server.default.svc.cluster.local/share#pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
			source:    "//smb-server.default.svc.cluster.local/share",
			subDir:    "pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
			expectErr: false,
		},
		{
			desc:      "correct volume id with empty uuid",
			volumeID:  "smb-server.default.svc.cluster.local/share#pvc-4729891a-f57e-4982-9c60-e9884af1be2f#",
			source:    "//smb-server.default.svc.cluster.local/share",
			subDir:    "pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
			expectErr: false,
		},
		{
			desc:      "correct volume id with multiple base directories",
			volumeID:  "smb-server.default.svc.cluster.local/share/dir1/dir2#pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
			source:    "//smb-server.default.svc.cluster.local/share/dir1/dir2",
			subDir:    "pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
			expectErr: false,
		},
		{
			desc:      "existing sub dir",
			volumeID:  "smb-server.default.svc.cluster.local/share#subdir#pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
			source:    "//smb-server.default.svc.cluster.local/share",
			subDir:    "subdir",
			uuid:      "pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
			expectErr: false,
		},
		{
			desc:      "valid request nested ondelete retain",
			volumeID:  "smb-server.default.svc.cluster.local/share#subdir#pvc-4729891a-f57e-4982-9c60-e9884af1be2f#retain",
			source:    "//smb-server.default.svc.cluster.local/share",
			subDir:    "subdir",
			uuid:      "pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
			onDelete:  "retain",
			expectErr: false,
		},
		{
			desc:      "valid request nested ondelete archive",
			volumeID:  "smb-server.default.svc.cluster.local/share#subdir#pvc-4729891a-f57e-4982-9c60-e9884af1be2f#archive",
			source:    "//smb-server.default.svc.cluster.local/share",
			subDir:    "subdir",
			uuid:      "pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
			onDelete:  "archive",
			expectErr: false,
		},
		{
			desc:      "incorrect volume id",
			volumeID:  "smb-server.default.svc.cluster.local/share",
			source:    "//smb-server.default.svc.cluster.local/share",
			subDir:    "pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
			expectErr: true,
		},
		{
			desc:      "subDir with path traversal should be rejected",
			volumeID:  "smb-server.default.svc.cluster.local/share#../../etc/shadow#pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
			expectErr: true,
		},
		{
			desc:      "uuid with path traversal should be rejected",
			volumeID:  "smb-server.default.svc.cluster.local/share#subdir#../../etc/shadow#delete",
			expectErr: true,
		},
	}
	for _, test := range cases {
		t.Run(test.desc, func(t *testing.T) {
			smbVolume, err := getSmbVolFromID(test.volumeID)

			if !test.expectErr {
				assert.Equal(t, smbVolume.source, test.source)
				assert.Equal(t, smbVolume.subDir, test.subDir)
				assert.Equal(t, smbVolume.uuid, test.uuid)
				assert.Equal(t, smbVolume.onDelete, test.onDelete)
				assert.Nil(t, err)
			} else {
				assert.NotNil(t, err)
			}
		})
	}
}

func TestGetVolumeIDFromSmbVol(t *testing.T) {
	cases := []struct {
		desc   string
		vol    *smbVolume
		result string
	}{
		{
			desc: "volume without uuid",
			vol: &smbVolume{
				source: "//smb-server.default.svc.cluster.local/share",
				subDir: "subdir",
			},
			result: "smb-server.default.svc.cluster.local/share#subdir##",
		},
		{
			desc: "volume with uuid",
			vol: &smbVolume{
				source: "//smb-server.default.svc.cluster.local/share",
				subDir: "subdir",
				uuid:   "uuid",
			},
			result: "smb-server.default.svc.cluster.local/share#subdir#uuid#",
		},
		{
			desc: "volume without subdir",
			vol: &smbVolume{
				source: "//smb-server.default.svc.cluster.local/share",
			},
			result: "smb-server.default.svc.cluster.local/share###",
		},
		{
			desc: "volume with nested onDelete retain",
			vol: &smbVolume{
				source:   "//smb-server.default.svc.cluster.local/share",
				subDir:   "subdir",
				uuid:     "uuid",
				onDelete: "retain",
			},
			result: "smb-server.default.svc.cluster.local/share#subdir#uuid#retain",
		},
	}

	for _, test := range cases {
		volumeID := getVolumeIDFromSmbVol(test.vol)
		assert.Equal(t, volumeID, test.result)
	}
}

func TestGetInternalMountPath(t *testing.T) {
	cases := []struct {
		desc            string
		workingMountDir string
		vol             *smbVolume
		result          string
	}{
		{
			desc:            "nil volume",
			workingMountDir: "/tmp",
			result:          "",
		},
		{
			desc:            "uuid not empty",
			workingMountDir: "/tmp",
			vol: &smbVolume{
				subDir: "subdir",
				uuid:   "uuid",
			},
			result: filepath.Join("/tmp", "uuid"),
		},
		{
			desc:            "uuid empty",
			workingMountDir: "/tmp",
			vol: &smbVolume{
				subDir: "subdir",
				uuid:   "",
			},
			result: filepath.Join("/tmp", "subdir"),
		},
	}

	for _, test := range cases {
		path := getInternalMountPath(test.workingMountDir, test.vol)
		assert.Equal(t, path, test.result)
	}
}

func TestNewSMBVolume(t *testing.T) {
	cases := []struct {
		desc      string
		name      string
		size      int64
		params    map[string]string
		expectVol *smbVolume
		expectErr error
	}{
		{
			desc: "subDir is specified",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source": "//smb-server.default.svc.cluster.local/share",
				"subDir": "subdir",
			},
			expectVol: &smbVolume{
				id:     "smb-server.default.svc.cluster.local/share#subdir#pv-name#",
				source: "//smb-server.default.svc.cluster.local/share",
				subDir: "subdir",
				size:   100,
				uuid:   "pv-name",
			},
		},
		{
			desc: "subDir with pv/pvc metadata is specified",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source":        "//smb-server.default.svc.cluster.local/share",
				"subDir":        fmt.Sprintf("subdir-%s-%s-%s", pvcNameMetadata, pvcNamespaceMetadata, pvNameMetadata),
				pvcNameKey:      "pvcname",
				pvcNamespaceKey: "pvcnamespace",
				pvNameKey:       "pvname",
			},
			expectVol: &smbVolume{
				id:     "smb-server.default.svc.cluster.local/share#subdir-pvcname-pvcnamespace-pvname#pv-name#",
				source: "//smb-server.default.svc.cluster.local/share",
				subDir: "subdir-pvcname-pvcnamespace-pvname",
				size:   100,
				uuid:   "pv-name",
			},
		},
		{
			desc: "subDir not specified",
			name: "pv-name",
			size: 200,
			params: map[string]string{
				"source": "//smb-server.default.svc.cluster.local/share",
			},
			expectVol: &smbVolume{
				id:     "smb-server.default.svc.cluster.local/share#pv-name##",
				source: "//smb-server.default.svc.cluster.local/share",
				subDir: "pv-name",
				size:   200,
				uuid:   "",
			},
		},
		{
			desc:      "invalid parameter",
			params:    map[string]string{"invalid-parameter": "value"},
			expectVol: nil,
			expectErr: fmt.Errorf("invalid parameter %s in storage class", "invalid-parameter"),
		},
		{
			desc:      "source value is empty",
			params:    map[string]string{},
			expectVol: nil,
			expectErr: fmt.Errorf("%s is a required parameter", sourceField),
		},
	}

	for _, test := range cases {
		vol, err := newSMBVolume(test.name, test.size, test.params, "")
		if !reflect.DeepEqual(err, test.expectErr) {
			t.Errorf("[test: %s] Unexpected error: %v, expected error: %v", test.desc, err, test.expectErr)
		}
		if !reflect.DeepEqual(vol, test.expectVol) {
			t.Errorf("[test: %s] Unexpected vol: %v, expected vol: %v", test.desc, vol, test.expectVol)
		}
	}
}

func TestIsValidVolumeCapabilities(t *testing.T) {
	mountVolumeCapabilities := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
		},
	}
	blockVolumeCapabilities := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Block{
				Block: &csi.VolumeCapability_BlockVolume{},
			},
		},
	}

	cases := []struct {
		desc      string
		volCaps   []*csi.VolumeCapability
		expectErr error
	}{
		{
			volCaps:   mountVolumeCapabilities,
			expectErr: nil,
		},
		{
			volCaps:   blockVolumeCapabilities,
			expectErr: fmt.Errorf("block volume capability not supported"),
		},
		{
			volCaps:   []*csi.VolumeCapability{},
			expectErr: fmt.Errorf("volume capabilities missing in request"),
		},
	}

	for _, test := range cases {
		err := isValidVolumeCapabilities(test.volCaps)
		if !reflect.DeepEqual(err, test.expectErr) {
			t.Errorf("[test: %s] Unexpected error: %v, expected error: %v", test.desc, err, test.expectErr)
		}
	}
}

func TestCopyFromVolume(t *testing.T) {
	d := NewFakeDriver()

	// Setup workingMountDir
	workingMountDir, err := os.Getwd()
	if err != nil {
		t.Errorf("failed to get current working directory")
	}
	d.workingMountDir = workingMountDir

	// Setup mounter
	mounter, err := NewFakeMounter()
	if err != nil {
		t.Fatalf("failed to get fake mounter: %v", err)
	}
	d.mounter = mounter

	cases := []struct {
		desc      string
		req       *csi.CreateVolumeRequest
		dstVol    *smbVolume
		expectErr error
	}{
		{
			desc: "getInternalVolumePath failed",
			req: &csi.CreateVolumeRequest{
				Name: testCSIVolume,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					sourceField: testServer,
				},
				Secrets: map[string]string{
					usernameField: "test",
					passwordField: "test",
					domainField:   "test_doamin",
				},
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Volume{
						Volume: &csi.VolumeContentSource_VolumeSource{
							VolumeId: "unit-test",
						},
					},
				},
			},
			dstVol: &smbVolume{
				id:     "smb-server.default.svc.cluster.local/share#pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
				source: "//smb-server.default.svc.cluster.local/share",
				subDir: "pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
			},
			expectErr: status.Error(codes.NotFound, "could not split \"unit-test\" into server and subDir"),
		},
		{
			desc: "missing source",
			req: &csi.CreateVolumeRequest{
				Name: testCSIVolume,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					sourceField: testServer,
				},
				Secrets: map[string]string{
					usernameField: "test",
					passwordField: "test",
					domainField:   "test_doamin",
				},
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Volume{
						Volume: &csi.VolumeContentSource_VolumeSource{
							VolumeId: testVolumeID,
						},
					},
				},
			},
			dstVol: &smbVolume{
				id:     "smb-server.default.svc.cluster.local/share#pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
				source: "//smb-server.default.svc.cluster.local/share",
				subDir: "pvc-4729891a-f57e-4982-9c60-e9884af1be2f",
			},
			expectErr: nil,
		},
	}

	for _, test := range cases {
		if test.desc == "missing source" && runtime.GOOS != "linux" {
			t.Skip("Skipping test on Windows")
		}

		// Setup
		_ = os.MkdirAll(filepath.Join(d.workingMountDir, testCSIVolume, testCSIVolume), os.ModePerm)

		err := d.copyFromVolume(context.TODO(), test.req, test.dstVol)
		if runtime.GOOS == "windows" {
			fmt.Println("Skipping checks on Windows ENV") // nolint
		} else {
			if test.desc == "missing source" {
				if status.Code(err) != codes.Internal {
					t.Errorf("expected missing source error, got %v", err)
				}
			} else if !reflect.DeepEqual(err, test.expectErr) {
				t.Errorf("[test: %s] Unexpected error: %v, expected error: %v", test.desc, err, test.expectErr)
			}
		}
	}
}

func TestNewSMBVolumeExtended(t *testing.T) {
	cases := []struct {
		desc                  string
		name                  string
		size                  int64
		params                map[string]string
		defaultOnDeletePolicy string
		expectVol             *smbVolume
		expectErr             bool
		expectErrMsg          string
	}{
		{
			desc: "subDir is specified",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source": "//smb-server.default.svc.cluster.local/share",
				"subDir": "subdir",
			},
			expectVol: &smbVolume{
				id:     "smb-server.default.svc.cluster.local/share#subdir#pv-name#",
				source: "//smb-server.default.svc.cluster.local/share",
				subDir: "subdir",
				size:   100,
				uuid:   "pv-name",
			},
		},
		{
			desc: "subDir with pv/pvc metadata is specified",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source":        "//smb-server.default.svc.cluster.local/share",
				"subDir":        fmt.Sprintf("subdir-%s-%s-%s", pvcNameMetadata, pvcNamespaceMetadata, pvNameMetadata),
				pvcNameKey:      "pvcname",
				pvcNamespaceKey: "pvcnamespace",
				pvNameKey:       "pvname",
			},
			expectVol: &smbVolume{
				id:     "smb-server.default.svc.cluster.local/share#subdir-pvcname-pvcnamespace-pvname#pv-name#",
				source: "//smb-server.default.svc.cluster.local/share",
				subDir: "subdir-pvcname-pvcnamespace-pvname",
				size:   100,
				uuid:   "pv-name",
			},
		},
		{
			desc: "subDir not specified",
			name: "pv-name",
			size: 200,
			params: map[string]string{
				"source": "//smb-server.default.svc.cluster.local/share",
			},
			expectVol: &smbVolume{
				id:     "smb-server.default.svc.cluster.local/share#pv-name##",
				source: "//smb-server.default.svc.cluster.local/share",
				subDir: "pv-name",
				size:   200,
				uuid:   "",
			},
		},
		{
			desc:         "invalid parameter",
			params:       map[string]string{"invalid-parameter": "value"},
			expectVol:    nil,
			expectErr:    true,
			expectErrMsg: "invalid parameter invalid-parameter in storage class",
		},
		{
			desc:         "source value is empty",
			params:       map[string]string{},
			expectVol:    nil,
			expectErr:    true,
			expectErrMsg: fmt.Sprintf("%s is a required parameter", sourceField),
		},
		{
			desc:                  "with default onDelete policy",
			name:                  "pv-name",
			size:                  100,
			defaultOnDeletePolicy: "delete",
			params: map[string]string{
				"source": "//smb-server.default.svc.cluster.local/share",
			},
			expectVol: &smbVolume{
				id:       "smb-server.default.svc.cluster.local/share#pv-name##",
				source:   "//smb-server.default.svc.cluster.local/share",
				subDir:   "pv-name",
				size:     100,
				uuid:     "",
				onDelete: "delete",
			},
		},
		{
			desc:                  "onDelete param overrides default policy",
			name:                  "pv-name",
			size:                  100,
			defaultOnDeletePolicy: "delete",
			params: map[string]string{
				"source":   "//smb-server.default.svc.cluster.local/share",
				"ondelete": "retain",
			},
			expectVol: &smbVolume{
				id:       "smb-server.default.svc.cluster.local/share#pv-name##retain",
				source:   "//smb-server.default.svc.cluster.local/share",
				subDir:   "pv-name",
				size:     100,
				uuid:     "",
				onDelete: "retain",
			},
		},
		{
			desc:                  "onDelete archive policy",
			name:                  "pv-name",
			size:                  100,
			defaultOnDeletePolicy: "",
			params: map[string]string{
				"source":   "//smb-server.default.svc.cluster.local/share",
				"ondelete": "archive",
			},
			expectVol: &smbVolume{
				id:       "smb-server.default.svc.cluster.local/share#pv-name##archive",
				source:   "//smb-server.default.svc.cluster.local/share",
				subDir:   "pv-name",
				size:     100,
				uuid:     "",
				onDelete: "archive",
			},
		},
		{
			desc: "case insensitive source parameter",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"SOURCE": "//smb-server.default.svc.cluster.local/share",
			},
			expectVol: &smbVolume{
				id:     "smb-server.default.svc.cluster.local/share#pv-name##",
				source: "//smb-server.default.svc.cluster.local/share",
				subDir: "pv-name",
				size:   100,
				uuid:   "",
			},
		},
		{
			desc: "case insensitive subDir parameter",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source": "//smb-server.default.svc.cluster.local/share",
				"SUBDIR": "mysubdir",
			},
			expectVol: &smbVolume{
				id:     "smb-server.default.svc.cluster.local/share#mysubdir#pv-name#",
				source: "//smb-server.default.svc.cluster.local/share",
				subDir: "mysubdir",
				size:   100,
				uuid:   "pv-name",
			},
		},
		{
			desc: "nested subDir path",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source": "//smb-server.default.svc.cluster.local/share",
				"subDir": "dir1/dir2/dir3",
			},
			expectVol: &smbVolume{
				id:     "smb-server.default.svc.cluster.local/share#dir1/dir2/dir3#pv-name#",
				source: "//smb-server.default.svc.cluster.local/share",
				subDir: "dir1/dir2/dir3",
				size:   100,
				uuid:   "pv-name",
			},
		},
		{
			desc: "zero size volume",
			name: "pv-name",
			size: 0,
			params: map[string]string{
				"source": "//smb-server.default.svc.cluster.local/share",
			},
			expectVol: &smbVolume{
				id:     "smb-server.default.svc.cluster.local/share#pv-name##",
				source: "//smb-server.default.svc.cluster.local/share",
				subDir: "pv-name",
				size:   0,
				uuid:   "",
			},
		},
	}

	for _, test := range cases {
		t.Run(test.desc, func(t *testing.T) {
			vol, err := newSMBVolume(test.name, test.size, test.params, test.defaultOnDeletePolicy)
			if test.expectErr {
				assert.NotNil(t, err)
				if test.expectErrMsg != "" {
					assert.Contains(t, err.Error(), test.expectErrMsg)
				}
				assert.Nil(t, vol)
			} else {
				assert.Nil(t, err)
				assert.Equal(t, test.expectVol, vol)
			}
		})
	}
}

func TestNewSMBVolumeValidation(t *testing.T) {
	cases := []struct {
		desc                  string
		name                  string
		size                  int64
		params                map[string]string
		defaultOnDeletePolicy string
		expectVol             *smbVolume
		expectErr             bool
		expectErrMsg          string
	}{
		{
			desc: "valid source with subDir",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source": "//smb-server.default.svc.cluster.local/share",
				"subDir": "subdir",
			},
			expectVol: &smbVolume{
				id:     "smb-server.default.svc.cluster.local/share#subdir#pv-name#",
				source: "//smb-server.default.svc.cluster.local/share",
				subDir: "subdir",
				size:   100,
				uuid:   "pv-name",
			},
		},
		{
			desc: "invalid source format",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source": "//smb-server.default.svc.cluster.local/share/../other",
			},
			expectErr:    true,
			expectErrMsg: "invalid source \"//smb-server.default.svc.cluster.local/share/../other\": path contains directory traversal sequence",
		},
		{
			desc: "invalid subDir format",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source": "//smb-server.default.svc.cluster.local/share",
				"subDir": "subdir/../other",
			},
			expectErr:    true,
			expectErrMsg: "invalid subDir \"subdir/../other\": path contains directory traversal sequence",
		},
		{
			desc: "source without subDir uses pv name",
			name: "my-pv-name",
			size: 200,
			params: map[string]string{
				"source": "//smb-server/share",
			},
			expectVol: &smbVolume{
				id:     "smb-server/share#my-pv-name##",
				source: "//smb-server/share",
				subDir: "my-pv-name",
				size:   200,
				uuid:   "",
			},
		},
		{
			desc:         "missing source parameter",
			name:         "pv-name",
			size:         100,
			params:       map[string]string{},
			expectErr:    true,
			expectErrMsg: "source is a required parameter",
		},
		{
			desc: "invalid parameter in storage class",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source":           "//smb-server/share",
				"unknownParameter": "value",
			},
			expectErr:    true,
			expectErrMsg: "invalid parameter unknownParameter in storage class",
		},
		{
			desc:                  "default onDelete policy applied",
			name:                  "pv-name",
			size:                  100,
			defaultOnDeletePolicy: "delete",
			params: map[string]string{
				"source": "//smb-server/share",
			},
			expectVol: &smbVolume{
				id:       "smb-server/share#pv-name##",
				source:   "//smb-server/share",
				subDir:   "pv-name",
				size:     100,
				uuid:     "",
				onDelete: "delete",
			},
		},
		{
			desc:                  "onDelete parameter overrides default",
			name:                  "pv-name",
			size:                  100,
			defaultOnDeletePolicy: "delete",
			params: map[string]string{
				"source":   "//smb-server/share",
				"ondelete": "retain",
			},
			expectVol: &smbVolume{
				id:       "smb-server/share#pv-name##retain",
				source:   "//smb-server/share",
				subDir:   "pv-name",
				size:     100,
				uuid:     "",
				onDelete: "retain",
			},
		},
		{
			desc: "onDelete archive policy",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source":   "//smb-server/share",
				"ondelete": "archive",
			},
			expectVol: &smbVolume{
				id:       "smb-server/share#pv-name##archive",
				source:   "//smb-server/share",
				subDir:   "pv-name",
				size:     100,
				uuid:     "",
				onDelete: "archive",
			},
		},
		{
			desc: "case insensitive SOURCE parameter",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"SOURCE": "//smb-server/share",
			},
			expectVol: &smbVolume{
				id:     "smb-server/share#pv-name##",
				source: "//smb-server/share",
				subDir: "pv-name",
				size:   100,
				uuid:   "",
			},
		},
		{
			desc: "case insensitive SUBDIR parameter",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source": "//smb-server/share",
				"SUBDIR": "mysubdir",
			},
			expectVol: &smbVolume{
				id:     "smb-server/share#mysubdir#pv-name#",
				source: "//smb-server/share",
				subDir: "mysubdir",
				size:   100,
				uuid:   "pv-name",
			},
		},
		{
			desc: "case insensitive ONDELETE parameter",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source":   "//smb-server/share",
				"ONDELETE": "retain",
			},
			expectVol: &smbVolume{
				id:       "smb-server/share#pv-name##retain",
				source:   "//smb-server/share",
				subDir:   "pv-name",
				size:     100,
				uuid:     "",
				onDelete: "retain",
			},
		},
		{
			desc: "subDir with pvc metadata replacement",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source":        "//smb-server/share",
				"subDir":        fmt.Sprintf("%s-%s-%s", pvcNameMetadata, pvcNamespaceMetadata, pvNameMetadata),
				pvcNameKey:      "mypvc",
				pvcNamespaceKey: "mynamespace",
				pvNameKey:       "mypv",
			},
			expectVol: &smbVolume{
				id:     "smb-server/share#mypvc-mynamespace-mypv#pv-name#",
				source: "//smb-server/share",
				subDir: "mypvc-mynamespace-mypv",
				size:   100,
				uuid:   "pv-name",
			},
		},
		{
			desc: "nested subDir path",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source": "//smb-server/share",
				"subDir": "level1/level2/level3",
			},
			expectVol: &smbVolume{
				id:     "smb-server/share#level1/level2/level3#pv-name#",
				source: "//smb-server/share",
				subDir: "level1/level2/level3",
				size:   100,
				uuid:   "pv-name",
			},
		},
		{
			desc: "zero size volume",
			name: "pv-name",
			size: 0,
			params: map[string]string{
				"source": "//smb-server/share",
			},
			expectVol: &smbVolume{
				id:     "smb-server/share#pv-name##",
				source: "//smb-server/share",
				subDir: "pv-name",
				size:   0,
				uuid:   "",
			},
		},
		{
			desc: "large size volume",
			name: "pv-name",
			size: 1099511627776, // 1 TiB
			params: map[string]string{
				"source": "//smb-server/share",
			},
			expectVol: &smbVolume{
				id:     "smb-server/share#pv-name##",
				source: "//smb-server/share",
				subDir: "pv-name",
				size:   1099511627776,
				uuid:   "",
			},
		},
		{
			desc: "source with multiple path segments",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source": "//smb-server/share/dir1/dir2",
			},
			expectVol: &smbVolume{
				id:     "smb-server/share/dir1/dir2#pv-name##",
				source: "//smb-server/share/dir1/dir2",
				subDir: "pv-name",
				size:   100,
				uuid:   "",
			},
		},
		{
			desc: "partial pvc metadata in subDir",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				"source":   "//smb-server/share",
				"subDir":   fmt.Sprintf("prefix-%s-suffix", pvcNameMetadata),
				pvcNameKey: "mypvc",
			},
			expectVol: &smbVolume{
				id:     "smb-server/share#prefix-mypvc-suffix#pv-name#",
				source: "//smb-server/share",
				subDir: "prefix-mypvc-suffix",
				size:   100,
				uuid:   "pv-name",
			},
		},
		{
			desc:                  "empty onDelete with empty default",
			name:                  "pv-name",
			size:                  100,
			defaultOnDeletePolicy: "",
			params: map[string]string{
				"source": "//smb-server/share",
			},
			expectVol: &smbVolume{
				id:       "smb-server/share#pv-name##",
				source:   "//smb-server/share",
				subDir:   "pv-name",
				size:     100,
				uuid:     "",
				onDelete: "",
			},
		},
	}

	for _, test := range cases {
		t.Run(test.desc, func(t *testing.T) {
			vol, err := newSMBVolume(test.name, test.size, test.params, test.defaultOnDeletePolicy)
			if test.expectErr {
				assert.NotNil(t, err)
				if test.expectErrMsg != "" {
					assert.Contains(t, err.Error(), test.expectErrMsg)
				}
				assert.Nil(t, vol)
			} else {
				assert.Nil(t, err)
				assert.Equal(t, test.expectVol, vol)
			}
		})
	}
}

func TestControllerMountNamespace(t *testing.T) {
	for _, tt := range []struct {
		name  string
		valid bool
	}{
		{"pvc-id", true}, {"nested/pvc-id", true},
		{"nested/.csi-clone-mount-id", true},
		{".csi-clone-other", true},
		{".csi-clone-mount-id", false},
		{".CSI-CLONE-MOUNT-id/source", false},
		{".csi-clone-mount-id/source", false},
		{"./.csi-clone-mount-id//destination", false},
		{"/.csi-clone-mount-id/source", false},
		{`.csi-clone-mount-id\source`, false},
		{"ordinary/../.csi-clone-mount-id/source", false},
		{"../escape", false}, {"", false}, {".", false}, {"./", false}, {"/", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, subdir := range []string{"data", ""} {
				_, err := newSMBVolume(tt.name, 0, map[string]string{sourceField: "//server/share", subDirField: subdir}, "delete")
				// CreateVolume rejects an empty request name before newSMBVolume.
				valid := tt.valid || (tt.name == "" && subdir != "")
				if (err == nil) != valid {
					t.Errorf("create name %q subdir %q: valid=%v error=%v", tt.name, subdir, valid, err)
				}
			}
			for _, id := range []string{"server/share#data#" + tt.name, "server/share#" + tt.name} {
				vol, err := getSmbVolFromID(id)
				if err == nil {
					err = validateControllerMountPath(vol)
				}
				// An empty UUID selects the nonempty subdirectory as its mount key.
				valid := tt.valid || (tt.name == "" && id == "server/share#data#")
				if (err == nil) != valid {
					t.Errorf("decode %q: valid=%v error=%v", id, valid, err)
				}
			}
		})
	}
}
