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
	"fmt"
	"path"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

const unsetOwner = -1

type cloneOptions struct {
	mode     uint32
	uid, gid int
}

// Validate before any mounts or destination creation. UNC paths are compared
// case-insensitively even when a server happens to be case-sensitive. This is
// intentionally conservative. DNS/share aliases and DFS referrals cannot be
// resolved from volume IDs; callers must ensure those do not overlap.
func validateCloneMounts(src, dst *smbVolume, capabilities []*csi.VolumeCapability) error {
	for _, capability := range capabilities {
		for _, flags := range capability.GetMount().GetMountFlags() {
			for _, flag := range strings.Split(flags, ",") {
				key := strings.ToLower(strings.TrimSpace(strings.SplitN(flag, "=", 2)[0]))
				switch key {
				case "bind", "rbind", "move", "remount", "shared", "rshared", "slave", "rslave", "private", "rprivate", "unbindable", "runbindable":
					// A UNC is also a valid local Linux pathname. Mount operations
					// must not replace the intended CIFS mount with a local mount
					// or modify an existing mount or its propagation instead.
					return fmt.Errorf("volume cloning does not support mount operation %s", key)
				case "noserverino":
					return fmt.Errorf("volume cloning does not support noserverino: client-generated inode numbers cannot reliably identify aliases")
				case "prefixpath", "prepath", "unc":
					return fmt.Errorf("volume cloning does not support %s: express the server/share-relative path in source instead", key)
				}
			}
		}
	}
	srcServer, srcShare, srcPath, err := cloneUNCPath(src.source, src.subDir, true)
	if err != nil {
		return fmt.Errorf("invalid clone source: %w", err)
	}
	dstServer, dstShare, dstPath, err := cloneUNCPath(dst.source, dst.subDir, false)
	if err != nil {
		return fmt.Errorf("invalid clone destination: %w", err)
	}
	if srcServer == dstServer && srcShare == dstShare {
		contains := func(parent, child string) bool {
			return parent == child || strings.HasPrefix(child, strings.TrimSuffix(parent, "/")+"/")
		}
		if contains(srcPath, dstPath) || contains(dstPath, srcPath) {
			return fmt.Errorf("clone source and destination overlap")
		}
	}
	return nil
}

func cloneUNCPath(source, subdir string, allowRoot bool) (string, string, string, error) {
	// Backslash is an SMB separator but a literal Linux filename character.
	// Reject ambiguity instead of letting the mount helper interpret it differently.
	if strings.ContainsAny(source+subdir, "\\\x00") {
		return "", "", "", fmt.Errorf("backslash or NUL in clone path")
	}
	parts := strings.Split(strings.Trim(source, "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", fmt.Errorf("source must include server and share")
	}
	if strings.HasPrefix(subdir, "/") || (!allowRoot && (subdir == "" || path.Clean(subdir) == ".")) {
		return "", "", "", fmt.Errorf("invalid clone subdirectory %q", subdir)
	}
	for _, part := range append(append([]string{}, parts...), strings.Split(subdir, "/")...) {
		if part == ".." {
			return "", "", "", fmt.Errorf("parent traversal in clone path")
		}
	}
	server := strings.TrimSuffix(strings.ToLower(parts[0]), ".")
	share := strings.ToLower(parts[1])
	if server == "" || share == "." {
		return "", "", "", fmt.Errorf("invalid server or share")
	}
	return server, share, strings.ToLower(path.Join("/", strings.Join(parts[2:], "/"), subdir)), nil
}
