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
)

func TestCloneRealCIFS(t *testing.T) {
	srcMount, dstMount := os.Getenv("CSI_SMB_CLONE_TEST_SOURCE"), os.Getenv("CSI_SMB_CLONE_TEST_DESTINATION")
	if srcMount == "" || dstMount == "" {
		t.Skip("requires explicitly configured disposable CIFS mounts")
	}
	for _, root := range []string{srcMount, dstMount} {
		f, err := os.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		cifs, err := cloneIsCIFS(int(f.Fd()))
		f.Close()
		if err != nil || !cifs {
			t.Fatalf("%q is not CIFS: %v", root, err)
		}
	}
	src, err := os.MkdirTemp(srcMount, "csi-clone-test-source-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(src)
	dst, err := os.MkdirTemp(dstMount, "csi-clone-test-destination-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dst)
	cloneTestWrite(t, filepath.Join(src, "nested", "file"), "CIFS payload")
	cloneTestWrite(t, filepath.Join(dst, "retained"), "keep")
	cloneTestWrite(t, filepath.Join(dst, "nested", "file"), "old data")
	options := cloneOptions{uid: unsetOwner, gid: unsetOwner}
	for i := 0; i < 2; i++ {
		if err := cloneVolume(context.Background(), srcMount, filepath.Base(src), dstMount, filepath.Base(dst), options); err != nil {
			t.Fatal(err)
		}
		cloneTestRead(t, filepath.Join(dst, "nested", "file"), "CIFS payload")
		cloneTestRead(t, filepath.Join(dst, "retained"), "keep")
	}
}
