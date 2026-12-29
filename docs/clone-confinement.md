# Volume cloning: confinement and compatibility

Volume-to-volume cloning is implemented by the **Linux controller**. Windows
workers can mount the resulting volumes normally; a Windows or Darwin controller
does not advertise `CLONE_VOLUME` and rejects clone requests. Every clone,
including empty, directory-only and symlink-only trees, requires a functional
`/proc/self/fd` procfs directory. It is validated before destination creation or
metadata changes and held open for all regular-file reopens throughout the copy.
There is no fallback to reopening an untrusted source pathname.

The clone merges source contents into the destination, including on retry, and
retains unrelated destination entries. Source and destination roots and all their
subdirectory components must be directories, not symlinks. A symlink within the
source tree is copied as a symlink (never followed); the server/mount must support
symlink creation. FIFOs, sockets and devices are rejected. Destination regular
files are written to fresh inodes and renamed over old entries: neither an old
symlink target nor an old hardlinked inode is truncated. Existing directory
symlinks are refused. There is no `renameat2(RENAME_NOREPLACE)` requirement.

## Overlap and trust boundary

Before mounting or creating destination directories, the driver compares
server/share/subdirectory UNC paths, conservatively ignoring case and a trailing
server DNS dot. Equal paths and either ancestor direction are refused. `..`,
absolute subdirectories and ambiguous backslashes are refused, as are
`prefixpath`, `prepath` and `unc` mount options (express the path in `source`
instead).
An empty **source** subdirectory denotes the share root. Destination defaults
remain the requested volume name, not the share root.

Clone staging uses controller-owned `.csi-clone-mount-<hash>` directories. Ordinary
controller create/delete mount keys cannot select this top-level namespace or
the working directory itself; traversal in a request name is rejected even when
an explicit `subDir` is supplied. These checks happen before mount side effects.
The reservation does not apply to names inside a remote share or change public
clone source IDs, which are never used as clone staging paths.

Descriptor-relative traversal additionally checks directory device/inode
identities against the source ancestor chain and destination root. These checks
catch aliases on a shared filesystem, but are **not a general remote identity
oracle**. Independently mounted CIFS aliases, DNS aliases, different shares of
the same backing tree, DFS referrals, server-side reparse mechanisms and bind
mounts may have different identities for the same remote object. Case folding
also does not model every server's Unicode/name equivalence rules. Operators
must ensure that source and destination do not overlap through these mechanisms;
the clone does not resolve them or claim protection against a malicious server.

`noserverino` is rejected because locally generated inode numbers cannot reliably
identify aliases. Even with `serverino` (normally the CIFS default), a server may
not supply usable unique identifiers and the client may fall back to generated
ones. Therefore this option check alone does **not** establish alias safety.
Controller mount directories must be trusted, and other clients must not move
open directories outside the intended trees, replace temporary names, or alter
mounts during a clone. Pinning descriptors prevents pathname substitution from
redirecting opens; it does not freeze the server namespace.

## Metadata and consistency

* Data and basic timestamps are copied; large all-zero blocks are skipped with
  seek/truncate. Actual sparse allocation depends on the SMB server/filesystem.
* On CIFS, uid/gid/mode can be synthesized by mount options, and POSIX chmod/chown
  may fail, silently do nothing, or translate into Windows ACL operations. The
  clone deliberately does **not** issue chmod/chown or POSIX ACL operations on
  CIFS. Destination permissions/ownership inherit the destination server ACLs
  and mount configuration, rather than pretending to preserve POSIX metadata.
  CIFS directory/file creation requests use ordinary `0777`/`0666` modes,
  subject to umask and server/mount policy (including Unix extensions when
  enabled). There is no guarantee of a private intermediate destination.
* POSIX/Windows ACLs, other xattrs, DOS attributes and hardlink identity are not
  copied. This is a controlled compatibility difference from `cp -a`; workloads
  requiring exact security-descriptor or metadata replication need another copy
  mechanism. On local POSIX filesystems, basic owner/mode are preserved for tests.
* Symlink timestamps are omitted on kernels lacking the safe descriptor-relative
  timestamp operation. Other metadata/copy failures are reported, not suppressed.
* Cancellation is checked between entries and data chunks. It cannot interrupt
  a kernel I/O call blocked on the server. Failed/canceled copies may leave
  completed entries and directories; only the current temporary file is cleaned
  up. There is no whole-tree transaction, rollback, snapshot, or atomic source
  consistency guarantee. Quiesce writers when a consistent clone is required.

## Testing

`go test ./pkg/...` includes deterministic local filesystem attacks (root and
intermediate symlinks, hardlinks, pinned file substitution, FIFO rejection,
ancestor aliases, canceled/partial copies), sparse/timestamp tests and fake-mount
controller ordering tests. Tests requiring bind-mount privileges skip when
unavailable. These tests are not a substitute for CIFS interoperability testing.

The optional `TestCloneRealCIFS` uses **already mounted, disposable** CIFS trees:

```sh
CSI_SMB_CLONE_TEST_SOURCE=/mnt/disposable-source \
CSI_SMB_CLONE_TEST_DESTINATION=/mnt/disposable-destination \
go test ./pkg/smb -run '^TestCloneRealCIFS$' -v
```

Both paths must be real CIFS mount roots controlled by the tester and must not
alias. The test creates/removes only randomly named test subdirectories. It does
not create credentials, start a server, or mount/unmount anything. Exercise the
server versions and mount options used in production, especially default
non-POSIX CIFS mounts and optional symlink support.

The descriptor-copy implementation and local regressions are adapted from
`kubernetes-csi/csi-driver-nfs` PR #1344 under the Apache 2.0 license, with SMB
controller, mount, identity and metadata handling kept explicit here.
