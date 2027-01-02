/*
Copyright 2017 The Kubernetes Authors.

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
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"

	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/volume"
	mount "k8s.io/mount-utils"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"golang.org/x/net/context"

	"github.com/kubernetes-csi/csi-driver-smb/pkg/util"
	azcache "sigs.k8s.io/cloud-provider-azure/pkg/cache"
)

const mountTimeoutInSec = 110

// NodePublishVolume mount the volume from staging to target path
func (d *Driver) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	volCap := req.GetVolumeCapability()
	if volCap == nil {
		return nil, status.Error(codes.InvalidArgument, "Volume capability missing in request")
	}
	if err := isValidVolumeCapabilities([]*csi.VolumeCapability{volCap}); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}

	target := req.GetTargetPath()
	if len(target) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Target path not provided")
	}

	context := req.GetVolumeContext()
	if context != nil && strings.EqualFold(context[ephemeralField], trueValue) {
		// ephemeral volume
		util.SetKeyValueInMap(context, secretNamespaceField, context[podNamespaceField])
		klog.V(2).Infof("NodePublishVolume: ephemeral volume(%s) mount on %s", volumeID, target)
		_, err := d.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
			StagingTargetPath: target,
			VolumeContext:     context,
			VolumeCapability:  volCap,
			VolumeId:          volumeID,
		})
		return &csi.NodePublishVolumeResponse{}, err
	}

	source := req.GetStagingTargetPath()
	if len(source) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Staging target not provided")
	}

	// kubelet may skip NodeStageVolume while it still records the volume as
	// staged, so the bind either fails with "globalmount does not exist" (#737)
	// or binds a bare directory onto the pod.
	// Hold the same lock as NodeStageVolume and NodeUnstageVolume across the
	// corruption teardown, restage, stale-bind check, and pod bind.
	// nodeStageVolume does not acquire it again. Releasing it before the bind
	// would let NodeUnstageVolume remove the share in that gap.
	lockKey := fmt.Sprintf("%s-%s", volumeID, source)
	if acquired := d.volumeLocks.TryAcquire(lockKey); !acquired {
		return nil, status.Errorf(codes.Aborted, volumeOperationAlreadyExistsFmt, volumeID)
	}
	releaseLock := true
	defer func() {
		if releaseLock {
			d.volumeLocks.Release(lockKey)
		}
	}()

	if IsCorruptedDir(source) {
		klog.Warningf("NodePublishVolume: corrupted mount at %s, unmounting so the share can be restaged", source)
		if err := d.mounter.Unmount(source); err != nil {
			klog.Errorf("NodePublishVolume: Unmount %s failed: %v", source, err)
		}
	}

	staged, err := d.isStaged(source)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Could not inspect staging path %q: %v", source, err)
	}
	if !staged {
		if err := d.restageFromPublish(ctx, req, source, &releaseLock); err != nil {
			return nil, err
		}
	}

	mountOptions := []string{"bind"}
	readOnly := req.GetReadonly()

	// also check if the volume capability access mode is read-only
	if !readOnly && volCap.GetAccessMode() != nil {
		mode := volCap.GetAccessMode().GetMode()
		if mode == csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY ||
			mode == csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY {
			readOnly = true
		}
	}

	// also check if the volume mount flags contain "ro"
	if !readOnly {
		if m := volCap.GetMount(); m != nil {
			for _, flag := range m.GetMountFlags() {
				if flag == "ro" {
					readOnly = true
					klog.V(2).Infof("NodePublishVolume: mount flags contain 'ro', propagating to bind mount for volume %s on target %s", volumeID, target)
					break
				}
			}
		}
	}

	if readOnly {
		mountOptions = append(mountOptions, "ro")
	}

	mnt, err := d.ensureMountPoint(target)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Could not mount target %q: %v", target, err)
	}
	if mnt {
		// A bind taken while the staging path was an empty directory keeps that
		// directory after CIFS is mounted on the source. The next Publish sees a
		// staged source, and so does a second target that shares it. Compare the
		// mounted target with the staged share on every Publish.
		stale, err := d.targetBindIsStale(source, target)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "Could not compare target %q with staging path %q: %v", target, source, err)
		}
		if stale {
			klog.V(2).Infof("NodePublishVolume: unmounting stale bind %s; it does not show staged share %s volumeID(%s)", target, source, volumeID)
			if err := d.mounter.Unmount(target); err != nil {
				return nil, status.Errorf(codes.Internal, "Could not unmount stale target %q: %v", target, err)
			}
			mnt = false
		}
	}
	if mnt {
		klog.V(2).Infof("NodePublishVolume: %s is already mounted", target)
		return &csi.NodePublishVolumeResponse{}, nil
	}

	if err = preparePublishPath(target, d.mounter); err != nil {
		return nil, fmt.Errorf("prepare publish failed for %s with error: %v", target, err)
	}

	klog.V(2).Infof("NodePublishVolume: mounting %s at %s with mountOptions: %v volumeID(%s)", source, target, mountOptions, volumeID)
	if err := d.mounter.Mount(source, target, "", mountOptions); err != nil {
		if removeErr := os.Remove(target); removeErr != nil {
			return nil, status.Errorf(codes.Internal, "Could not remove mount target %q: %v", target, removeErr)
		}
		if isMissingStagingMountError(err) {
			return nil, status.Errorf(codes.FailedPrecondition, "Could not mount %q at %q: staging path is missing; NodeStageVolume must run: %v", source, target, err)
		}
		return nil, status.Errorf(codes.Internal, "Could not mount %q at %q: %v", source, target, err)
	}
	klog.V(2).Infof("NodePublishVolume: mount %s at %s volumeID(%s) successfully", source, target, volumeID)
	return &csi.NodePublishVolumeResponse{}, nil
}

// NodeUnpublishVolume unmount the volume from the target path
func (d *Driver) NodeUnpublishVolume(_ context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	targetPath := req.GetTargetPath()
	if len(targetPath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Target path missing in request")
	}

	klog.V(2).Infof("NodeUnpublishVolume: unmounting volume %s on %s", volumeID, targetPath)
	err := CleanupMountPoint(d.mounter, targetPath, true /*extensiveMountPointCheck*/)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to unmount target %q: %v", targetPath, err)
	}
	klog.V(2).Infof("NodeUnpublishVolume: unmount volume %s on %s successfully", volumeID, targetPath)
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// Returns true if the `word` contains a special character, i.e it can confuse mount command-line if passed as is:
// mount -t cifs -o username=something,password=word,...
// For now, only three such characters are known: "`,
func ContainsSpecialCharacter(word string) bool {
	return strings.Contains(word, "\"") || strings.Contains(word, "`") || strings.Contains(word, ",")
}

// NodeStageVolume mount the volume to a staging path
func (d *Driver) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	return d.nodeStageVolume(ctx, req, nil)
}

// nodeStageVolume mounts the share at the staging path.
// releaseLock is non-nil when the caller already holds the volumeID-stagingPath
// lock. A nil releaseLock acquires that lock. On mount timeout the lock stays
// held until the mount goroutine finishes; *releaseLock is set false so the
// caller does not release it early.
func (d *Driver) nodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest, releaseLock *bool) (*csi.NodeStageVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}

	volumeCapability := req.GetVolumeCapability()
	if volumeCapability == nil {
		return nil, status.Error(codes.InvalidArgument, "Volume capability not provided")
	}

	targetPath := req.GetStagingTargetPath()
	if len(targetPath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Staging target not provided")
	}

	context := req.GetVolumeContext()
	mountFlags := req.GetVolumeCapability().GetMount().GetMountFlags()
	volumeMountGroup := req.GetVolumeCapability().GetMount().GetVolumeMountGroup()
	secrets := req.GetSecrets()
	gidPresent := checkGidPresentInMountFlags(mountFlags)

	var source, subDir, secretName, secretNamespace, ephemeralVolMountOptions string
	var ephemeralVol bool
	subDirReplaceMap := map[string]string{}
	for k, v := range context {
		switch strings.ToLower(k) {
		case sourceField:
			source = v
		case subDirField:
			subDir = v
		case pvcNamespaceKey:
			subDirReplaceMap[pvcNamespaceMetadata] = v
		case pvcNameKey:
			subDirReplaceMap[pvcNameMetadata] = v
		case pvNameKey:
			subDirReplaceMap[pvNameMetadata] = v
		case secretNameField:
			secretName = v
		case secretNamespaceField:
			secretNamespace = v
		case ephemeralField:
			ephemeralVol = strings.EqualFold(v, trueValue)
		case mountOptionsField:
			ephemeralVolMountOptions = v
		}
	}

	if source == "" {
		return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("%s field is missing, current context: %v", sourceField, context))
	}

	lockKey := fmt.Sprintf("%s-%s", volumeID, targetPath)
	callerHoldsLock := releaseLock != nil
	var releaseOwned bool
	if !callerHoldsLock {
		if acquired := d.volumeLocks.TryAcquire(lockKey); !acquired {
			return nil, status.Errorf(codes.Aborted, volumeOperationAlreadyExistsFmt, volumeID)
		}
		releaseOwned = true
		releaseLock = &releaseOwned
		defer func() {
			if releaseOwned {
				d.volumeLocks.Release(lockKey)
			}
		}()
	}

	var username, password, domain string
	for k, v := range secrets {
		switch strings.ToLower(k) {
		case usernameField:
			username = strings.TrimSpace(v)
		case passwordField:
			password = strings.TrimSpace(v)
		case domainField:
			domain = strings.TrimSpace(v)
		}
	}

	if ephemeralVol {
		mountFlags = strings.Split(ephemeralVolMountOptions, ",")
	}

	// in guest login, username and password options are not needed
	requireUsernamePwdOption := !hasGuestMountOptions(mountFlags)
	if ephemeralVol && requireUsernamePwdOption {
		klog.V(2).Infof("NodeStageVolume: getting username and password from secret %s in namespace %s", secretName, secretNamespace)
		var err error
		username, password, domain, err = d.GetUserNamePasswordFromSecret(ctx, secretName, secretNamespace)
		if err != nil {
			return nil, status.Error(codes.Internal, fmt.Sprintf("Error getting username and password from secret %s in namespace %s: %v", secretName, secretNamespace, err))
		}
	}

	var mountOptions, sensitiveMountOptions []string
	if runtime.GOOS == "windows" {
		if domain == "" {
			domain = defaultDomainName
		}
		if requireUsernamePwdOption {
			if !strings.Contains(username, "\\") {
				username = fmt.Sprintf("%s\\%s", domain, username)
			}
			mountOptions = []string{username}
			sensitiveMountOptions = []string{password}
		}
	} else {
		var useKerberosCache, err = d.ensureKerberosCache(d.krb5CacheDirectory, d.krb5Prefix, volumeID, mountFlags, secrets)
		if err != nil {
			return nil, status.Error(codes.Internal, fmt.Sprintf("Error writing kerberos cache: %v", err))
		}
		if err := os.MkdirAll(targetPath, 0750); err != nil {
			return nil, status.Error(codes.Internal, fmt.Sprintf("MkdirAll %s failed with error: %v", targetPath, err))
		}
		if requireUsernamePwdOption && !useKerberosCache {
			if ContainsSpecialCharacter(password) {
				sensitiveMountOptions = []string{fmt.Sprintf("%s=%s", usernameField, username), fmt.Sprintf("%s=%s", passwordField, password)}
			} else {
				sensitiveMountOptions = []string{fmt.Sprintf("%s=%s,%s=%s", usernameField, username, passwordField, password)}
			}
		}
		mountOptions = mountFlags
		if !gidPresent && volumeMountGroup != "" {
			mountOptions = append(mountOptions, fmt.Sprintf("gid=%s", volumeMountGroup))
			if !raiseGroupRWXInMountFlags(mountOptions, "file_mode") {
				mountOptions = append(mountOptions, "file_mode=0774")
			}
			if !raiseGroupRWXInMountFlags(mountOptions, "dir_mode") {
				mountOptions = append(mountOptions, "dir_mode=0775")
			}
		}
		if domain != "" {
			mountOptions = append(mountOptions, fmt.Sprintf("%s=%s", domainField, domain))
		}
	}

	klog.V(2).Infof("NodeStageVolume: targetPath(%v) volumeID(%v) context(%v) mountflags(%v) mountOptions(%v)",
		targetPath, volumeID, context, mountFlags, mountOptions)

	isDirMounted, err := d.ensureMountPoint(targetPath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Could not mount target %s: %v", targetPath, err)
	}
	if isDirMounted {
		klog.V(2).Infof("NodeStageVolume: already mounted volume %s on target %s", volumeID, targetPath)
	} else {
		if err = prepareStagePath(targetPath, d.mounter); err != nil {
			return nil, fmt.Errorf("prepare stage path failed for %s with error: %v", targetPath, err)
		}
		if subDir != "" {
			// replace pv/pvc name namespace metadata in subDir
			subDir = replaceWithMap(subDir, subDirReplaceMap)

			source = strings.TrimRight(source, "/")
			source = fmt.Sprintf("%s/%s", source, subDir)
		}

		if err := validatePath(source); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid source path %q: %v", source, err)
		}
		keepLockHeld, mountErr := d.mountWithTimeout(ctx, source, targetPath, mountOptions, sensitiveMountOptions, volumeID, lockKey, time.Duration(mountTimeoutInSec)*time.Second)
		if keepLockHeld {
			*releaseLock = false
		}
		if mountErr != nil {
			return nil, mountErr
		}
		klog.V(2).Infof("volume(%s) mount %q on %q succeeded", volumeID, source, targetPath)
	}

	d.putStageSecrets(volumeID, targetPath, secrets)
	return &csi.NodeStageVolumeResponse{}, nil
}

// cloneMountLifecycle is private to controller clone mounts. Public node RPCs
// keep their existing behavior: late mounts remain staged for kubelet retries.
// transferred is set synchronously before mountWithTimeout returns; cleanup and
// finished run asynchronously, with the node lock held through cleanup.
type cloneMountLifecycleKey struct{}

type cloneMountLifecycle struct {
	cleanup     func(target, volumeID string)
	finished    func()
	transferred bool
}

// mountWithTimeout runs Mount in a goroutine and waits for it to finish, the
// gRPC context to be canceled, or the configured mount timeout to elapse. When
// the mount is still running after the wait ends (timeout or ctx cancellation),
// it returns keepLockHeld=true so the caller keeps the volume lock; a
// background goroutine releases the lock once the mount goroutine eventually
// returns. This prevents kubelet retries from spawning additional mount
// goroutines against the same target while a slow mount is still in flight.
// Controller clones additionally clean up abandoned mounts before releasing
// the node lock, then release their retained clone operation lock.
//
// Returned errors are already wrapped in gRPC status errors:
//   - mount failure                            -> codes.Internal
//   - timer expired                            -> codes.DeadlineExceeded
//   - ctx canceled with DeadlineExceeded cause -> codes.DeadlineExceeded
//   - ctx canceled (client canceled)           -> codes.Canceled
func (d *Driver) mountWithTimeout(ctx context.Context, source, targetPath string, mountOptions, sensitiveMountOptions []string, volumeID, lockKey string, timeout time.Duration) (keepLockHeld bool, err error) {
	mountDone := make(chan error, 1)
	go func() {
		mountDone <- Mount(d.mounter, source, targetPath, "cifs", mountOptions, sensitiveMountOptions, volumeID)
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	deferReleaseLock := func(reason string) {
		lifecycle, _ := ctx.Value(cloneMountLifecycleKey{}).(*cloneMountLifecycle)
		if lifecycle != nil {
			lifecycle.transferred = true
		}
		go func() {
			mountErr := <-mountDone
			if mountErr != nil {
				klog.Warningf("volume(%s) mount %q on %q failed after %s with %v", volumeID, source, targetPath, reason, mountErr)
			}
			if lifecycle != nil {
				lifecycle.cleanup(targetPath, volumeID)
			}
			d.volumeLocks.Release(lockKey)
			if lifecycle != nil {
				lifecycle.finished()
			}
			klog.V(2).Infof("volume(%s) mount goroutine finished after %s, released lock", volumeID, reason)
		}()
	}

	select {
	case mountErr := <-mountDone:
		if mountErr != nil {
			return false, status.Errorf(codes.Internal, "volume(%s) mount %q on %q failed with %v", volumeID, source, targetPath, mountErr)
		}
		return false, nil
	case <-timer.C:
		// Re-check mountDone non-blocking: select picks randomly among
		// ready cases, so the mount may have completed at the same instant
		// the timer fired.
		select {
		case mountErr := <-mountDone:
			if mountErr != nil {
				return false, status.Errorf(codes.Internal, "volume(%s) mount %q on %q failed with %v", volumeID, source, targetPath, mountErr)
			}
			return false, nil
		default:
		}
		deferReleaseLock("timeout")
		return true, status.Errorf(codes.DeadlineExceeded, "volume(%s) mount %q on %q timeout after %v", volumeID, source, targetPath, timeout)
	case <-ctx.Done():
		// Re-check mountDone: mount may have completed simultaneously.
		select {
		case mountErr := <-mountDone:
			if mountErr != nil {
				return false, status.Errorf(codes.Internal, "volume(%s) mount %q on %q failed with %v", volumeID, source, targetPath, mountErr)
			}
			return false, nil
		default:
		}
		deferReleaseLock("context cancellation")
		code := codes.Canceled
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			code = codes.DeadlineExceeded
		}
		return true, status.Errorf(code, "volume(%s) mount %q on %q canceled: %v", volumeID, source, targetPath, ctx.Err())
	}
}

// NodeUnstageVolume unmount the volume from the staging path
func (d *Driver) NodeUnstageVolume(_ context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	stagingTargetPath := req.GetStagingTargetPath()
	if len(stagingTargetPath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Staging target not provided")
	}

	lockKey := fmt.Sprintf("%s-%s", volumeID, stagingTargetPath)
	if acquired := d.volumeLocks.TryAcquire(lockKey); !acquired {
		return nil, status.Errorf(codes.Aborted, volumeOperationAlreadyExistsFmt, volumeID)
	}
	defer d.volumeLocks.Release(lockKey)

	klog.V(2).Infof("NodeUnstageVolume: CleanupMountPoint on %s with volume %s", stagingTargetPath, volumeID)
	if err := CleanupSMBMountPoint(d.mounter, stagingTargetPath, true /*extensiveMountPointCheck*/, volumeID); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to unmount staging target %q: %v", stagingTargetPath, err)
	}
	d.deleteStageSecrets(volumeID, stagingTargetPath)

	if err := deleteKerberosCache(d.krb5CacheDirectory, volumeID); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to delete kerberos cache: %v", err)
	}

	klog.V(2).Infof("NodeUnstageVolume: unmount volume %s on %s successfully", volumeID, stagingTargetPath)
	return &csi.NodeUnstageVolumeResponse{}, nil
}

// NodeGetCapabilities return the capabilities of the Node plugin
func (d *Driver) NodeGetCapabilities(_ context.Context, _ *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{
		Capabilities: d.NSCap,
	}, nil
}

// NodeGetInfo return info of the node on which this plugin is running
func (d *Driver) NodeGetInfo(_ context.Context, _ *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{
		NodeId: d.NodeID,
	}, nil
}

// NodeGetVolumeStats get volume stats
func (d *Driver) NodeGetVolumeStats(_ context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	if len(req.VolumeId) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume ID was empty")
	}
	if len(req.VolumePath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume path was empty")
	}

	// check if the volume stats is cached
	cache, err := d.volStatsCache.Get(req.VolumeId, azcache.CacheReadTypeDefault)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if cache != nil {
		resp := cache.(*csi.NodeGetVolumeStatsResponse)
		klog.V(6).Infof("NodeGetVolumeStats: volume stats for volume %s path %s is cached", req.VolumeId, req.VolumePath)
		return resp, nil
	}

	if _, err := os.Lstat(req.VolumePath); err != nil {
		if os.IsNotExist(err) {
			return nil, status.Errorf(codes.NotFound, "path %s does not exist", req.VolumePath)
		}
		return nil, status.Errorf(codes.Internal, "failed to stat file %s: %v", req.VolumePath, err)
	}

	volumeMetrics, err := volume.NewMetricsStatFS(req.VolumePath).GetMetrics()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get metrics: %v", err)
	}

	available, ok := volumeMetrics.Available.AsInt64()
	if !ok {
		return nil, status.Errorf(codes.Internal, "failed to transform volume available size(%v)", volumeMetrics.Available)
	}
	capacity, ok := volumeMetrics.Capacity.AsInt64()
	if !ok {
		return nil, status.Errorf(codes.Internal, "failed to transform volume capacity size(%v)", volumeMetrics.Capacity)
	}
	used, ok := volumeMetrics.Used.AsInt64()
	if !ok {
		return nil, status.Errorf(codes.Internal, "failed to transform volume used size(%v)", volumeMetrics.Used)
	}

	inodesFree, ok := volumeMetrics.InodesFree.AsInt64()
	if !ok {
		return nil, status.Errorf(codes.Internal, "failed to transform disk inodes free(%v)", volumeMetrics.InodesFree)
	}
	inodes, ok := volumeMetrics.Inodes.AsInt64()
	if !ok {
		return nil, status.Errorf(codes.Internal, "failed to transform disk inodes(%v)", volumeMetrics.Inodes)
	}
	inodesUsed, ok := volumeMetrics.InodesUsed.AsInt64()
	if !ok {
		return nil, status.Errorf(codes.Internal, "failed to transform disk inodes used(%v)", volumeMetrics.InodesUsed)
	}

	resp := csi.NodeGetVolumeStatsResponse{
		Usage: []*csi.VolumeUsage{
			{
				Unit:      csi.VolumeUsage_BYTES,
				Available: available,
				Total:     capacity,
				Used:      used,
			},
			{
				Unit:      csi.VolumeUsage_INODES,
				Available: inodesFree,
				Total:     inodes,
				Used:      inodesUsed,
			},
		},
	}

	// cache the volume stats per volume
	d.volStatsCache.Set(req.VolumeId, &resp)
	return &resp, err
}

// NodeExpandVolume node expand volume
// N/A for smb
func (d *Driver) NodeExpandVolume(_ context.Context, _ *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

// isStaged reports whether stagingPath holds a live share mount.
// A bare directory is not staged. On Windows the staging path is a symlink
// to the SMB global mapping; IsLikelyNotMountPoint reports that link and
// rejects an ordinary directory. Corruption teardown is done by the caller
// while it holds the staging lock.
func (d *Driver) isStaged(stagingPath string) (bool, error) {
	if stagingPath == "" {
		return false, nil
	}
	if IsCorruptedDir(stagingPath) {
		return false, nil
	}
	notMnt, err := d.mounter.IsLikelyNotMountPoint(stagingPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return !notMnt, nil
}

// targetBindIsStale reports whether a mounted target does not show the staged
// share. On Linux the mount device is compared. On Windows the publish path is
// a symlink and its target is compared with the staging path.
func (d *Driver) targetBindIsStale(source, target string) (bool, error) {
	mounts, err := d.mounter.List()
	if err != nil {
		if runtime.GOOS == "windows" {
			return symlinkTargetDiffers(source, target), nil
		}
		return false, err
	}
	src, srcOK := findMountPoint(mounts, source)
	dst, dstOK := findMountPoint(mounts, target)
	// A missing mount-table entry is a lookup failure. Unmounting the target
	// then would replace a healthy bind.
	if !srcOK || !dstOK {
		return false, nil
	}
	return src.Device != dst.Device, nil
}

func findMountPoint(mounts []mount.MountPoint, path string) (mount.MountPoint, bool) {
	key := mountPathKey(path)
	var found mount.MountPoint
	ok := false
	for _, mp := range mounts {
		if mountPathKey(mp.Path) == key {
			found = mp
			ok = true
		}
	}
	return found, ok
}

func mountPathKey(path string) string {
	if eval, err := filepath.EvalSymlinks(path); err == nil {
		path = eval
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return filepath.Clean(abs)
}

func symlinkTargetDiffers(source, target string) bool {
	link, err := os.Readlink(target)
	if err != nil {
		return false
	}
	return !pathsEqual(link, source)
}

func pathsEqual(a, b string) bool {
	norm := func(p string) string {
		if runtime.GOOS == "windows" {
			p = strings.ReplaceAll(p, "/", `\`)
			return strings.ToLower(filepath.Clean(p))
		}
		return filepath.Clean(p)
	}
	if norm(a) == norm(b) {
		return true
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return false
	}
	return norm(absA) == norm(absB)
}

// restageFromPublish mounts CIFS at stagingPath from within NodePublishVolume.
// The caller holds the staging lock. releaseLock is cleared when a timed-out
// mount keeps that lock until the mount goroutine returns.
func (d *Driver) restageFromPublish(ctx context.Context, req *csi.NodePublishVolumeRequest, stagingPath string, releaseLock *bool) error {
	volumeID := req.GetVolumeId()
	klog.V(2).Infof("NodePublishVolume: staging path %s for volume %s is missing or not a CIFS mount; restaging", stagingPath, volumeID)

	secrets := cloneSecrets(req.GetSecrets())
	if len(secrets) == 0 {
		secrets = d.getStageSecrets(volumeID, stagingPath)
	}

	var mountFlags []string
	if m := req.GetVolumeCapability().GetMount(); m != nil {
		mountFlags = m.GetMountFlags()
	}
	needsCreds := !hasGuestMountOptions(mountFlags)
	if needsCreds && len(secrets) == 0 {
		secretName, secretNamespace := getSecretNameAndNamespace(req.GetVolumeContext())
		if secretName != "" && secretNamespace != "" {
			recovered, err := d.getSecretData(ctx, secretName, secretNamespace)
			if err != nil {
				return status.Errorf(codes.Internal, "could not get recovery credentials from secret %s/%s: %v", secretNamespace, secretName, err)
			}
			secrets = recovered
		}
	}
	if needsCreds && len(secrets) == 0 {
		return status.Errorf(codes.FailedPrecondition,
			"volume %s is not staged at %s (globalmount missing or not a CIFS mount); NodeStageVolume must run",
			volumeID, stagingPath)
	}

	_, err := d.nodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
		VolumeId:          volumeID,
		StagingTargetPath: stagingPath,
		VolumeCapability:  req.GetVolumeCapability(),
		VolumeContext:     req.GetVolumeContext(),
		Secrets:           secrets,
	}, releaseLock)
	return err
}

func getSecretNameAndNamespace(context map[string]string) (string, string) {
	var secretName, secretNamespace string
	for k, v := range context {
		switch strings.ToLower(k) {
		case secretNameField:
			secretName = v
		case secretNamespaceField:
			secretNamespace = v
		}
	}
	return secretName, secretNamespace
}

// isMissingStagingMountError reports whether a mount failure names an absent
// path. Callers return FailedPrecondition for these so kubelet restages.
func isMissingStagingMountError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "does not exist") || strings.Contains(msg, "no such file or directory")
}

// ensureMountPoint: create mount point if not exists
// return <true, nil> if it's already a mounted point otherwise return <false, nil>
func (d *Driver) ensureMountPoint(target string) (bool, error) {
	notMnt, err := d.mounter.IsLikelyNotMountPoint(target)
	if err != nil && !os.IsNotExist(err) {
		if IsCorruptedDir(target) {
			notMnt = false
			klog.Warningf("detected corrupted mount for targetPath [%s]", target)
		} else {
			return !notMnt, err
		}
	}

	if runtime.GOOS != "windows" {
		// Check all the mountpoints in case IsLikelyNotMountPoint
		// cannot handle --bind mount
		mountList, err := d.mounter.List()
		if err != nil {
			return !notMnt, err
		}

		targetAbs, err := filepath.Abs(target)
		if err != nil {
			return !notMnt, err
		}

		for _, mountPoint := range mountList {
			if mountPoint.Path == targetAbs {
				notMnt = false
				break
			}
		}
	}

	if !notMnt {
		// testing original mount point, make sure the mount link is valid
		// Use ReadDir(1) instead of full os.ReadDir to avoid expensive directory listing
		f, err := os.Open(target)
		if err == nil {
			defer f.Close()
			_, err = f.ReadDir(1)
			// EOF means empty directory, which is valid
			if err == io.EOF {
				err = nil
			}
		}
		if err == nil {
			klog.V(2).Infof("already mounted to target %s", target)
			return !notMnt, nil
		}
		// mount link is invalid, now unmount and remount later
		klog.Warningf("ReadDir %s failed with %v, unmount this directory", target, err)
		if err := d.mounter.Unmount(target); err != nil {
			klog.Errorf("Unmount directory %s failed with %v", target, err)
			return !notMnt, err
		}
		notMnt = true
		return !notMnt, err
	}

	if err := makeDir(target); err != nil {
		klog.Errorf("MakeDir failed on target: %s (%v)", target, err)
		return !notMnt, err
	}

	return false, nil
}

func makeDir(pathname string) error {
	err := os.MkdirAll(pathname, os.FileMode(0755))
	if err != nil {
		if !os.IsExist(err) {
			return err
		}
	}
	return nil
}

func checkGidPresentInMountFlags(mountFlags []string) bool {
	for _, mountFlag := range mountFlags {
		if strings.HasPrefix(mountFlag, "gid") {
			return true
		}
	}
	return false
}

func hasKerberosMountOption(mountFlags []string) bool {
	for _, mountFlag := range mountFlags {
		if strings.HasPrefix(mountFlag, "sec=krb5") {
			return true
		}
	}
	return false
}

func getCredUID(mountFlags []string) (int, error) {
	var cruidPrefix = "cruid="
	for _, mountFlag := range mountFlags {
		if strings.HasPrefix(mountFlag, cruidPrefix) {
			return strconv.Atoi(strings.TrimPrefix(mountFlag, cruidPrefix))
		}
	}
	return -1, fmt.Errorf("Can't find credUid in mount flags")
}

func getKrb5CcacheName(krb5Prefix string, credUID int) string {
	return fmt.Sprintf("%s%d", krb5Prefix, credUID)
}

// returns absolute path for name of file inside krb5CacheDirectory
func getKerberosFilePath(krb5CacheDirectory, fileName string) string {
	return fmt.Sprintf("%s%s", krb5CacheDirectory, fileName)
}

func volumeKerberosCacheName(volumeID string) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(volumeID))
	return strings.ReplaceAll(strings.ReplaceAll(encoded, "/", "-"), "+", "_")
}

func kerberosCacheDirectoryExists(krb5CacheDirectory string) (bool, error) {
	_, err := os.Stat(krb5CacheDirectory)
	if os.IsNotExist(err) {
		return false, status.Error(codes.Internal, fmt.Sprintf("Directory for kerberos caches must exist, it will not be created: %s: %v", krb5CacheDirectory, err))
	} else if err != nil {
		return false, err
	}
	return true, nil
}

func getKerberosCache(krb5CacheDirectory, krb5Prefix string, credUID int, secrets map[string]string) (string, []byte, error) {
	var krb5CcacheName = getKrb5CcacheName(krb5Prefix, credUID)
	var krb5CcacheContent string
	for k, v := range secrets {
		switch strings.ToLower(k) {
		case krb5CcacheName:
			krb5CcacheContent = v
		}
	}
	if krb5CcacheContent == "" {
		return "", nil, status.Error(codes.InvalidArgument, fmt.Sprintf("Empty kerberos cache in key %s", krb5CcacheName))
	}
	content, err := base64.StdEncoding.DecodeString(krb5CcacheContent)
	if err != nil {
		return "", nil, status.Error(codes.InvalidArgument, fmt.Sprintf("Malformed kerberos cache in key %s, expected to be in base64 form: %v", krb5CcacheName, err))
	}
	var krb5CacheFileName = getKerberosFilePath(krb5CacheDirectory, getKrb5CcacheName(krb5Prefix, credUID))

	return krb5CacheFileName, content, nil
}

// ensureKerberosCache writes a volume-specific kerberos cache file and
// creates (or atomically updates) the krb5cc_<uid> symlink to point at it.
// Concurrent callers for the same cruid are safe: each writes its own cache
// file and the symlink is updated via temp-symlink + rename (atomic on Linux).
func (d *Driver) ensureKerberosCache(krb5CacheDirectory, krb5Prefix, volumeID string, mountFlags []string, secrets map[string]string) (bool, error) {
	if !hasKerberosMountOption(mountFlags) {
		return false, nil
	}

	_, err := kerberosCacheDirectoryExists(krb5CacheDirectory)
	if err != nil {
		return false, err
	}
	credUID, err := getCredUID(mountFlags)
	if err != nil {
		return false, err
	}
	krb5CacheFileName, content, err := getKerberosCache(krb5CacheDirectory, krb5Prefix, credUID, secrets)
	if err != nil {
		return false, err
	}

	// Write cache into volume-specific file so it can be cleaned up during unstage.
	volumeIDCacheAbsolutePath := getKerberosFilePath(krb5CacheDirectory, volumeKerberosCacheName(volumeID))
	if err := os.WriteFile(volumeIDCacheAbsolutePath, content, os.FileMode(0700)); err != nil {
		return false, status.Error(codes.Internal, fmt.Sprintf("failed to write kerberos cache %s: %v", volumeIDCacheAbsolutePath, err))
	}
	// Use gid -1 to leave the group unchanged; this avoids EPERM when the
	// process uid != gid and the caller is not root (e.g., unit-test environments).
	if err := os.Chown(volumeIDCacheAbsolutePath, credUID, -1); err != nil {
		return false, status.Error(codes.Internal, fmt.Sprintf("failed to chown kerberos cache %s to uid %d: %v", volumeIDCacheAbsolutePath, credUID, err))
	}

	// Atomic symlink update: create temp symlink then rename over the target.
	// os.Rename on Linux atomically replaces files and symlinks (but not directories).
	if info, err := os.Lstat(krb5CacheFileName); err == nil && info.IsDir() {
		if err := os.RemoveAll(krb5CacheFileName); err != nil {
			return false, status.Error(codes.Internal, fmt.Sprintf("failed to remove directory at kerberos cache path %s: %v", krb5CacheFileName, err))
		}
	}

	tempSymlink := fmt.Sprintf("%s.tmp.%d.%d", krb5CacheFileName, time.Now().UnixNano(), rand.Int63())
	if err := os.Symlink(volumeIDCacheAbsolutePath, tempSymlink); err != nil {
		return false, status.Error(codes.Internal, fmt.Sprintf("failed to create temp symlink %s -> %s: %v", tempSymlink, volumeIDCacheAbsolutePath, err))
	}
	if err := os.Rename(tempSymlink, krb5CacheFileName); err != nil {
		os.Remove(tempSymlink)
		return false, status.Error(codes.Internal, fmt.Sprintf("failed to rename symlink %s -> %s: %v", tempSymlink, krb5CacheFileName, err))
	}
	klog.V(2).Infof("Updated kerberos symlink %s -> %s", krb5CacheFileName, volumeIDCacheAbsolutePath)

	return true, nil
}

func deleteKerberosCache(krb5CacheDirectory, volumeID string) error {
	exists, err := kerberosCacheDirectoryExists(krb5CacheDirectory)
	// If not supported, simply return
	if !exists {
		return nil
	}
	if err != nil {
		return err
	}

	volumeIDCacheFileName := volumeKerberosCacheName(volumeID)

	var volumeIDCacheAbsolutePath = getKerberosFilePath(krb5CacheDirectory, volumeIDCacheFileName)
	_, err = os.Stat(volumeIDCacheAbsolutePath)
	// Not created or already removed
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}

	// If file with cache exists, full clean means removing symlinks to the file.
	dirEntries, _ := os.ReadDir(krb5CacheDirectory)
	for _, dirEntry := range dirEntries {
		filePath := getKerberosFilePath(krb5CacheDirectory, dirEntry.Name())
		lStat, _ := os.Lstat(filePath)
		// If it's a symlink, checking if it's pointing to the volume file in question
		if lStat != nil {
			target, _ := os.Readlink(filePath)
			if target == volumeIDCacheAbsolutePath {
				err = os.Remove(filePath)
				if err != nil {
					klog.Errorf("Error removing symlink to kerberos ticket cache: %s (%v)", filePath, err)
				}
			}
		}
	}

	err = os.Remove(volumeIDCacheAbsolutePath)
	if err != nil {
		klog.Errorf("Error removing symlink to kerberos ticket cache: %s (%v)", volumeIDCacheAbsolutePath, err)
	}

	return nil
}

// Raises RWX bits for group access in the mode arg. If mode is invalid, keep it unchanged.
func enableGroupRWX(mode string) string {
	v, e := strconv.ParseInt(mode, 0, 0)
	if e != nil || v < 0 {
		return mode
	}
	return fmt.Sprintf("0%o", v|070)
}

// Apply enableGroupRWX() to the option "flag=xyz"
func raiseGroupRWXInMountFlags(mountFlags []string, flag string) bool {
	for i, mountFlag := range mountFlags {
		mountFlagSplit := strings.Split(mountFlag, "=")
		if len(mountFlagSplit) != 2 || mountFlagSplit[0] != flag {
			continue
		}
		mountFlags[i] = fmt.Sprintf("%s=%s", flag, enableGroupRWX(mountFlagSplit[1]))
		return true
	}
	return false
}
