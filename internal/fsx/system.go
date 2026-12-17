package fsx

import (
	"path/filepath"
	"slices"
	"strings"
)

// systemFolders are the folders a system or a sync tool keeps in a volume or a share,
// whose files are not the library's: recycle bins (Synology, QNAP, Windows, macOS, a
// Linux desktop, Samba's vfs_recycle, Unraid) and the deleted and replaced files of
// Syncthing, Resilio Sync and Dropbox, snapshots that hold the library again (Synology,
// QNAP, ZFS, NetApp and the like, snapper), and volume housekeeping a user cannot read.
var systemFolders = []string{
	"#recycle", "@recycle", "$recycle.bin", ".trashes", ".trash", ".recycle", ".recycle.bin",
	".stversions", ".sync", ".dropbox.cache",
	"#snapshot", "@recently-snapshot", ".zfs", ".snapshot", ".snapshots",
	"lost+found", "system volume information", ".spotlight-v100", ".fseventsd", ".documentrevisions-v100", ".temporaryitems",
}

// IsSystemFolder reports whether path names a folder of systemFolders, or a Linux
// desktop's bin for one user on a volume (.Trash-1000).
func IsSystemFolder(path string) bool {
	name := strings.ToLower(filepath.Base(path))
	if uid, ok := strings.CutPrefix(name, ".trash-"); ok && uid != "" && strings.Trim(uid, "0123456789") == "" {
		return true
	}
	return slices.Contains(systemFolders, name)
}

// PassedOver reports whether path names a folder a walk of a library passes over: litter
// (IsJunk) or a system's folder (IsSystemFolder). A prune deletes only the first.
func PassedOver(path string) bool { return IsJunk(path) || IsSystemFolder(path) }
