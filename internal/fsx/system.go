package fsx

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// SystemFolders are the folders a system or a sync tool keeps in a volume or a share,
// whose files are not the library's, in lower case: recycle bins (Synology, QNAP, Windows,
// macOS, a Linux desktop, Samba's vfs_recycle, Unraid) and the deleted and replaced files of
// Syncthing, Resilio Sync and Dropbox, snapshots that hold the library again (Synology,
// QNAP, ZFS, NetApp and the like, snapper), and volume housekeeping a user cannot read.
var SystemFolders = []string{
	"#recycle", "@recycle", "$recycle.bin", ".trashes", ".trash", ".recycle", ".recycle.bin",
	".stversions", ".sync", ".dropbox.cache",
	"#snapshot", "@recently-snapshot", ".zfs", ".snapshot", ".snapshots",
	"lost+found", "system volume information", ".spotlight-v100", ".fseventsd", ".documentrevisions-v100", ".temporaryitems",
}

// SystemFolderPatterns match the lower-case names of more: a Linux desktop's bin for one
// user on a volume (.Trash-1000). Each keeps to the syntax Go, Dart and JavaScript share,
// since scan.WalkRules hands them to a host's client.
var SystemFolderPatterns = []string{`^\.trash-[0-9]+$`}

var systemFolderPatterns = func() []*regexp.Regexp {
	res := make([]*regexp.Regexp, len(SystemFolderPatterns))
	for i, p := range SystemFolderPatterns {
		res[i] = regexp.MustCompile(p)
	}
	return res
}()

// IsSystemFolder reports whether path names a folder of SystemFolders or
// SystemFolderPatterns.
func IsSystemFolder(path string) bool {
	name := strings.ToLower(filepath.Base(path))
	return slices.Contains(SystemFolders, name) ||
		slices.ContainsFunc(systemFolderPatterns, func(re *regexp.Regexp) bool { return re.MatchString(name) })
}

// PassedOver reports whether path names a folder a walk of a library passes over: litter
// (IsJunk) or a system's folder (IsSystemFolder). A prune deletes only the first.
func PassedOver(path string) bool { return IsJunk(path) || IsSystemFolder(path) }
