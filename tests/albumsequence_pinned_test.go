package tests

import "testing"

// Sequences that once ended in a catalog a read of the files changed.

const (
	rel00, grp00 = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f00", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e00"
	rel01, grp01 = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e01"
	rel02, grp02 = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e02"
	rel7aa       = "7aa27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f"
	grp7aa       = "7aa27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e"
)

// TestAlbumSequenceRenamedOverItsMergedSongs: The songs merged into an album, which its release group's id in their files holds there, stay
// when the album is renamed, and a rename of its artist afterwards is not refused.
func TestAlbumSequenceRenamedOverItsMergedSongs(t *testing.T) {
	t.Parallel()
	all := []string{"f0-0", "f0-1", "f0-2", "f1-0", "f1-1"}
	runSequence(t, "by-artist", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"The X"}, Album: "Hits", Release: rel00, Group: grp00},
		{Folder: "f0", Title: "f0-1", Artists: []string{"The X"}, Album: "Hits", Release: rel00, Group: grp00},
		{Folder: "f0", Title: "f0-2", Artists: []string{"The X"}, Album: "Hits", Release: rel00, Group: grp00},
		{Folder: "f1", Title: "f1-0", Artists: []string{"X feat. X"}, AlbumArtist: "X", Album: "One", Release: rel01},
		{Folder: "f1", Title: "f1-1", Artists: []string{"X"}, AlbumArtist: "X", Album: "One", Release: rel01},
		{Folder: "f2", Title: "f2-0", Artists: []string{"AC/DC"}, Album: "One", Release: rel02, Group: grp02},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f1-1", "f0-1"}},
		{Kind: "tag", Songs: all},
		{Kind: "organize", Songs: []string{"f0-2"}},
		{Kind: "album id", Songs: []string{"f1-1"}},
		{Kind: "group id", Songs: []string{"f0-1"}, Group: grp7aa + "01"},
		{Kind: "rename folder", Songs: []string{"f1-0"}, Value: "f1 h5"},
		{Kind: "album id", Songs: []string{"f2-0"}},
		{Kind: "edit", Songs: []string{"f0-0"}, Field: "album_artist", Value: "Tyler, The Creator, The X"},
		{Kind: "edit", Songs: all, Field: "album_artist", Value: "X"},
		{Kind: "rename album", Songs: []string{"f0-1"}, Value: "One"},
		{Kind: "rename artist", Field: "X", Value: "The X"},
		{Kind: "group id", Songs: []string{"f0-0"}, Group: grp7aa + "01"},
	})
}

// TestAlbumSequenceRetitledOverItsGroup: An album whose files name its group is retitled by hand, and one of them read alone afterwards.
func TestAlbumSequenceRetitledOverItsGroup(t *testing.T) {
	t.Parallel()
	const fresh = "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f"
	runSequence(t, "by-artist", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"Tyler, The Creator"}, AlbumArtists: []string{"Tyler, The Creator", "X"}, Album: "Two"},
		{Folder: "f1", Title: "f1-0", Artists: []string{"Tyler, The Creator"}, Album: "Two", Release: rel01},
		{Folder: "f1", Title: "f1-1", Artists: []string{"Tyler, The Creator"}, Album: "Two", Release: rel01},
		{Folder: "f1", Title: "f1-2", Artists: []string{"X"}, Album: "Two", Release: rel01},
		{Folder: "f2", Title: "f2-0", Artists: []string{"Beta"}, AlbumArtist: "Beta", Album: "Two"},
		{Folder: "f2", Title: "f2-1", Artists: []string{"Beta"}, AlbumArtist: "Beta", Album: "Two"},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f1-2", "f2-1"}},
		{Kind: "group id", Songs: []string{"f2-0"}, Group: grp02},
		{Kind: "album id", Songs: []string{"f2-0"}, Release: rel02},
		{Kind: "rename album", Songs: []string{"f1-1"}, Value: "New"},
		{Kind: "tag", Songs: []string{"f0-0"}, Release: fresh + "0003", Group: "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f0e03"},
		{Kind: "tag", Songs: []string{"f1-0", "f1-1", "f1-2", "f2-0", "f2-1"}},
		{Kind: "tag", Songs: []string{"f0-0"}, Release: fresh + "0005"},
		{Kind: "group id", Songs: []string{"f2-1"}, Group: grp7aa + "01"},
		{Kind: "rename artist", Field: "Tyler, The Creator", Value: "gamma"},
		{Kind: "retag", Songs: []string{"f0-0"}, Value: "Hits"},
		{Kind: "group id", Songs: []string{"f0-0"}},
		{Kind: "album id", Songs: []string{"f0-0"}},
		{Kind: "edit", Songs: []string{"f1-0", "f1-1"}, Field: "album_artist", Value: "Alpha"},
		{Kind: "retag", Songs: []string{"f2-0", "f2-1"}, Value: "Hits"},
	})
}

// TestAlbumSequenceAnotherAlbumsFold: Another album comes to answer, by a fold, to the key a song's release group once made.
func TestAlbumSequenceAnotherAlbumsFold(t *testing.T) {
	t.Parallel()
	runSequence(t, "waxbin-native", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"The X"}, Album: "One", Release: rel00, Group: grp00},
		{Folder: "f0", Title: "f0-1", Artists: []string{"The X"}, Album: "One"},
		{Folder: "f1", Title: "f1-0", Artists: []string{"The X"}, AlbumArtist: "The X", Album: "One"},
		{Folder: "f2", Title: "f2-0", Artists: []string{"Beta"}, AlbumArtist: "Beta", Album: "One"},
		{Folder: "f2", Title: "f2-1", Artists: []string{"X"}, AlbumArtist: "Beta", Album: "One"},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f0-0", "f2-1"}},
		{Kind: "group id", Songs: []string{"f0-1"}, Group: grp7aa + "03"},
		{Kind: "organize"},
		{Kind: "edit", Songs: []string{"f0-1"}, Field: "artist", Value: "X, AC/DC"},
		{Kind: "retag", Songs: []string{"f1-0"}, Value: "New"},
		{Kind: "organize"},
		{Kind: "rename artist", Field: "Beta", Value: "X"},
		{Kind: "retag", Songs: []string{"f0-1"}, Value: "Two"},
		{Kind: "group id", Songs: []string{"f2-1"}},
		{Kind: "organize", Songs: []string{"f0-0"}},
		{Kind: "album id", Songs: []string{"f0-0"}},
	})
}

// TestAlbumSequenceRetitledTwice: A folder whose files name their group is retitled by hand twice, and organized.
func TestAlbumSequenceRetitledTwice(t *testing.T) {
	t.Parallel()
	runSequence(t, "waxbin-native", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"Alpha"}, AlbumArtist: "Alpha", Album: "Two"},
		{Folder: "f0", Title: "f0-1", Artists: []string{"AC/DC"}, AlbumArtist: "Alpha", Album: "Two"},
		{Folder: "f0", Title: "f0-2", Artists: []string{"Alpha"}, AlbumArtist: "Alpha", Album: "Two"},
		{Folder: "f1", Title: "f1-0", Artists: []string{"The X"}, AlbumArtist: "The X", AlbumArtists: []string{"The X", "AC/DC"}, Album: "One"},
		{Folder: "f2", Title: "f2-0", Artists: []string{"The X"}, Album: "Hits", Release: rel02, Group: grp02},
		{Folder: "f2", Title: "f2-1", Artists: []string{"The X"}, Album: "Hits"},
	}, []seqStep{
		{Kind: "rename folder", Songs: []string{"f0-1"}, Value: "f0 h1"},
		{Kind: "album id", Songs: []string{"f2-1"}},
		{Kind: "group id", Songs: []string{"f1-0"}, Group: grp01},
		{Kind: "group id", Songs: []string{"f0-2"}, Group: grp7aa + "02"},
		{Kind: "retag", Songs: []string{"f0-0", "f0-1", "f0-2"}, Value: "Two"},
		{Kind: "retag", Songs: []string{"f0-0", "f0-1", "f0-2"}, Value: "One"},
		{Kind: "organize"},
		{Kind: "album id", Songs: []string{"f1-0"}, Release: rel7aa + "03"},
		{Kind: "album id", Songs: []string{"f0-1"}, Release: rel02},
		{Kind: "album id", Songs: []string{"f2-1"}, Release: rel01},
	})
}

// TestAlbumSequenceRetitledBesideARelease: A folder with one file that names a release is retitled by hand, once its group has an id.
func TestAlbumSequenceRetitledBesideARelease(t *testing.T) {
	t.Parallel()
	runSequence(t, "by-artist", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"AC/DC"}, AlbumArtist: "Alpha", Album: "One"},
		{Folder: "f1", Title: "f1-0", Artists: []string{"AC/DC", "X"}, Album: "Two", Release: rel01},
		{Folder: "f1", Title: "f1-1", Artists: []string{"Beta"}, Album: "Two"},
		{Folder: "f1", Title: "f1-2", Artists: []string{"Beta"}, Album: "Two"},
		{Folder: "f2", Title: "f2-0", Artists: []string{"AC/DC"}, AlbumArtist: "AC/DC", Album: "Two"},
	}, []seqStep{
		{Kind: "rename folder", Songs: []string{"f1-1"}, Value: "f1 h2"},
		{Kind: "rename folder", Songs: []string{"f1-1"}, Value: "f1 h2 h3"},
		{Kind: "retag", Songs: []string{"f2-0"}, Value: "New"},
		{Kind: "rename artist", Field: "Alpha", Value: "Tyler, The Creator"},
		{Kind: "group id", Songs: []string{"f1-1"}, Group: grp01},
		{Kind: "edit", Songs: []string{"f1-0"}, Field: "album_artist", Value: "AC/DC"},
		{Kind: "group id", Songs: []string{"f0-0"}, Group: grp01},
		{Kind: "retag", Songs: []string{"f1-0", "f1-1", "f1-2"}, Value: "One"},
		{Kind: "album id", Songs: []string{"f1-0"}},
	})
}

// TestAlbumSequenceFolderOfMixedFiles: a folder renamed by hand holds songs of an album that has a
// release id, one naming it in its file and one not.
func TestAlbumSequenceFolderOfMixedFiles(t *testing.T) {
	t.Parallel()
	aas := []string{"AC/DC", "The X"}
	runSequence(t, "by-artist", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"AC/DC"}, AlbumArtist: "AC/DC", AlbumArtists: aas, Album: "Two"},
		{Folder: "f0", Title: "f0-1", Artists: []string{"AC/DC"}, AlbumArtist: "AC/DC", AlbumArtists: aas, Album: "Two"},
		{Folder: "f0", Title: "f0-2", Artists: []string{"AC/DC"}, AlbumArtist: "AC/DC", AlbumArtists: aas, Album: "Two"},
		{Folder: "f1", Title: "f1-0", Artists: []string{"AC/DC"}, AlbumArtist: "AC/DC", AlbumArtists: aas, Album: "Two", Release: rel00},
		{Folder: "f1", Title: "f1-1", Artists: []string{"Beta"}, AlbumArtist: "AC/DC", AlbumArtists: aas, Album: "Two", Release: rel00},
		{Folder: "f2", Title: "f2-0", Artists: []string{"AC/DC"}, AlbumArtist: "AC/DC", AlbumArtists: aas, Album: "Two"},
	}, []seqStep{
		{Kind: "group id", Songs: []string{"f1-1"}},
		{Kind: "album id", Songs: []string{"f2-0"}, Release: rel00},
		{Kind: "album id", Songs: []string{"f2-0"}, Release: rel7aa + "01"},
		{Kind: "edit", Songs: []string{"f0-0", "f0-1", "f0-2"}, Field: "album_artist", Value: "Alpha, The X"},
		{Kind: "organize", Songs: []string{"f2-0"}},
		{Kind: "group id", Songs: []string{"f1-0"}},
		{Kind: "organize"},
		{Kind: "album id", Songs: []string{"f1-0"}},
		{Kind: "album id", Songs: []string{"f0-0"}, Release: rel7aa + "00"},
		{Kind: "rename folder", Songs: []string{"f2-0"}, Value: "Two h13"},
	})
}

// TestAlbumSequenceMergedSongsNameTheOldRelease: an album follows its own song to another release,
// and the songs merged into it go on naming the one it had.
func TestAlbumSequenceMergedSongsNameTheOldRelease(t *testing.T) {
	t.Parallel()
	runSequence(t, "by-artist", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"Alpha"}, AlbumArtist: "Beta", AlbumArtists: []string{"Beta", "The X"}, Album: "Hits", Release: rel00, Group: grp00},
		{Folder: "f0", Title: "f0-1", Artists: []string{"Beta"}, AlbumArtist: "Beta", AlbumArtists: []string{"Beta", "The X"}, Album: "Hits", Release: rel00, Group: grp00},
		{Folder: "f1", Title: "f1-0", Artists: []string{"AC/DC", "AC/DC"}, AlbumArtist: "Tyler, The Creator", Album: "One"},
		{Folder: "f1", Title: "f1-1", Artists: []string{"Tyler, The Creator"}, AlbumArtist: "Tyler, The Creator", Album: "One"},
		{Folder: "f2", Title: "f2-0", Artists: []string{"AC/DC"}, AlbumArtist: "AC/DC", Album: "Hits"},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f1-0", "f2-0"}},
		{Kind: "organize", Songs: []string{"f0-1"}},
		{Kind: "organize", Songs: []string{"f0-0"}},
		{Kind: "edit", Songs: []string{"f0-0", "f0-1"}, Field: "album_artist", Value: "Beta, Tyler, The Creator"},
		{Kind: "album id", Songs: []string{"f1-1"}, Release: rel01},
		{Kind: "resend", Songs: []string{"f0-1"}},
		{Kind: "group id", Songs: []string{"f2-0"}, Group: grp7aa + "02"},
		{Kind: "album id", Songs: []string{"f2-0"}, Release: rel7aa + "02"},
		{Kind: "tag", Songs: []string{"f2-0"}, Release: rel00},
		{Kind: "retag", Songs: []string{"f1-1"}, Value: "Two"},
	})
}

// TestAlbumSequenceRestoredUnderAnOldRelease: a song is in the trash while another program gives the
// rest of its album another release and then none. It comes back naming the first, and is the
// album's however often it is read.
func TestAlbumSequenceRestoredUnderAnOldRelease(t *testing.T) {
	t.Parallel()
	const fresh = "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f"
	runSequence(t, "waxbin-native", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"The X"}, AlbumArtist: "The X", Album: "One"},
		{Folder: "f1", Title: "f1-0", Artists: []string{"The X"}, AlbumArtist: "The X", Album: "One"},
	}, []seqStep{
		{Kind: "organize"},
		{Kind: "tag", Songs: []string{"f0-0", "f1-0"}, Release: fresh + "0024", Group: "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f0e24"},
		{Kind: "trash", Songs: []string{"f1-0"}},
		{Kind: "tag", Songs: []string{"f0-0"}, Release: fresh + "0042"},
		{Kind: "tag", Songs: []string{"f0-0"}},
		{Kind: "restore", Songs: []string{"f1-0"}},
	})
}

// TestAlbumSequenceEditedWhileLockedAsNoRelease: an album's release id is taken away, which locks it
// so. Another program gives one of its songs a release, and the artist of them all is edited
// before that is taken off the file.
func TestAlbumSequenceEditedWhileLockedAsNoRelease(t *testing.T) {
	t.Parallel()
	runSequence(t, "waxbin-native", true, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"Tyler, The Creator"}, Album: "Two", Release: rel00, Group: grp00},
		{Folder: "f0", Title: "f0-1", Artists: []string{"Beta feat. The X"}, Album: "Two", Release: rel00, Group: grp00},
		{Folder: "f2", Title: "f2-0", Artists: []string{"Beta"}, AlbumArtist: "AC/DC", Album: "Hits"},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f2-0", "f0-1"}},
		{Kind: "album id", Songs: []string{"f2-0"}},
		{Kind: "organize"},
		{Kind: "tag", Songs: []string{"f0-0"}, Release: "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f0036", Group: "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f0e36"},
		{Kind: "edit", Songs: []string{"f0-0", "f0-1", "f2-0"}, Field: "artist", Value: "The X"},
	})
}

// TestAlbumSequenceRetitledOffALockedAlbum: a song merged into an album names a release of its own,
// and the album's is taken away, which locks it so. The song is then given another title, which
// takes it off the album and the release off its file.
func TestAlbumSequenceRetitledOffALockedAlbum(t *testing.T) {
	t.Parallel()
	runSequence(t, "waxbin-native", true, []seqFile{
		{Folder: "f1", Title: "f1-0", Artists: []string{"Tyler, The Creator"}, AlbumArtist: "Tyler, The Creator", Album: "Two", Release: rel01},
		{Folder: "f2", Title: "f2-0", Artists: []string{"X"}, Album: "Two", Release: rel02, Group: grp02},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f1-0", "f2-0"}},
		{Kind: "album id", Songs: []string{"f1-0"}},
		{Kind: "edit", Songs: []string{"f1-0"}, Field: "album", Value: "One"},
	})
}

// TestAlbumSequenceGroupLockedAsNone: a release group's id is taken away, which locks it so, and
// then that of an album of it. The files name another group, which is what finds one of the songs,
// and that one is organized.
func TestAlbumSequenceGroupLockedAsNone(t *testing.T) {
	t.Parallel()
	const fresh, group = "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f0050", "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f0e50"
	runSequence(t, "waxbin-native", true, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"Beta"}, AlbumArtist: "Alpha", Album: "One", Release: rel00},
		{Folder: "f2", Title: "f2-0", Artists: []string{"Tyler, The Creator"}, AlbumArtist: "Tyler, The Creator", Album: "One", Release: rel00},
	}, []seqStep{
		{Kind: "group id", Songs: []string{"f0-0"}},
		{Kind: "tag", Songs: []string{"f0-0", "f2-0"}, Release: fresh, Group: group},
		{Kind: "album id", Songs: []string{"f0-0"}},
		{Kind: "organize", Songs: []string{"f2-0"}},
	})
}

// TestAlbumSequenceOwnSongNamesAGroup: the song an album is keyed by names a release group too, which
// leads to the album by a fold. Another program then gives every file one release, and the album
// has it at that scan.
func TestAlbumSequenceOwnSongNamesAGroup(t *testing.T) {
	t.Parallel()
	all := []string{"f0-0", "f1-0", "f1-1", "f2-0"}
	runSequence(t, "waxbin-native", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"The X"}, Album: "Two", Group: grp00},
		{Folder: "f1", Title: "f1-0", Artists: []string{"The X"}, Album: "Two", Release: rel00},
		{Folder: "f1", Title: "f1-1", Artists: []string{"Beta", "AC/DC"}, Album: "Two", Release: rel00},
		{Folder: "f2", Title: "f2-0", Artists: []string{"X"}, Album: "One"},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f2-0", "f1-1"}},
		{Kind: "edit", Songs: []string{"f0-0"}, Field: "album_artist", Value: "X"},
		{Kind: "merge album", Songs: []string{"f0-0", "f1-0"}},
		{Kind: "organize", Songs: []string{"f0-0"}},
		{Kind: "rename album", Songs: []string{"f1-1"}, Value: "Hits"},
		{Kind: "album id", Songs: []string{"f1-0"}, Release: rel7aa + "01"},
		{Kind: "edit", Songs: []string{"f1-0"}, Field: "album_artist", Value: "AC/DC & The X"},
		{Kind: "album id", Songs: []string{"f2-0"}},
		{Kind: "tag", Songs: all, Release: "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f005d"},
	})
}

// TestAlbumSequenceSavedUnchangedOnALockedAlbum: another program gave the files of a locked album
// another release. A song of it is saved with nothing changed, which takes that release off its
// file. The song has the names of the album beside it and stays on its own.
func TestAlbumSequenceSavedUnchangedOnALockedAlbum(t *testing.T) {
	t.Parallel()
	runSequence(t, "by-artist", true, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"Tyler, The Creator"}, Album: "One", Release: rel00, Group: grp00},
		{Folder: "f0", Title: "f0-1", Artists: []string{"Tyler, The Creator"}, Album: "One"},
		{Folder: "f1", Title: "f1-0", Artists: []string{"AC/DC"}, AlbumArtist: "AC/DC", Album: "One", Release: rel01},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f0-0", "f1-0"}},
		{Kind: "album id", Songs: []string{"f1-0"}, Release: rel01},
		{Kind: "tag", Songs: []string{"f0-0", "f1-0"}, Release: "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f0020"},
		{Kind: "resend", Songs: []string{"f0-0"}},
	})
}

// TestAlbumSequenceFolderOfAnAlbumLockedAsNone: an album locked as no release has a song on it by the
// release its file names, which a merge left leading there. The folder of the album's own song is
// renamed by hand, and the album goes with it.
func TestAlbumSequenceFolderOfAnAlbumLockedAsNone(t *testing.T) {
	t.Parallel()
	runSequence(t, "waxbin-native", true, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"Beta"}, Album: "Hits"},
		{Folder: "f1", Title: "f1-0", Artists: []string{"X"}, Album: "One", Release: rel01},
		{Folder: "f2", Title: "f2-0", Artists: []string{"AC/DC"}, Album: "Hits"},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f1-0", "f0-0"}},
		{Kind: "album id", Songs: []string{"f0-0"}},
		{Kind: "tag", Songs: []string{"f2-0"}, Release: rel01},
		{Kind: "rename folder", Songs: []string{"f0-0"}, Value: "f0 h1"},
	})
}

// TestAlbumSequenceFoundThroughAForgottenFold: the songs of a merged album are found by the
// group their files name, in the folder that a fold of another group's id says is the album's. A
// group id set by hand is written to them all, and that fold goes. They stay.
func TestAlbumSequenceFoundThroughAForgottenFold(t *testing.T) {
	t.Parallel()
	runSequence(t, "by-artist", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"The X", "X"}, Album: "Hits", Release: rel00, Group: grp00},
		{Folder: "f0", Title: "f0-1", Artists: []string{"Alpha"}, Album: "Hits", Release: rel00, Group: grp00},
		{Folder: "f0", Title: "f0-2", Artists: []string{"Alpha"}, Album: "Hits", Release: rel00, Group: grp00},
		{Folder: "f1", Title: "f1-0", Artists: []string{"X"}, AlbumArtist: "X", AlbumArtists: []string{"X", "AC/DC"}, Album: "One"},
		{Folder: "f1", Title: "f1-1", Artists: []string{"X"}, AlbumArtist: "X", AlbumArtists: []string{"X", "AC/DC"}, Album: "One"},
		{Folder: "f1", Title: "f1-2", Artists: []string{"X"}, AlbumArtist: "X", AlbumArtists: []string{"X", "AC/DC"}, Album: "One"},
		{Folder: "f2", Title: "f2-0", Artists: []string{"Alpha"}, AlbumArtist: "Alpha", Album: "Hits", Release: rel02, Group: grp02},
		{Folder: "f2", Title: "f2-1", Artists: []string{"Alpha"}, AlbumArtist: "Alpha", Album: "Hits", Release: rel02, Group: grp02},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f2-0", "f1-0"}},
		{Kind: "album id", Songs: []string{"f1-1"}},
		{Kind: "organize"},
		{Kind: "merge artist", Field: "X", Value: "AC/DC"},
		{Kind: "group id", Songs: []string{"f2-0"}, Group: grp7aa + "01"},
	})
}

// TestAlbumSequenceSplitByItsArtists: the files of a merged album lose their ids, and their names
// make two albums. The release group changes hands on the way, and every artist's count is right.
func TestAlbumSequenceSplitByItsArtists(t *testing.T) {
	t.Parallel()
	runSequence(t, "by-artist", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"Alpha"}, AlbumArtist: "Alpha", AlbumArtists: []string{"Alpha", "The X"}, Album: "One"},
		{Folder: "f0", Title: "f0-1", Artists: []string{"Beta"}, AlbumArtist: "Alpha", AlbumArtists: []string{"Alpha", "The X"}, Album: "One"},
		{Folder: "f1", Title: "f1-0", Artists: []string{"Tyler, The Creator"}, AlbumArtist: "Tyler, The Creator", AlbumArtists: []string{"Tyler, The Creator", "X"}, Album: "One", Release: rel01},
		{Folder: "f1", Title: "f1-1", Artists: []string{"Tyler, The Creator"}, AlbumArtist: "Tyler, The Creator", AlbumArtists: []string{"Tyler, The Creator", "X"}, Album: "One"},
		{Folder: "f1", Title: "f1-2", Artists: []string{"Tyler, The Creator"}, AlbumArtist: "Tyler, The Creator", AlbumArtists: []string{"Tyler, The Creator", "X"}, Album: "One"},
		{Folder: "f2", Title: "f2-0", Artists: []string{"Tyler, The Creator"}, Album: "Hits", Release: rel02, Group: grp02},
		{Folder: "f2", Title: "f2-1", Artists: []string{"Tyler, The Creator"}, Album: "Hits", Release: rel02, Group: grp02},
		{Folder: "f2", Title: "f2-2", Artists: []string{"AC/DC"}, Album: "Hits", Release: rel02, Group: grp02},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f0-0", "f2-2"}},
		{Kind: "edit", Songs: []string{"f2-1"}, Field: "album", Value: "New"},
		{Kind: "tag", Songs: []string{"f1-1", "f1-2"}, Release: "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f0029", Group: "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f0e29"},
		{Kind: "rename folder", Songs: []string{"f1-0"}, Value: "f1 h1"},
		{Kind: "tag", Songs: []string{"f1-2"}},
		{Kind: "edit", Songs: []string{"f1-1"}, Field: "album_artist", Value: "AC/DC, X"},
		{Kind: "trash", Songs: []string{"f1-2"}},
		{Kind: "tag", Songs: []string{"f0-0", "f0-1", "f2-0", "f2-2"}},
	})
}

// TestAlbumSequenceMergedFoldOutlivesTheIDs: the files of an album merged by its group's id come
// to name a release. The fold the merge wrote stays, whichever folder is read first.
func TestAlbumSequenceMergedFoldOutlivesTheIDs(t *testing.T) {
	t.Parallel()
	runSequence(t, "waxbin-native", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"Alpha"}, Album: "One", Group: grp00},
		{Folder: "f0", Title: "f0-1", Artists: []string{"Alpha"}, Album: "One", Group: grp00},
		{Folder: "f0", Title: "f0-2", Artists: []string{"Alpha"}, Album: "One", Group: grp00},
		{Folder: "f1", Title: "f1-0", Artists: []string{"Tyler, The Creator"}, AlbumArtist: "Tyler, The Creator", Album: "Two"},
		{Folder: "f1", Title: "f1-1", Artists: []string{"Tyler, The Creator"}, AlbumArtist: "Tyler, The Creator", Album: "Two"},
		{Folder: "f2", Title: "f2-0", Artists: []string{"The X"}, AlbumArtist: "Beta", Album: "One", Group: grp02},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f0-0", "f1-1"}},
		{Kind: "organize", Songs: []string{"f1-1"}},
		{Kind: "group id", Songs: []string{"f0-0"}},
		{Kind: "tag", Songs: []string{"f1-0"}, Release: rel00, Group: grp00},
		{Kind: "tag", Songs: []string{"f0-0", "f0-1", "f0-2", "f1-0", "f1-1"}, Release: rel02},
	})
}

// TestAlbumSequenceOrganizedOutOfItsMergedFolders: an album merged from two is given a release and
// organized, so that it answers for none of the folders it was merged from. Its release group has
// the artist most of its songs name from then on, not the one the merge kept.
func TestAlbumSequenceOrganizedOutOfItsMergedFolders(t *testing.T) {
	t.Parallel()
	runSequence(t, "by-artist", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"Alpha feat. The X"}, Album: "Two", Group: grp00},
		{Folder: "f1", Title: "f1-0", Artists: []string{"Alpha", "Tyler, The Creator"}, AlbumArtist: "Tyler, The Creator", Album: "Two", Release: rel01},
		{Folder: "f1", Title: "f1-1", Artists: []string{"Tyler, The Creator"}, AlbumArtist: "Tyler, The Creator", Album: "Two", Release: rel01},
		{Folder: "f2", Title: "f2-0", Artists: []string{"Tyler, The Creator"}, Album: "Hits", Group: grp00},
		{Folder: "f2", Title: "f2-1", Artists: []string{"Tyler, The Creator"}, Album: "Hits", Group: grp00},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f2-0", "f0-0"}},
		{Kind: "tag", Songs: []string{"f0-0", "f2-0", "f2-1"}, Release: rel02, Group: grp02},
		{Kind: "tag", Songs: []string{"f0-0", "f2-0", "f2-1"}, Release: "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f002e", Group: "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f0e2e"},
		{Kind: "organize"},
	})
}

// TestAlbumSequenceMovedUnderALockWithAStripOwed: a song a locked id keeps on its album, its file
// owing the strip of another, is in a folder that is renamed by hand. The album answers for no names
// there that a read of the file would not have it answer for.
func TestAlbumSequenceMovedUnderALockWithAStripOwed(t *testing.T) {
	t.Parallel()
	runSequence(t, "by-artist", true, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"The X"}, AlbumArtist: "The X", Album: "Two", Release: rel00, Group: grp00},
		{Folder: "f0", Title: "f0-1", Artists: []string{"The X"}, AlbumArtist: "The X", Album: "Two", Release: rel00, Group: grp00},
		{Folder: "f0", Title: "f0-2", Artists: []string{"The X"}, AlbumArtist: "The X", Album: "Two", Release: rel00, Group: grp00},
		{Folder: "f1", Title: "f1-0", Artists: []string{"Tyler, The Creator"}, AlbumArtist: "Tyler, The Creator", AlbumArtists: []string{"Tyler, The Creator", "Beta"}, Album: "Two"},
		{Folder: "f1", Title: "f1-1", Artists: []string{"Beta feat. X"}, AlbumArtist: "Tyler, The Creator", AlbumArtists: []string{"Tyler, The Creator", "Beta"}, Album: "Two"},
		{Folder: "f1", Title: "f1-2", Artists: []string{"X feat. The X"}, AlbumArtist: "Tyler, The Creator", AlbumArtists: []string{"Tyler, The Creator", "Beta"}, Album: "Two"},
		{Folder: "f2", Title: "f2-0", Artists: []string{"AC/DC"}, Album: "One", Release: rel00, Group: grp00},
		{Folder: "f2", Title: "f2-1", Artists: []string{"X"}, Album: "One", Release: rel00, Group: grp00},
		{Folder: "f2", Title: "f2-2", Artists: []string{"X"}, Album: "One", Release: rel00, Group: grp00},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f2-2", "f1-2"}},
		{Kind: "organize"},
		{Kind: "album id", Songs: []string{"f0-0"}, Release: rel7aa + "03"},
		{Kind: "album id", Songs: []string{"f2-0"}},
		{Kind: "tag", Songs: []string{"f0-0", "f0-1", "f0-2", "f1-0", "f1-1", "f1-2", "f2-0", "f2-1", "f2-2"}},
		{Kind: "rename artist", Field: "AC/DC", Value: "Tyler, The Creator"},
		{Kind: "tag", Songs: []string{"f0-0", "f0-1", "f0-2", "f1-0", "f1-1", "f1-2", "f2-0", "f2-1", "f2-2"}, Release: rel01},
		{Kind: "edit", Songs: []string{"f0-0", "f0-1", "f0-2", "f1-0", "f1-1", "f1-2", "f2-0", "f2-1", "f2-2"}, Field: "album_artist", Value: "X"},
		{Kind: "edit", Songs: []string{"f0-0", "f0-1", "f0-2", "f1-0", "f1-1", "f1-2", "f2-0", "f2-1", "f2-2"}, Field: "album_artist", Value: "Beta"},
		{Kind: "group id", Songs: []string{"f1-2"}, Group: grp7aa + "00"},
		{Kind: "rename folder", Songs: []string{"f2-0"}, Value: "Two h1"},
	})
}

// TestAlbumSequenceASongLeavesAnAlbumLockedWithNoID: another program gave an album's files a release
// while its id was locked as none. A song of it that is credited to somebody else leaves, and is
// on the release its file names.
func TestAlbumSequenceASongLeavesAnAlbumLockedWithNoID(t *testing.T) {
	t.Parallel()
	runSequence(t, "waxbin-native", true, []seqFile{
		{Folder: "f1", Title: "f1-0", Artists: []string{"Tyler, The Creator"}, Album: "Two", Release: rel01},
		{Folder: "f1", Title: "f1-1", Artists: []string{"Tyler, The Creator"}, Album: "Two", Release: rel01},
	}, []seqStep{
		{Kind: "album id", Songs: []string{"f1-1"}},
		{Kind: "tag", Songs: []string{"f1-0", "f1-1"}, Release: rel02},
		{Kind: "credit", Songs: []string{"f1-1"}, Field: "artist", Values: []string{"The X", "Beta"}},
	})
}

// TestAlbumSequenceDetachedAfterItsAlbumWasOrganized: a song whose file names a release group alone was
// merged into an album, organized and detached. The group id, which led it there by a fold that
// went with it, comes off the file.
func TestAlbumSequenceDetachedAfterItsAlbumWasOrganized(t *testing.T) {
	t.Parallel()
	runSequence(t, "by-artist", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"AC/DC"}, AlbumArtist: "AC/DC", Album: "One", Group: grp00},
		{Folder: "f1", Title: "f1-0", Artists: []string{"X"}, AlbumArtist: "Tyler, The Creator", Album: "Hits", Release: rel01},
		{Folder: "f2", Title: "f2-0", Artists: []string{"X"}, Album: "One", Group: grp02},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f0-0", "f2-0"}},
		{Kind: "album id", Songs: []string{"f0-0"}, Release: rel01},
		{Kind: "detach", Songs: []string{"f1-0"}},
		{Kind: "organize"},
		{Kind: "detach", Songs: []string{"f0-0"}},
	})
}

// TestAlbumSequenceIdentifiedOverItsMergedSongs: an album whose own songs have all left holds the
// ones merged into it, which have no say in its title. Given a release id that is written into their
// files, it is theirs.
func TestAlbumSequenceIdentifiedOverItsMergedSongs(t *testing.T) {
	t.Parallel()
	const one, two = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e00", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e02"
	runSequence(t, "by-artist", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"Beta"}, AlbumArtist: "Beta", AlbumArtists: []string{"Beta", "AC/DC"}, Album: "One", Group: one},
		{Folder: "f0", Title: "f0-1", Artists: []string{"Beta"}, AlbumArtist: "Beta", AlbumArtists: []string{"Beta", "AC/DC"}, Album: "One"},
		{Folder: "f0", Title: "f0-2", Artists: []string{"AC/DC"}, AlbumArtist: "Beta", AlbumArtists: []string{"Beta", "AC/DC"}, Album: "One"},
		{Folder: "f2", Title: "f2-0", Artists: []string{"The X"}, AlbumArtist: "Tyler, The Creator", Album: "Two", Group: two},
		{Folder: "f2", Title: "f2-1", Artists: []string{"Tyler, The Creator", "Alpha"}, AlbumArtist: "Tyler, The Creator", Album: "Two", Group: two},
		{Folder: "f2", Title: "f2-2", Artists: []string{"Beta", "AC/DC"}, AlbumArtist: "Tyler, The Creator", Album: "Two", Group: two},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f2-1", "f0-0"}},
		{Kind: "organize"},
		{Kind: "tag", Songs: []string{"f0-0"}},
		{Kind: "group id", Songs: []string{"f2-0"}},
		{Kind: "album id", Songs: []string{"f2-2"}, Release: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f00"},
	})
}

// TestAlbumSequenceTaggedWithAReleaseBesideItsGroup: songs of a merged album name their release group
// alone, and are given a release of it by another program. No fold of the group in a folder one was
// organized into is left, whichever is read last.
func TestAlbumSequenceTaggedWithAReleaseBesideItsGroup(t *testing.T) {
	t.Parallel()
	x := []string{"X", "AC/DC"}
	runSequence(t, "by-artist", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"AC/DC", "Tyler, The Creator"}, Album: "Hits", Group: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e00"},
		{Folder: "f0", Title: "f0-1", Artists: []string{"Tyler, The Creator"}, Album: "Hits", Group: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e00"},
		{Folder: "f0", Title: "f0-2", Artists: []string{"AC/DC"}, Album: "Hits", Group: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e00"},
		{Folder: "f1", Title: "f1-0", Artists: []string{"Beta"}, Album: "Two", Compilation: true, Release: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01"},
		{Folder: "f1", Title: "f1-1", Artists: []string{"Beta"}, Album: "Two", Compilation: true, Release: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01"},
		{Folder: "f2", Title: "f2-0", Artists: []string{"X"}, AlbumArtist: "X", AlbumArtists: x, Album: "One", Group: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e02"},
		{Folder: "f2", Title: "f2-1", Artists: []string{"X"}, AlbumArtist: "X", AlbumArtists: x, Album: "One", Group: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e02"},
		{Folder: "f2", Title: "f2-2", Artists: []string{"X (feat. The X)"}, AlbumArtist: "X", AlbumArtists: x, Album: "One", Group: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e02"},
	}, []seqStep{
		{Kind: "merge album", Songs: []string{"f0-0", "f2-1"}},
		{Kind: "organize", Songs: []string{"f2-1"}},
		{Kind: "edit", Songs: []string{"f0-0"}, Field: "album", Value: "One"},
		{Kind: "organize", Songs: []string{"f0-0"}},
		{Kind: "tag", Songs: []string{"f2-0"}, Release: "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f002d", Group: "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f0e2d"},
		{Kind: "merge album", Songs: []string{"f1-1", "f0-1"}},
		{Kind: "edit", Songs: []string{"f0-0", "f0-1", "f0-2", "f1-0", "f1-1", "f2-1", "f2-2"}, Field: "album_artist", Value: "Tyler, The Creator"},
		{Kind: "tag", Songs: []string{"f0-0", "f0-1", "f0-2", "f1-0", "f1-1", "f2-1", "f2-2"}, Release: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f00", Group: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e00"},
	})
}

// TestAlbumSequenceHeldSongTaggedOntoAnotherAlbum: another program gives the last own song of an album
// and the one put on it the release of a third. The album goes there whichever of them is read last.
func TestAlbumSequenceHeldSongTaggedOntoAnotherAlbum(t *testing.T) {
	t.Parallel()
	runSequence(t, "waxbin-native", true, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"Alpha"}, AlbumArtist: "Alpha", Album: "Two", Release: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f00", Group: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e00"},
		{Folder: "f0", Title: "f0-1", Artists: []string{"Alpha"}, AlbumArtist: "Alpha", Album: "Two"},
		{Folder: "f0", Title: "f0-2", Artists: []string{"Alpha"}, AlbumArtist: "Alpha", Album: "Two"},
		{Folder: "f1", Title: "f1-0", Artists: []string{"Tyler, The Creator"}, Album: "One"},
		{Folder: "f1", Title: "f1-1", Artists: []string{"Tyler, The Creator"}, Album: "One"},
		{Folder: "f1", Title: "f1-2", Artists: []string{"Tyler, The Creator"}, Album: "One"},
		{Folder: "f2", Title: "f2-0", Artists: []string{"The X", "X"}, Album: "Hits", Release: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02", Group: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e02"},
	}, []seqStep{
		{Kind: "put on", Songs: []string{"f1-1", "f0-1"}},
		{Kind: "group id", Songs: []string{"f1-2"}},
		{Kind: "organize", Songs: []string{"f1-0"}},
		{Kind: "edit", Songs: []string{"f0-2"}, Field: "album", Value: "New"},
		{Kind: "tag", Songs: []string{"f0-1", "f1-1"}, Release: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02"},
	})
}

// TestAlbumSequenceFolderOfALockedAlbumRenamed: a folder holds two albums of one name, and the first is
// locked to no release, though its song's file has come to name one. The folder is renamed by hand. The
// other album is that still, whichever song is read first.
func TestAlbumSequenceFolderOfALockedAlbumRenamed(t *testing.T) {
	t.Parallel()
	runSequence(t, "waxbin-native", true, []seqFile{
		{Folder: "f2", Title: "f2-0", Artists: []string{"Alpha"}, Album: "One", Release: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02", Group: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e02"},
		{Folder: "f2", Title: "f2-1", Artists: []string{"Alpha"}, Album: "One"},
	}, []seqStep{
		{Kind: "album id", Songs: []string{"f2-0"}},
		{Kind: "tag", Songs: []string{"f2-0"}, Release: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02"},
		{Kind: "rename folder", Songs: []string{"f2-1"}, Value: "f2 h1"},
	})
}

// TestAlbumSequenceLastSongBackFromTheTrash: a release holds songs of two album titles. The one the
// album is called by is detached while the other is in the trash. Restored, that is all there is of the
// album, which is called what it says at once.
func TestAlbumSequenceLastSongBackFromTheTrash(t *testing.T) {
	t.Parallel()
	runSequence(t, "waxbin-native", true, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"Beta"}, Album: "One", Release: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f00", Group: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e00"},
		{Folder: "f1", Title: "f1-1", Artists: []string{"Alpha"}, AlbumArtist: "Alpha", Album: "Other", Release: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f00"},
	}, []seqStep{
		{Kind: "trash", Songs: []string{"f1-1"}},
		{Kind: "group id", Songs: []string{"f0-0"}},
		{Kind: "detach", Songs: []string{"f0-0"}},
	})
}

// TestAlbumSequenceOrganizedBesideACompilation: a song of a compilation is organized into its artist's folder, where a
// song of that artist's best-of of the same title lies already.
func TestAlbumSequenceOrganizedBesideACompilation(t *testing.T) {
	t.Parallel()
	runSequence(t, "by-artist", false, []seqFile{
		{Folder: "f0", Title: "f0-0", Artists: []string{"The X"}, Album: "Two", Compilation: true},
		{Folder: "f0", Title: "f0-1", Artists: []string{"Beta"}, Album: "Two", Compilation: true},
		{Folder: "f2", Title: "f2-0", Artists: []string{"Beta"}, Album: "Two", Compilation: true},
		{Folder: "f2", Title: "f2-1", Artists: []string{"Beta"}, Album: "Two", Compilation: true},
	}, []seqStep{
		{Kind: "organize", Songs: []string{"f2-1"}},
		{Kind: "organize", Songs: []string{"f0-1"}},
	})
}
