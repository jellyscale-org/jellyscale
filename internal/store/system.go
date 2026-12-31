package store

import (
	"slices"
	"strings"
)

// systemFolders are what a NAS or an operating system keeps for itself: recycle
// bins, snapshots and its own metadata. Only a name a system creates belongs
// here, never one a person might give a film's folder. Any name that starts
// ".Trash" is one too.
var systemFolders = []string{
	"#recycle", "#snapshot", "@eaDir", // Synology.
	"@Recycle", "@Recently-Snapshot", ".@__thumb", // QNAP.
	".recycle", ".zfs", // Samba and ZFS, as TrueNAS has them.
	"$RECYCLE.BIN", "System Volume Information", // Windows.
	"lost+found", // Linux.
}

// InSystemFolder says whether key, a path below a location's root, names such a
// folder or anything in one, in any letter case. No listing has them.
func InSystemFolder(key string) bool {
	for name := range strings.SplitSeq(key, "/") {
		if strings.HasPrefix(strings.ToLower(name), ".trash") ||
			slices.ContainsFunc(systemFolders, func(system string) bool { return strings.EqualFold(name, system) }) {
			return true
		}
	}
	return false
}
