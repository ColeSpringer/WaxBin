package fsx

import (
	"path/filepath"
	"testing"
)

// TestSystemFolderNames: the bins, snapshots and volume housekeeping a walk of a library
// passes over, in any case, and none of the names a library holds. None is junk, which a
// prune deletes.
func TestSystemFolderNames(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"#recycle", "#Recycle", "@Recycle", "$RECYCLE.BIN", "$Recycle.Bin", ".Trashes", ".Trash", ".Trash-1000",
		".recycle", ".Recycle.Bin", ".stversions", ".sync", ".dropbox.cache",
		"#snapshot", "@Recently-Snapshot", ".zfs", ".snapshot", ".snapshots",
		"lost+found", "System Volume Information", ".Spotlight-V100", ".fseventsd", ".DocumentRevisions-V100", ".TemporaryItems",
	} {
		if !IsSystemFolder(name) || !PassedOver(name) || IsJunk(name) {
			t.Errorf("%q: system %v, passed over %v, junk %v; want a system folder a prune never deletes", name, IsSystemFolder(name), PassedOver(name), IsJunk(name))
		}
	}
	for _, name := range []string{"Recycle", "recycle bin", "Snapshots of Spring", ".Trash-", ".Trash-me", "Trash", "found", "Album"} {
		if IsSystemFolder(name) || PassedOver(name) {
			t.Errorf("%q: system %v, passed over %v; want a library's own folder", name, IsSystemFolder(name), PassedOver(name))
		}
	}
	for _, name := range []string{"@eaDir", ".AppleDouble", "._01.mp3"} {
		if !PassedOver(name) {
			t.Errorf("PassedOver(%q) = false; junk is passed over too", name)
		}
	}
}

// TestPruneKeepsAFolderHoldingABin: a folder whose only entry is a NAS's recycle bin is
// not emptied, and the bin is left as it is.
func TestPruneKeepsAFolderHoldingABin(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	share := filepath.Join(root, "Share")
	bin := filepath.Join(share, "#recycle", "Album", "01.flac")
	writeFile(t, bin, "audio")
	rep, err := PruneDirs(share, pruneOpts(root, nil))
	if err != nil || len(removedDirs(rep)) != 0 || !exists(bin) {
		t.Fatalf("Removed = %v (err %v), bin kept %v; want the folder and its bin left", removedDirs(rep), err, exists(bin))
	}
}
