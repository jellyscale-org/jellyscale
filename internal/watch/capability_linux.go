//go:build linux

package watch

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// zfsSuperMagic is Linux ZFS's statfs magic (not defined in golang.org/x/sys/unix).
const zfsSuperMagic uint64 = 0x2fc12fc1

// ProbeFS inspects path with statfs(2) and reports whether it is heuristically
// watchable with local Linux inotify under watch = auto.
func ProbeFS(path string) Capability {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return Capability{
			Watchable: false,
			Retryable: true,
			FSType:    "unknown",
			Reason:    fmt.Sprintf("statfs failed: %s", err),
		}
	}
	return ClassifyFSMagic(uint64(st.Type))
}

// ClassifyFSMagic maps a Linux statfs(2) f_type value to the local-watching
// capability heuristic.
func ClassifyFSMagic(magic uint64) Capability {
	switch magic {
	case uint64(unix.EXT4_SUPER_MAGIC):
		return Capability{Watchable: true, FSType: "ext4", Magic: magic}
	case uint64(unix.XFS_SUPER_MAGIC):
		return Capability{Watchable: true, FSType: "xfs", Magic: magic}
	case uint64(unix.BTRFS_SUPER_MAGIC):
		return Capability{Watchable: true, FSType: "btrfs", Magic: magic}
	case zfsSuperMagic:
		return Capability{Watchable: true, FSType: "zfs", Magic: magic}
	case uint64(unix.TMPFS_MAGIC):
		return Capability{Watchable: true, FSType: "tmpfs", Magic: magic}
	case uint64(unix.OVERLAYFS_SUPER_MAGIC):
		return Capability{Watchable: true, FSType: "overlayfs", Magic: magic}
	case uint64(unix.F2FS_SUPER_MAGIC):
		return Capability{Watchable: true, FSType: "f2fs", Magic: magic}
	case uint64(unix.BCACHEFS_SUPER_MAGIC):
		return Capability{Watchable: true, FSType: "bcachefs", Magic: magic}
	case uint64(unix.NFS_SUPER_MAGIC):
		return Capability{Watchable: false, FSType: "nfs", Magic: magic, Reason: "nfs mount detected via statfs"}
	case uint64(unix.CIFS_SUPER_MAGIC):
		return Capability{Watchable: false, FSType: "cifs", Magic: magic, Reason: "cifs/smb mount detected via statfs"}
	case uint64(unix.SMB2_SUPER_MAGIC):
		return Capability{Watchable: false, FSType: "smb2", Magic: magic, Reason: "smb2 mount detected via statfs"}
	case uint64(unix.V9FS_MAGIC):
		return Capability{Watchable: false, FSType: "9p", Magic: magic, Reason: "9p mount detected via statfs"}
	case uint64(unix.CEPH_SUPER_MAGIC):
		return Capability{Watchable: false, FSType: "ceph", Magic: magic, Reason: "ceph mount detected via statfs"}
	case uint64(unix.FUSE_SUPER_MAGIC):
		return Capability{Watchable: false, FSType: "fuse", Magic: magic, Reason: "fuse mount detected via statfs"}
	default:
		return Capability{
			Watchable: false,
			FSType:    "unknown",
			Magic:     magic,
			Reason:    fmt.Sprintf("unknown filesystem magic 0x%x detected via statfs", magic),
		}
	}
}
