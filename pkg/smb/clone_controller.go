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

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
)

const cloneMountPrefix = ".csi-clone-mount-"

// cloneMountSession owns the controller's private staging identities, volume
// copies and operation lock. Only the foreground controller accesses mounted
// and lifecycle.transferred; abandoned mount cleanup waits for close to finish.
// Create sessions only after validating the clone and checking its context.
type cloneMountSession struct {
	driver              *Driver
	source, destination smbVolume
	operationKey        string
	work                string
	controllerDone      chan struct{}
	lifecycle           cloneMountLifecycle
	mounted             []*smbVolume
}

func newCloneMountSession(d *Driver, requestName string, source, destination *smbVolume) (*cloneMountSession, error) {
	// Mount directories must be controller-owned and independent of untrusted
	// volume IDs. Retries, including changed sources, share paths and a lock.
	if err := os.MkdirAll(d.workingMountDir, 0750); err != nil {
		return nil, status.Errorf(codes.Internal, "prepare clone mount directory: %v", err)
	}
	identity := fmt.Sprintf("%s%x", cloneMountPrefix, sha256.Sum256([]byte(requestName)))
	operationKey := identity + "-operation"
	if !d.volumeLocks.TryAcquire(operationKey) {
		return nil, status.Errorf(codes.Aborted, volumeOperationAlreadyExistsFmt, requestName)
	}
	s := &cloneMountSession{
		driver: d, source: *source, destination: *destination,
		operationKey:   operationKey,
		work:           filepath.Join(d.workingMountDir, identity),
		controllerDone: make(chan struct{}),
	}
	s.source.uuid = filepath.Join(identity, "source")
	s.destination.uuid = filepath.Join(identity, "destination")
	s.source.id = identity + "-source"
	s.destination.id = identity + "-destination"
	s.lifecycle = cloneMountLifecycle{
		cleanup:  s.cleanupAbandoned,
		finished: s.releaseOperation,
	}
	return s, nil
}

// mount cleans both stale endpoints before starting either new mount. A failed
// synchronous mount is cleaned immediately; an abandoned mount instead transfers
// cleanup and lock ownership through the existing node mount lifecycle adapter.
func (s *cloneMountSession) mount(ctx context.Context, volCap *csi.VolumeCapability, secrets map[string]string) error {
	ctx = context.WithValue(ctx, cloneMountLifecycleKey{}, &s.lifecycle)
	if err := os.MkdirAll(s.work, 0750); err != nil {
		return status.Errorf(codes.Internal, "prepare clone mount directory: %v", err)
	}
	// A prior cleanup may have failed. Fail closed rather than reuse a stale
	// mounted share, especially if this retry changed its source.
	for _, vol := range []*smbVolume{&s.source, &s.destination} {
		if err := s.driver.internalUnmount(ctx, vol); err != nil {
			return status.Errorf(codes.Internal, "clean up previous clone mount: %v", err)
		}
	}
	if err := s.mountVolume(ctx, &s.source, volCap, secrets); err != nil {
		return status.Errorf(codes.Internal, "failed to mount src smb server: %v", err)
	}
	if err := s.mountVolume(ctx, &s.destination, volCap, secrets); err != nil {
		return status.Errorf(codes.Internal, "failed to mount dst smb server: %v", err)
	}
	return nil
}

func (s *cloneMountSession) mountVolume(ctx context.Context, vol *smbVolume, volCap *csi.VolumeCapability, secrets map[string]string) error {
	if err := s.driver.internalMount(ctx, vol, volCap, secrets); err != nil {
		if !s.lifecycle.transferred {
			// A synchronous failure may leave an empty directory or partial mount.
			s.unmount(ctx, vol)
		}
		return err
	}
	s.mounted = append(s.mounted, vol)
	return nil
}

func (s *cloneMountSession) unmount(ctx context.Context, vol *smbVolume) {
	if err := s.driver.internalUnmount(ctx, vol); err != nil {
		klog.Warningf("failed to unmount clone smb server: %v", err)
	}
}

// close runs foreground cleanup in reverse mount order. On timeout/cancellation,
// the node mount retains both locks until Mount finishes and this cleanup ends.
func (s *cloneMountSession) close(ctx context.Context) {
	for i := len(s.mounted) - 1; i >= 0; i-- {
		s.unmount(ctx, s.mounted[i])
	}
	if !s.lifecycle.transferred {
		s.removeWork()
		s.releaseOperation()
	}
	close(s.controllerDone)
}

func (s *cloneMountSession) cleanupAbandoned(target, volumeID string) {
	// The node adapter calls this after Mount finishes, with its lock held.
	// Normal cleanup must finish before removing the shared work directory.
	<-s.controllerDone
	// Do not call NodeUnstageVolume here: it would reacquire the held node lock.
	if err := CleanupSMBMountPoint(s.driver.mounter, target, true, volumeID); err != nil {
		klog.Warningf("clean up abandoned clone mount %s: %v", target, err)
		return
	}
	if err := deleteKerberosCache(s.driver.krb5CacheDirectory, volumeID); err != nil {
		klog.Warningf("delete abandoned clone kerberos cache: %v", err)
	}
	s.removeWork()
	// The node adapter releases its lock before calling releaseOperation.
}

func (s *cloneMountSession) removeWork() {
	// Never recurse: failed unmounts must not delete remote data.
	if err := os.Remove(s.work); err != nil && !os.IsNotExist(err) {
		klog.Warningf("remove clone mount directory: %v", err)
	}
}

func (s *cloneMountSession) releaseOperation() {
	s.driver.volumeLocks.Release(s.operationKey)
}
