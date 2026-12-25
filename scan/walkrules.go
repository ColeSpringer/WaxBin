package scan

import (
	"slices"

	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/model"
)

// WalkRuleSet is what a scan passes over, by name, as data for a host that shows folders
// where it cannot call PassedOver. A name is compared in lower case, as each here is spelled.
type WalkRuleSet struct {
	// Litter names the files and folders a system leaves among media, and LitterPrefixes
	// what the names of more of them start with.
	Litter         []string `json:"litter"`
	LitterPrefixes []string `json:"litterPrefixes"`
	// Folders names the folders a system or a sync tool keeps, whose files are not the
	// library's (recycle bins, snapshots, housekeeping), and each of FolderPatterns is a
	// regular expression matching the names of more, in the syntax Go, Dart and JavaScript
	// share.
	Folders        []string `json:"folders"`
	FolderPatterns []string `json:"folderPatterns"`
	// Trash names the folder under a library's root that holds what was deleted from it.
	Trash string `json:"trash"`
}

// WalkRules returns what every scan passes over; PassedOver is the same rule asked of a name.
func WalkRules() WalkRuleSet {
	return WalkRuleSet{
		Litter:         slices.Clone(fsx.JunkNames),
		LitterPrefixes: slices.Clone(fsx.JunkPrefixes),
		Folders:        slices.Clone(fsx.SystemFolders),
		FolderPatterns: slices.Clone(fsx.SystemFolderPatterns),
		Trash:          model.TrashDirName,
	}
}

// PassedOver reports whether a scan passes over an entry named name: with dir, a folder it
// does not walk (the library trash, litter, or one a system keeps), and otherwise a file that
// is litter whatever audio its name claims.
func PassedOver(name string, dir bool) bool {
	if dir {
		return model.IsTrashName(name) || fsx.PassedOver(name)
	}
	return fsx.IsJunk(name)
}
