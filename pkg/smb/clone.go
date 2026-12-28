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
	"strconv"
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
		// NodeStageVolume serializes this field into gid=<group>. Require a
		// decimal uint32 so it cannot inject additional mount options after
		// preflight. Empty means unspecified; do not alter ordinary node mounts.
		if group := capability.GetMount().GetVolumeMountGroup(); group != "" {
			if _, err := strconv.ParseUint(group, 10, 32); err != nil {
				return fmt.Errorf("volume cloning requires a numeric volume mount group in the uint32 range")
			}
		}
		for _, flags := range capability.GetMount().GetMountFlags() {
			for _, flag := range strings.Split(flags, ",") {
				key := strings.ToLower(strings.TrimSpace(strings.SplitN(flag, "=", 2)[0]))
				switch key {
				case "bind", "rbind", "move", "remount", "shared", "rshared", "slave", "rslave", "private", "rprivate", "unbindable", "runbindable":
					// A UNC is also a valid local Linux pathname. Mount operations
					// must not replace the intended CIFS mount with a local mount
					// or modify an existing mount or its propagation instead.
					return fmt.Errorf("volume cloning does not support mount operation %s", key)
				case "cred", "credentials":
					// External files bypass request-secret validation; older CIFS
					// helpers splice their username/domain into kernel options.
					return fmt.Errorf("volume cloning does not support credential file overrides: use request secrets")
				case "noserverino":
					return fmt.Errorf("volume cloning does not support noserverino: client-generated inode numbers cannot reliably identify aliases")
				case "prefixpath", "prepath", "unc", "target", "path":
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

// Both internal clone mounts use these request secrets. Validate the raw values
// before NodeStageVolume trims or serializes them, and never include a secret
// value in an error. This restriction is clone-only; ordinary node mounts keep
// their existing credential handling (including Windows' separate arguments).
func validateCloneSecrets(secrets map[string]string) error {
	for key, value := range secrets {
		switch strings.ToLower(key) {
		case usernameField, domainField:
			// These fields become comma-separated mount options. Username may
			// also become a key=value line in a credentials file, depending on
			// the password. Reject both formats' separators conservatively.
			// Only the first '=' separates a key from its value.
			if strings.ContainsAny(value, ",\r\n\x00") {
				return fmt.Errorf("volume cloning does not support separators in %s", strings.ToLower(key))
			}
		case passwordField:
			// The Linux helper safely writes commas, quotes, backticks and '='
			// in passwords as values. Newlines can inject credential-file keys
			// and NUL cannot be represented safely in either mount format.
			if strings.ContainsAny(value, "\r\n\x00") {
				return fmt.Errorf("volume cloning does not support separators in password")
			}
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
