//go:build !linux

package watch

// ProbeFS reports local filesystem watching as unsupported on non-Linux hosts.
func ProbeFS(string) Capability {
	return Capability{
		Watchable: false,
		FSType:    "unsupported",
		Reason:    "local filesystem watching requires Linux",
	}
}

// ClassifyFSMagic maps a Linux statfs(2) f_type value on non-Linux builds for
// shared logic and tests.
func ClassifyFSMagic(magic uint64) Capability {
	switch magic {
	case 0xef53:
		return Capability{Watchable: true, FSType: "ext4", Magic: magic}
	case 0x58465342:
		return Capability{Watchable: true, FSType: "xfs", Magic: magic}
	case 0x9123683e:
		return Capability{Watchable: true, FSType: "btrfs", Magic: magic}
	case 0x2fc12fc1:
		return Capability{Watchable: true, FSType: "zfs", Magic: magic}
	case 0x1021994:
		return Capability{Watchable: true, FSType: "tmpfs", Magic: magic}
	case 0x794c7630:
		return Capability{Watchable: true, FSType: "overlayfs", Magic: magic}
	case 0xf2f52010:
		return Capability{Watchable: true, FSType: "f2fs", Magic: magic}
	case 0xca451a4e:
		return Capability{Watchable: true, FSType: "bcachefs", Magic: magic}
	case 0x6969:
		return Capability{Watchable: false, FSType: "nfs", Magic: magic, Reason: "nfs mount detected via statfs"}
	case 0xff534d42:
		return Capability{Watchable: false, FSType: "cifs", Magic: magic, Reason: "cifs/smb mount detected via statfs"}
	case 0xfe534d42:
		return Capability{Watchable: false, FSType: "smb2", Magic: magic, Reason: "smb2 mount detected via statfs"}
	case 0x1021997:
		return Capability{Watchable: false, FSType: "9p", Magic: magic, Reason: "9p mount detected via statfs"}
	case 0xc36400:
		return Capability{Watchable: false, FSType: "ceph", Magic: magic, Reason: "ceph mount detected via statfs"}
	case 0x65735546:
		return Capability{Watchable: false, FSType: "fuse", Magic: magic, Reason: "fuse mount detected via statfs"}
	default:
		return Capability{Watchable: false, FSType: "unknown", Magic: magic, Reason: "unknown filesystem magic detected via statfs"}
	}
}
