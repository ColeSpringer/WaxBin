package sqlite

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
)

// TestAFileNamingOnlyItsGroupLandsOnItsAlbum: an album's release group took its id while
// the files named none. A member retagged with the group's id and no release id lands on
// the album its untagged siblings sit on, under the same group, instead of an album of
// its own keyed on the group's id.
func TestAFileNamingOnlyItsGroupLandsOnItsAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	spec := func(n, content, group string) trackSpec {
		return trackSpec{path: "/lib/Alpha/One/" + n + ".flac", essence: "e" + n, content: content, title: "T" + n,
			artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001, mbReleaseGroup: group, durationMS: 100}
	}
	putTrack(t, st, lib.ID, spec("1", "c1", ""))
	putTrack(t, st, lib.ID, spec("2", "c2", ""))
	album := albumPID(t, st)
	rg := model.PID(scalarStr(t, st, "SELECT pid FROM release_group"))
	const group = "dddddddd-dddd-dddd-dddd-dddddddddddd"
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, rg, map[string]string{"mbid": group},
		model.Attribution{Source: model.SourceUser}, model.LockOff.By(nil), model.ForceNone); err != nil {
		t.Fatalf("set the group's id: %v", err)
	}
	putTrack(t, st, lib.ID, spec("1", "c1-retagged", group))
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Errorf("albums after the retag = %d, want the one", n)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 1 {
		t.Errorf("release groups after the retag = %d, want the one", n)
	}
	if got := albumPID(t, st); got != album {
		t.Errorf("album = %s after the retag, want %s kept", got, album)
	}
	assertVerifyClean(t, st)
}

// TestEnrichmentIDHoldsAreWorkedOutOnce: the selects owing ids work out which albums and
// groups hold their ids once per statement, rather than reading an album's or a group's
// members again for every file of it.
func TestEnrichmentIDHoldsAreWorkedOutOnce(t *testing.T) {
	t.Parallel()
	st, _ := entityFixture(t)
	for name, stmt := range map[string]string{
		"items":  strings.Replace(enrichedTagSelect, "/*SCOPE*/", "", 1),
		"albums": strings.Replace(enrichedAlbumFilesQ, "/*SCOPE*/", "", 1),
	} {
		plan := explainPlan(t, st, stmt, false)
		for _, set := range []string{"MATERIALIZE held_albums", "MATERIALIZE held_groups"} {
			if !strings.Contains(plan, set) {
				t.Errorf("%s does not work out %s once:\n%s", name, strings.TrimPrefix(set, "MATERIALIZE "), plan)
			}
		}
	}
}

// TestATrackJoiningAnAlbumOwesTheIDsAUserSet: a user set an album's and its group's
// ids. A file landing on the album later without them owes both, as the members did at
// the edit, so a write-back of the ids reaches it too; one that names them owes nothing.
func TestATrackJoiningAnAlbumOwesTheIDsAUserSet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	const release, group = "e3000000-0000-4000-8000-000000000001", "e3000000-0000-4000-8000-000000000002"
	spec := func(n, release, group string) trackSpec {
		return trackSpec{path: "/lib/Alpha/One/" + n + ".flac", essence: "e" + n, content: "c" + n, title: "T" + n,
			artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001, mbRelease: release, mbReleaseGroup: group, durationMS: 100}
	}
	putTrack(t, st, lib.ID, spec("1", "", ""))
	album := albumPID(t, st)
	rg := model.PID(scalarStr(t, st, "SELECT pid FROM release_group"))
	user := model.Attribution{Source: model.SourceUser}
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": release}, user, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, rg, map[string]string{"mbid": group}, user, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	bare := putTrack(t, st, lib.ID, spec("2", "", ""))
	named := putTrack(t, st, lib.ID, spec("3", release, group))
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("albums = %d, want the joiners on the one", n)
	}
	got, err := owedKeysOf(ctx, st, bare.FilePID)
	if slices.Sort(got); err != nil || !slices.Equal(got, []string{model.OwedAlbumMBID, model.OwedReleaseGroupMBID}) {
		t.Errorf("a joiner naming no ids owes %v (err %v), want both ids", got, err)
	}
	if got, err := owedKeysOf(ctx, st, named.FilePID); err != nil || len(got) != 0 {
		t.Errorf("a joiner naming the ids owes %v (err %v), want nothing", got, err)
	}

	// Members moved in without a read owe both ids too: a track an edit moves, and the
	// tracks of an album merged into this one. An album is its folder's, so the album
	// they leave sits in the same one.
	other := func(n string) trackSpec {
		s := spec(n, "", "")
		s.album = "Two"
		return s
	}
	moved := putTrack(t, st, lib.ID, other("4"))
	merged := putTrack(t, st, lib.ID, other("5"))
	if err := st.EditItemFields(ctx, moved.ItemPID, map[string]string{"album": "One"}, user, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	two := model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE title = 'Two'"))
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, two); err != nil {
		t.Fatal(err)
	}
	for name, res := range map[string]*model.ScanItemResult{"moved by an edit": moved, "moved by a merge": merged} {
		got, err := owedKeysOf(ctx, st, res.FilePID)
		slices.Sort(got)
		if err != nil || !slices.Contains(got, model.OwedAlbumMBID) || !slices.Contains(got, model.OwedReleaseGroupMBID) {
			t.Errorf("a file %s owes %v (err %v), want both ids", name, got, err)
		}
	}
}

// TestAHeldAlbumWithNoGroupHoldsNoOtherGroupsID: an album that holds its id and whose
// release group is gone (the column is set null when the group row goes) leaves another
// group's matched id owed to that group's files.
func TestAHeldAlbumWithNoGroupHoldsNoOtherGroupsID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	held := putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/One/1.flac", essence: "e1", content: "c1", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One", durationMS: 100})
	owed := putTrack(t, st, lib.ID, trackSpec{path: "/lib/Beta/Two/2.flac", essence: "e2", content: "c2", title: "T2",
		artist: "Beta", albumArt: "Beta", album: "Two", durationMS: 100})
	one := int64(scalarInt(t, st, "SELECT al.id FROM album al JOIN track t ON t.album_id = al.id JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?", string(held.ItemPID)))
	two := int64(scalarInt(t, st, "SELECT al.release_group_id FROM album al JOIN track t ON t.album_id = al.id JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?", string(owed.ItemPID)))
	if err := st.ApplyAlbumReleaseMatch(ctx, model.AlbumReleaseMatch{AlbumID: one,
		PID: model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE id = ?", one)), Matched: true,
		MBID: "f3000000-0000-4000-8000-000000000001"}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyReleaseGroupEnrichment(ctx, model.ReleaseGroupEnrichment{ReleaseGroupID: two,
		PID: model.PID(scalarStr(t, st, "SELECT pid FROM release_group WHERE id = ?", two)), Matched: true,
		MBID: "f3000000-0000-4000-8000-000000000002"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.wdb().ExecContext(ctx, "UPDATE playable_item SET state = 'missing' WHERE pid = ?", string(held.ItemPID)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.wdb().ExecContext(ctx, "UPDATE album SET release_group_id = NULL WHERE id = ?", one); err != nil {
		t.Fatal(err)
	}
	files, err := st.EnrichedAlbumFiles(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].FilePID != owed.FilePID || files[0].ReleaseGroupMBID == "" {
		t.Errorf("owed = %+v, want the other group's id owed to its file", files)
	}
}

// TestAMergedAlbumsFilesOweTheIDAPersonGave: the survivor of a merge has the id its files name,
// and the loser one a person set. That is the album's from then on, and each song of it whose
// file says another owes it, one that joins later included.
func TestAMergedAlbumsFilesOweTheIDAPersonGave(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	const tagged, set = "e6000000-0000-4000-8000-000000000001", "e6000000-0000-4000-8000-000000000002"
	spec := func(n, album, release string) trackSpec {
		return trackSpec{path: "/lib/Alpha/" + album + "/" + n + ".flac", essence: "e" + n, content: "c" + n, title: "T" + n,
			artist: "Alpha", albumArt: "Alpha", album: album, mbRelease: release, durationMS: 100}
	}
	survivor := putTrack(t, st, lib.ID, spec("1", "One", tagged))
	loser := putTrack(t, st, lib.ID, spec("2", "Two", ""))
	pidOf := func(item model.PID) model.PID {
		return model.PID(scalarStr(t, st, `SELECT al.pid FROM album al JOIN track t ON t.album_id = al.id
			JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?`, string(item)))
	}
	one, two := pidOf(survivor.ItemPID), pidOf(loser.ItemPID)
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, two, map[string]string{"mbid": set},
		model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if _, err := st.wdb().ExecContext(ctx, "DELETE FROM file_diagnostic WHERE code = ?", string(model.DiagTagWriteOwed)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, one, two); err != nil {
		t.Fatal(err)
	}
	joined := putTrack(t, st, lib.ID, spec("3", "One", tagged))
	if got := scalarStr(t, st, "SELECT mbid FROM album WHERE pid = ?", string(one)); got != set {
		t.Errorf("the album's id = %q, want the person's", got)
	}
	if got := pidOf(joined.ItemPID); got != one {
		t.Errorf("the song that joined is on %s, want %s", got, one)
	}
	for name, f := range map[string]*model.ScanItemResult{"the survivor's own": survivor, "the one that joined": joined} {
		if keys, err := owedKeysOf(ctx, st, f.FilePID); err != nil || !slices.Contains(keys, model.OwedAlbumMBID) {
			t.Errorf("%s file owes %v (err %v), want the album's id", name, keys, err)
		}
	}
}

// TestAMergeOwesAGainedIDToTheSurvivorsOwnMembers: a loser carries a user's id, which its
// files took, and the survivor has none. The merge hands the survivor the id, so the
// survivor's own members owe it, and the loser's, which carry it, owe nothing. The same
// holds for a release group merged into another.
func TestAMergeOwesAGainedIDToTheSurvivorsOwnMembers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	user := model.Attribution{Source: model.SourceUser}
	put := func(n, artist, album string) *model.ScanItemResult {
		return putTrack(t, st, lib.ID, trackSpec{path: "/lib/" + artist + "/" + album + "/" + n + ".flac", essence: "e" + n,
			content: "c" + n, title: "T" + n, artist: artist, albumArt: artist, album: album, durationMS: 100})
	}
	of := func(res *model.ScanItemResult, col string) model.PID {
		return model.PID(scalarStr(t, st, `SELECT `+col+` FROM track t JOIN album al ON al.id = t.album_id
			LEFT JOIN release_group rg ON rg.id = al.release_group_id JOIN playable_item pi ON pi.id = t.item_id
			WHERE pi.pid = ?`, string(res.ItemPID)))
	}
	owes := func(res *model.ScanItemResult, key string) bool {
		t.Helper()
		keys, err := owedKeysOf(ctx, st, res.FilePID)
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(keys, key)
	}
	for _, tc := range []struct {
		name string
		et   model.MergeEntity
		col  string
		key  string
		id   string
	}{
		{"album", model.MergeAlbum, "al.pid", model.OwedAlbumMBID, "e7000000-0000-4000-8000-000000000001"},
		{"group", model.MergeReleaseGroup, "rg.pid", model.OwedReleaseGroupMBID, "e7000000-0000-4000-8000-000000000002"},
	} {
		loser := put(tc.name+"1", "Lose"+tc.name, "Lost "+tc.name)
		survivor := put(tc.name+"2", "Keep"+tc.name, "Kept "+tc.name)
		if _, err := st.EditEntityFields(ctx, tc.et, of(loser, tc.col), map[string]string{"mbid": tc.id}, user, model.LockOn.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
		if err := st.SettleTagWriteOwed(ctx, loser.FilePID, []string{tc.key}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.MergeEntity(ctx, tc.et, of(survivor, tc.col), of(loser, tc.col)); err != nil {
			t.Fatal(err)
		}
		if !owes(survivor, tc.key) {
			t.Errorf("%s merge: the survivor's own member does not owe the id it gained", tc.name)
		}
		if owes(loser, tc.key) {
			t.Errorf("%s merge: the loser's member, which carries the id, owes it", tc.name)
		}
	}
}

// TestARefusalLiftsWhenTheFileChanges: the writer refused a member as it was, which holds
// its album's id from every member. Other bytes at the same path lift the hold, even under
// the same mtime, as a copy that keeps file times leaves them.
func TestARefusalLiftsWhenTheFileChanges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	spec := func(content string) trackSpec {
		return trackSpec{path: "/lib/Alpha/One/1.flac", essence: "e1", content: content, title: "T1",
			artist: "Alpha", albumArt: "Alpha", album: "One", durationMS: 100}
	}
	res := putTrack(t, st, lib.ID, spec("c1"))
	if err := st.ApplyAlbumReleaseMatch(ctx, model.AlbumReleaseMatch{AlbumID: int64(scalarInt(t, st, "SELECT id FROM album")),
		PID: albumPID(t, st), Matched: true, MBID: "e8000000-0000-4000-8000-000000000001"}); err != nil {
		t.Fatal(err)
	}
	owed := func() int {
		t.Helper()
		files, err := st.EnrichedAlbumFiles(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		return len(files)
	}
	// A refusal met on bytes the catalog has not read is not recorded against its hash.
	if err := st.NoteTagWriteRefused(ctx, res.FilePID, 99, 1); err != nil {
		t.Fatal(err)
	}
	if n := owed(); n != 1 {
		t.Fatalf("files owed after a refusal of bytes the catalog has not read = %d, want the one", n)
	}
	if err := st.NoteTagWriteRefused(ctx, res.FilePID, int64(len("c1")), 1); err != nil {
		t.Fatal(err)
	}
	if n := owed(); n != 0 {
		t.Fatalf("files owed while the writer's refusal stands = %d, want none", n)
	}
	putTrack(t, st, lib.ID, spec("c1-copied-keeping-times"))
	if n := owed(); n != 1 {
		t.Errorf("files owed once other bytes replaced the refused file = %d, want the one", n)
	}
}

// groupHeld is a catalog whose album, a song a spec, took its release group's id into its files.
type groupHeld struct {
	st    *Store
	lib   *model.Library
	specs []trackSpec
	pids  []model.PID
	album model.PID
}

const heldGroup = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"

// newGroupHeld puts specs, merges what is not the first one's album into that, gives its release
// group an id and has every file name it.
func newGroupHeld(t *testing.T, specs ...trackSpec) *groupHeld {
	t.Helper()
	ctx := context.Background()
	g := &groupHeld{specs: specs}
	g.st, g.lib = entityFixture(t)
	for _, s := range specs {
		g.pids = append(g.pids, putTrack(t, g.st, g.lib.ID, s).ItemPID)
	}
	g.album = albumPIDByItem(t, g.st, g.pids[0])
	for _, pid := range g.pids {
		if other := albumPIDByItem(t, g.st, pid); other != g.album {
			if _, err := g.st.MergeEntity(ctx, model.MergeAlbum, g.album, other); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := g.st.EditEntityFields(ctx, model.MergeReleaseGroup, g.group(t, g.pids[0]), map[string]string{"mbid": heldGroup}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	for i := range g.specs {
		g.read(t, i, func(s *trackSpec) { s.mbReleaseGroup = heldGroup })
	}
	g.want(t, "given the group's id")
	return g
}

// group is the release group of the album item is on.
func (g *groupHeld) group(t *testing.T, item model.PID) model.PID {
	t.Helper()
	return model.PID(scalarStr(t, g.st, `SELECT rg.pid FROM track t JOIN playable_item pi ON pi.id = t.item_id
		JOIN album al ON al.id = t.album_id JOIN release_group rg ON rg.id = al.release_group_id WHERE pi.pid = ?`, string(item)))
}

// read has a scan read song i again as change leaves its file.
func (g *groupHeld) read(t *testing.T, i int, change func(s *trackSpec)) {
	t.Helper()
	change(&g.specs[i])
	g.specs[i].content += "x"
	putTrack(t, g.st, g.lib.ID, g.specs[i])
}

// want checks that every song is on the album, and is again once each file is read alone.
func (g *groupHeld) want(t *testing.T, step string) {
	t.Helper()
	for i := -1; i < len(g.specs); i++ {
		if i >= 0 {
			g.read(t, i, func(*trackSpec) {})
		}
		for j, pid := range g.pids {
			if got := albumPIDByItem(t, g.st, pid); got != g.album {
				t.Errorf("%s, %d read again: song %d is on %s, want %s", step, i+1, j+1, got, g.album)
			}
		}
	}
	assertVerifyClean(t, g.st)
}

// joins checks that a file added beside each song, tagged like it, is on the album.
func (g *groupHeld) joins(t *testing.T) {
	t.Helper()
	for i, s := range g.specs {
		s.path, s.essence, s.content = s.path+".new.flac", s.essence+"new", s.content+"new"
		if got := albumPIDByItem(t, g.st, putTrack(t, g.st, g.lib.ID, s).ItemPID); got != g.album {
			t.Errorf("a file added beside song %d is on %s, want %s", i+1, got, g.album)
		}
	}
	assertVerifyClean(t, g.st)
}

// TestARetitledAlbumKeepsTheSongsItsGroupHolds: every file of an album names its release group,
// and no release. Another program gives them all another title. The album is the one it was, and
// stays so when one file is read alone afterwards.
func TestARetitledAlbumKeepsTheSongsItsGroupHolds(t *testing.T) {
	t.Parallel()
	g := newGroupHeld(t, xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"))
	for i := range g.specs {
		g.read(t, i, func(s *trackSpec) { s.album = "Two" })
	}
	g.want(t, "retitled")
	g.joins(t)
	if got := scalarStr(t, g.st, "SELECT GROUP_CONCAT(title, ' | ') FROM album"); got != "Two" {
		t.Errorf("albums = %q, want Two alone", got)
	}
}

// TestAMergedSongItsGroupHoldsFollowsARenamedAlbum: an album had another merged into it, and all
// the files name its release group. The folder of the merged one is renamed by hand, and the
// album is renamed. The songs are on it when they are read again, and renaming the artist is
// not refused over a song thought to key the album from another folder.
func TestAMergedSongItsGroupHoldsFollowsARenamedAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := newGroupHeld(t, xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"), xTrack("Alfa", "Bonus", "3"), xTrack("Alfa", "Bonus", "4"))
	for _, i := range []int{2, 3} {
		g.read(t, i, func(s *trackSpec) { s.path = "/lib/Bonus renamed/" + s.title + ".flac" })
	}
	g.want(t, "its folder renamed")
	if _, err := g.st.RenameEntity(ctx, model.MergeAlbum, g.album, map[string]string{"album": "Bonus"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	for i := range g.specs {
		g.specs[i].album = "Bonus"
	}
	g.want(t, "the album renamed")
	if _, err := g.st.RenameEntity(ctx, model.MergeArtist, entityPID(t, g.st, "artist", "Alfa"), map[string]string{"name": "Alpha"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatalf("rename the artist: %v", err)
	}
	for i := range g.specs {
		g.specs[i].artist = "Alpha"
	}
	g.want(t, "the artist renamed")
	g.joins(t)
}

// TestAnotherAlbumsFoldDoesNotTakeASongItsGroupHolds: an album whose files name its release group
// is retitled by another program. An album of its old names is then merged into another one, which
// so answers to the key the group once made. The songs of the group stay where they are.
func TestAnotherAlbumsFoldDoesNotTakeASongItsGroupHolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := newGroupHeld(t, xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"))
	g.specs[1].path = "/lib/apart/2.flac"
	organizeMove(t, g.st, "/lib/One/2.flac", g.specs[1].path)
	for i := range g.specs {
		g.read(t, i, func(s *trackSpec) { s.album = "Two" })
	}
	late := xTrack("Alfa", "One", "8")
	survivor := albumPIDByItem(t, g.st, putTrack(t, g.st, g.lib.ID, xTrack("Beta", "Else", "9")).ItemPID)
	if _, err := g.st.MergeEntity(ctx, model.MergeAlbum, survivor, albumPIDByItem(t, g.st, putTrack(t, g.st, g.lib.ID, late).ItemPID)); err != nil {
		t.Fatal(err)
	}
	g.want(t, "another album answers to its old names")
	g.joins(t)
}

// TestAGroupsKeyFollowsItsTitle: a release group whose id is in its files takes the title another
// program gives them. An album that comes with the old names later is no album of that group.
func TestAGroupsKeyFollowsItsTitle(t *testing.T) {
	t.Parallel()
	g := newGroupHeld(t, xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"))
	for i := range g.specs {
		g.read(t, i, func(s *trackSpec) { s.album = "Two" })
	}
	late := xTrack("Alfa", "One", "8")
	late.path = "/lib/late/8.flac"
	if got := g.group(t, putTrack(t, g.st, g.lib.ID, late).ItemPID); got == g.group(t, g.pids[0]) {
		t.Errorf("an album named One is in the group that is called Two now")
	}
	g.want(t, "an album of its old names beside it")
}

// TestTwoAlbumsOfAGroupInOneFolderKeepTheirSongs: a folder holds two albums of one release group,
// the older one on a release id with a song of other names merged into it, the other of files that
// name the group alone. Each song is on the album its own key names.
func TestTwoAlbumsOfAGroupInOneFolderKeepTheirSongs(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"), xTrack("Beta", "Bonus", "3")}
	specs[0].mbRelease, specs[0].mbReleaseGroup = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0b", heldGroup
	specs[1].mbReleaseGroup = heldGroup
	specs[2].path = "/lib/One/3.flac"
	var pids, on []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
		on = append(on, albumPIDByItem(t, st, pids[len(pids)-1]))
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album WHERE release_group_id = (SELECT id FROM release_group WHERE mbid = ?)", heldGroup); n != 2 {
		t.Fatalf("albums of the group = %d, want two; the test's premise is gone", n)
	}
	if _, err := st.MergeEntity(context.Background(), model.MergeAlbum, on[0], on[2]); err != nil {
		t.Fatal(err)
	}
	on[2] = on[0]
	for i, pid := range pids {
		specs[i].content += "x"
		putTrack(t, st, lib.ID, specs[i])
		if got := albumPIDByItem(t, st, pid); got != on[i] {
			t.Errorf("song %d is on %s read again, want %s", i+1, got, on[i])
		}
	}
	assertVerifyClean(t, st)
}

// TestASongItsGroupHoldsFollowsItsAlbumToAnotherGroup: an album whose files name its release group
// and no release goes to another group, merged into an album of one or renamed out of its own. The
// songs are on it when they are read again, once the group they name is swept too.
func TestASongItsGroupHoldsFollowsItsAlbumToAnotherGroup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, how := range []string{"merged", "renamed", "retitled", "retitled under its release"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			bonus := xTrack("Beta", "Bonus", "2")
			bonus.mbReleaseGroup = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0b" // of its own, until the merge
			own := xTrack("Alfa", "One", "1")
			if how == "retitled under its release" {
				own.mbRelease = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0c"
			}
			g := newGroupHeld(t, own, bonus)
			if how == "merged" {
				survivor := albumPIDByItem(t, g.st, putTrack(t, g.st, g.lib.ID, xTrack("Gamma", "Else", "9")).ItemPID)
				if _, err := g.st.MergeEntity(ctx, model.MergeAlbum, survivor, g.album); err != nil {
					t.Fatal(err)
				}
				g.album = survivor
			} else {
				// The group has another album, so it is not renamed along, and the album's own song
				// names no group, so nothing keeps the album in it.
				beside := xTrack("Alfa", "One", "8")
				beside.path = "/lib/One again/8.flac"
				putTrack(t, g.st, g.lib.ID, beside)
				g.read(t, 0, func(s *trackSpec) { s.mbReleaseGroup = "" })
				if how == "renamed" {
					if _, err := g.st.RenameEntity(ctx, model.MergeAlbum, g.album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
						t.Fatal(err)
					}
					g.specs[1].album = "Uno"
				}
				g.read(t, 0, func(s *trackSpec) { s.album = "Uno" })
				if got := scalarStr(t, g.st, "SELECT rg.title FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(g.album)); got != "Uno" {
					t.Fatalf("the album is in the group %s, want one of its own; the test's premise is gone", got)
				}
			}
			g.want(t, how)
			if _, err := g.st.GCOrphans(ctx, 0); err != nil {
				t.Fatal(err)
			}
			g.want(t, how+", its old group swept")
			g.joins(t)
		})
	}
}

// TestAGroupsTitleTakenByAnotherLeavesItsKey: a release group whose album is retitled by another
// program takes a title that another group of its artist goes by. They stay two groups, and the
// songs of each stay where they are.
func TestAGroupsTitleTakenByAnotherLeavesItsKey(t *testing.T) {
	t.Parallel()
	g := newGroupHeld(t, xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"))
	other := putTrack(t, g.st, g.lib.ID, xTrack("Alfa", "Two", "8")).ItemPID
	was := g.group(t, other)
	for i := range g.specs {
		g.read(t, i, func(s *trackSpec) { s.album = "Two" })
	}
	g.want(t, "retitled")
	if got := g.group(t, other); got != was || got == g.group(t, g.pids[0]) {
		t.Errorf("the other album is in the group %s, want %s, its own", got, was)
	}
	g.joins(t)
}

// TestADetachedSongReadAgainLeavesTheOthers: two songs are detached from the album of a release and
// their files not written. Another program changes one of the files, which takes that song back. The
// other's was not read, and its detach stands.
func TestADetachedSongReadAgainLeavesTheOthers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	var specs []trackSpec
	var pids []model.PID
	for _, n := range []string{"1", "2", "3", "4"} {
		s := xTrack("Alfa", "One", n)
		s.mbRelease, s.preserveLocks = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03", true
		specs, pids = append(specs, s), append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	release := albumPIDByItem(t, st, pids[0])
	for _, i := range []int{2, 3} {
		if _, err := st.DetachItemFromMBIDAlbum(ctx, pids[i], false); err != nil {
			t.Fatal(err)
		}
	}
	own := albumPIDByItem(t, st, pids[3])
	// An edit of its other fields is no edit of its album.
	if err := st.EditItemFields(ctx, pids[3], map[string]string{"title": "Fourth"}, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	specs[2].content += "x"
	putTrack(t, st, lib.ID, specs[2])
	if got := albumPIDByItem(t, st, pids[2]); got != release {
		t.Errorf("the song whose file was read is on %s, want the release's %s", got, release)
	}
	if got := albumPIDByItem(t, st, pids[3]); got != own || own == release {
		t.Errorf("the other detached song is on %s, want %s still", got, own)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM file_diagnostic WHERE code = ? AND strip = ?", string(model.DiagTagWriteOwed), owedStripAll); n != 1 {
		t.Errorf("files owing a strip = %d, want the other song's", n)
	}
	// The last of them takes the album it had since along.
	specs[3].content += "x"
	putTrack(t, st, lib.ID, specs[3])
	wantOneAlbum(t, st, release, pids, 1, 1)
	assertVerifyClean(t, st)
}
