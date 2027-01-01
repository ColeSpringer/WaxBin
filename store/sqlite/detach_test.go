package sqlite

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// detachFixture scans a two-track album whose files carry a release id, so the album is
// keyed on that id while the release group above it stays heuristic. It returns the
// album's row id and pid, the release group's row id and pid, and the two member pids.
func detachFixture(t *testing.T, relMBID string) (*Store, *model.Library, int, string, int, string, model.PID, model.PID) {
	t.Helper()
	st, lib := entityFixture(t)
	for i, title := range []string{"T1", "T2"} {
		putTrack(t, st, lib.ID, trackSpec{
			path: "/lib/Alpha/One/0" + string(rune('1'+i)) + ".flac", essence: "e" + title, content: "c" + title,
			title: title, artist: "Alpha", albumArt: "Alpha", album: "One",
			genre: "Rock", year: 2001, mbRelease: relMBID,
		})
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows = %d, want 1", n)
	}
	if k := scalarStr(t, st, "SELECT match_key FROM album"); k != "mbid:"+relMBID {
		t.Fatalf("album match_key = %q, want the release id key", k)
	}
	albumID, albumPID := scalarInt(t, st, "SELECT id FROM album"), scalarStr(t, st, "SELECT pid FROM album")
	rgID, rgPID := scalarInt(t, st, "SELECT id FROM release_group"), scalarStr(t, st, "SELECT pid FROM release_group")
	pid1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='T1'"))
	pid2 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='T2'"))
	return st, lib, albumID, albumPID, rgID, rgPID, pid1, pid2
}

// wantRefusal checks that a detach was refused for reason, that its cause names the item, what
// it sits under and which of those holds the id, and that its words name, of the album and the
// release group, those in named alone: a caller past a server reads them for the holder.
func wantRefusal(t *testing.T, err error, reason waxerr.Reason, want model.DetachRefusal, named ...model.PID) {
	t.Helper()
	got, ok := errors.AsType[*model.DetachRefusal](err)
	if !waxerr.Is(err, waxerr.CodeInvalid) || waxerr.ReasonOf(err) != reason || !ok {
		t.Fatalf("detach = %v (%s %q), want CodeInvalid for %q with its cause", err, waxerr.CodeOf(err), waxerr.ReasonOf(err), reason)
	}
	want.Msg = got.Msg
	if *got != want {
		t.Errorf("cause = %+v, want %+v", *got, want)
	}
	for _, p := range []model.PID{want.AlbumPID, want.ReleaseGroupPID} {
		if p != "" && strings.Contains(err.Error(), string(p)) != slices.Contains(named, p) {
			t.Errorf("refusal %q names %s = %v, want %v", err, p, !slices.Contains(named, p), slices.Contains(named, p))
		}
	}
}

// TestDetachMovesMemberToHeuristicAlbum: one member of an identified album re-resolves
// onto the heuristic chain its own tags and folder imply, leaving the identified row and
// its other members alone. The release group is heuristic here, so the member stays under
// it rather than forking a second one.
func TestDetachMovesMemberToHeuristicAlbum(t *testing.T) {
	t.Parallel()
	const relMBID = "44444444-4444-4444-4444-444444444444"
	st, _, albumID, albumPID, rgID, rgPID, pid1, pid2 := detachFixture(t, relMBID)
	ctx := context.Background()

	seq0, err := st.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatalf("seq: %v", err)
	}
	rep, err := st.DetachItemFromMBIDAlbum(ctx, pid1, false)
	if err != nil {
		t.Fatalf("detach: %v", err)
	}

	rgKey := identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "One")
	wantKey := identity.AlbumKey("", rgKey, 0, "/lib/Alpha/One")
	newAlbumID := scalarInt(t, st, "SELECT id FROM album WHERE match_key=?", wantKey)
	if newAlbumID == albumID {
		t.Fatalf("the detached member landed back on the identified album %d", albumID)
	}
	if id := memberAlbumID(t, st, pid1); id != newAlbumID {
		t.Errorf("detached member's album = %d, want the fresh heuristic row %d", id, newAlbumID)
	}
	if id := memberAlbumID(t, st, pid2); id != albumID {
		t.Errorf("the other member moved to album %d, want the identified row %d", id, albumID)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM track WHERE album_id=?", albumID); n != 1 {
		t.Errorf("members left on the identified album = %d, want 1", n)
	}
	if k := scalarStr(t, st, "SELECT match_key FROM album WHERE id=?", albumID); k != "mbid:"+relMBID {
		t.Errorf("identified album re-keyed to %q, want it untouched", k)
	}
	// The fresh row is bare: nothing carries across, since the member left an album it
	// still shares with others rather than draining one.
	if v := scalarStr(t, st, "SELECT COALESCE(mbid,'') FROM album WHERE id=?", newAlbumID); v != "" {
		t.Errorf("fresh album mbid = %q, want it empty", v)
	}

	// The release group is heuristic, so the detached member keeps it.
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 1 {
		t.Errorf("release_group rows = %d, want the one reused", n)
	}
	if id := scalarInt(t, st, "SELECT release_group_id FROM album WHERE id=?", newAlbumID); id != rgID {
		t.Errorf("fresh album's release group = %d, want the reused %d", id, rgID)
	}

	newAlbumPID := scalarStr(t, st, "SELECT pid FROM album WHERE id=?", newAlbumID)
	want := model.DetachReport{
		ItemPID: pid1, OldAlbumPID: model.PID(albumPID),
		NewAlbumPID: model.PID(newAlbumPID), NewReleaseGroupPID: model.PID(rgPID),
	}
	if rep == nil || *rep != want {
		t.Errorf("report = %+v, want %+v", rep, want)
	}

	if n := changeCount(t, st, seq0, "album", model.OpCreate); n != 1 {
		t.Errorf("album creates = %d, want 1", n)
	}
	if n := changeCount(t, st, seq0, "item", model.OpUpdate); n != 1 {
		t.Errorf("item updates = %d, want 1", n)
	}
	assertVerifyClean(t, st)
}

// TestDetachOfAnOnlyTrackTakesItsAlbumAlong: the album an only track leaves would be empty, so the
// row goes with it. It keeps its pid and a cover somebody chose, and gives up its id, the row that
// says who gave it, the cover fetched by it and the marker of its match.
func TestDetachOfAnOnlyTrackTakesItsAlbumAlong(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	const relMBID = "55555555-5555-5555-5555-555555555555"
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/Solo/01.flac", essence: "e1", content: "c1",
		title: "T1", artist: "Alpha", albumArt: "Alpha", album: "Solo",
		genre: "Rock", year: 2001, mbRelease: relMBID,
	})
	pid := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='T1'"))
	albumPID, rgPID := model.PID(scalarStr(t, st, "SELECT pid FROM album")), model.PID(scalarStr(t, st, "SELECT pid FROM release_group"))
	if err := st.LockEntityFields(ctx, model.MergeAlbum, albumPID, model.Attribution{Source: model.SourceUser}, "mbid"); err != nil {
		t.Fatal(err)
	}

	rep, err := st.DetachItemFromMBIDAlbum(ctx, pid, false)
	if err != nil {
		t.Fatalf("detach: %v", err)
	}
	if want := (model.DetachReport{ItemPID: pid, OldAlbumPID: albumPID, NewAlbumPID: albumPID, NewReleaseGroupPID: rgPID}); *rep != want {
		t.Errorf("report = %+v, want %+v", *rep, want)
	}
	wantKey := identity.AlbumKey("", identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "Solo"), 0, "/lib/Alpha/Solo")
	if got := scalarStr(t, st, "SELECT match_key || ' ' || COALESCE(mbid, '-') || ' ' || pid FROM album"); got != wantKey+" - "+string(albumPID) {
		t.Errorf("album = %q, want the one row keyed %q with no id", got, wantKey)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_curation WHERE entity_type = 'album'"); n != 0 {
		t.Errorf("%d rows about the album's fields are left, want none", n)
	}
	if s, ok := stripOn(t, st, model.OwedAlbumMBID, memberFile(t, st, pid)); !ok || !s.All {
		t.Errorf("album strip = %+v, want the whole tag", s)
	}
	assertVerifyClean(t, st)
}

// TestDetachOfAnOnlyTrackWithNoAlbumTitle: a file tagged with a release id and no album title groups
// on nothing without the id, so its album stays behind empty, for the orphan sweep.
func TestDetachOfAnOnlyTrackWithNoAlbumTitle(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/Solo/01.flac", essence: "e1", content: "c1", title: "T1", artist: "Alpha",
		mbRelease: "55555555-5555-5555-5555-555555555555", mbReleaseGroup: "56565656-5656-5656-5656-565656565656"})
	pid := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='T1'"))
	albumPID := model.PID(scalarStr(t, st, "SELECT pid FROM album"))
	rep, err := st.DetachItemFromMBIDAlbum(context.Background(), pid, false)
	if err != nil {
		t.Fatalf("detach: %v", err)
	}
	if want := (model.DetachReport{ItemPID: pid, OldAlbumPID: albumPID}); *rep != want {
		t.Errorf("report = %+v, want %+v", *rep, want)
	}
	assertVerifyClean(t, st)
}

// TestDetachOfAnOnlyTrackOffALockedAlbum: another program has written another release into the only
// file of an album whose id is locked. The detach takes the album there, lock and all behind it.
func TestDetachOfAnOnlyTrackOffALockedAlbum(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	const was, now = "55555555-5555-5555-5555-555555555555", "57575757-5757-5757-5757-575757575757"
	song := trackSpec{path: "/lib/Alpha/Solo/01.flac", essence: "e1", content: "c1", title: "T1", artist: "Alpha", albumArt: "Alpha", album: "Solo", mbRelease: was}
	putTrack(t, st, lib.ID, song)
	pid := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='T1'"))
	albumPID := model.PID(scalarStr(t, st, "SELECT pid FROM album"))
	if err := st.LockEntityFields(ctx, model.MergeAlbum, albumPID, model.Attribution{Source: model.SourceUser}, "mbid"); err != nil {
		t.Fatal(err)
	}
	song.content, song.mbRelease, song.preserveLocks = "c2", now, true
	putTrack(t, st, lib.ID, song)
	if got := scalarStr(t, st, "SELECT mbid FROM album"); got != was {
		t.Fatalf("the locked album has the id %q; the test's premise is gone", got)
	}
	rep, err := st.DetachItemFromMBIDAlbum(ctx, pid, false)
	if err != nil {
		t.Fatalf("detach: %v", err)
	}
	if rep.NewAlbumPID != albumPID {
		t.Errorf("report = %+v, want album %s to have gone along", rep, albumPID)
	}
	if got := scalarStr(t, st, "SELECT match_key || ' ' || COALESCE(mbid, '-') FROM album WHERE pid = ?", string(albumPID)); got != "mbid:"+now+" "+now {
		t.Errorf("album = %q, want it on the release its file names", got)
	}
	if s, ok := stripOn(t, st, model.OwedAlbumMBID, memberFile(t, st, pid)); ok {
		t.Errorf("album strip = %+v, want none: the file is right", s)
	}
	assertVerifyClean(t, st)
}

// groupKeyedFixture scans a two-track album whose files carry a release-group id but no
// release id, the Picard shape: the album key embeds the group's id, so every re-resolve
// re-pins the member to the group even though the album row itself is heuristic.
func groupKeyedFixture(t *testing.T, rgMBID string) (*Store, *model.Library, int, string) {
	t.Helper()
	st, lib := entityFixture(t)
	for i, title := range []string{"T1", "T2"} {
		putTrack(t, st, lib.ID, trackSpec{
			path: "/lib/Alpha/One/0" + string(rune('1'+i)) + ".flac", essence: "e" + title, content: "c" + title,
			title: title, artist: "Alpha", albumArt: "Alpha", album: "One",
			genre: "Rock", year: 2001, mbReleaseGroup: rgMBID,
		})
	}
	wantKey := identity.AlbumKey("", "mbid:"+rgMBID, 0, "/lib/Alpha/One")
	if k := scalarStr(t, st, "SELECT match_key FROM album"); k != wantKey {
		t.Fatalf("album match_key = %q, want the group-carrying %q", k, wantKey)
	}
	return st, lib, scalarInt(t, st, "SELECT id FROM album"), scalarStr(t, st, "SELECT pid FROM album")
}

// TestDetachMovesReleaseGroupKeyedMember: an album keyed on the group id alone still pins
// its members to MusicBrainz on every re-resolve, so detach applies there too. The freed
// member lands on a chain with no identifier anywhere in it.
func TestDetachMovesReleaseGroupKeyedMember(t *testing.T) {
	t.Parallel()
	const rgMBID = "77777777-7777-7777-7777-777777777777"
	st, _, albumID, albumPID := groupKeyedFixture(t, rgMBID)
	ctx := context.Background()
	pid1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='T1'"))
	pid2 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='T2'"))

	rep, err := st.DetachItemFromMBIDAlbum(ctx, pid1, false)
	if err != nil {
		t.Fatalf("detach: %v", err)
	}

	rgKey := identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "One")
	wantKey := identity.AlbumKey("", rgKey, 0, "/lib/Alpha/One")
	newAlbumID := scalarInt(t, st, "SELECT id FROM album WHERE match_key=?", wantKey)
	if id := memberAlbumID(t, st, pid1); id != newAlbumID {
		t.Errorf("detached member's album = %d, want the heuristic row %d", id, newAlbumID)
	}
	if id := memberAlbumID(t, st, pid2); id != albumID {
		t.Errorf("the other member moved to album %d, want the identified row %d", id, albumID)
	}
	// The group above it is heuristic too: the member left the identified group behind,
	// which is the linkage the detach exists to cut.
	newRGID := scalarInt(t, st, "SELECT release_group_id FROM album WHERE id=?", newAlbumID)
	if k := scalarStr(t, st, "SELECT match_key FROM release_group WHERE id=?", newRGID); k != rgKey {
		t.Errorf("the freed member's release group match_key = %q, want %q", k, rgKey)
	}
	if k := scalarStr(t, st, "SELECT match_key FROM album WHERE id=?", albumID); k !=
		identity.AlbumKey("", "mbid:"+rgMBID, 0, "/lib/Alpha/One") {
		t.Errorf("the album left behind re-keyed to %q, want it untouched", k)
	}
	newRGPID := scalarStr(t, st, "SELECT pid FROM release_group WHERE id=?", newRGID)
	want := model.DetachReport{
		ItemPID: pid1, OldAlbumPID: model.PID(albumPID),
		NewAlbumPID:        model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE id=?", newAlbumID)),
		NewReleaseGroupPID: model.PID(newRGPID),
	}
	if rep == nil || *rep != want {
		t.Errorf("report = %+v, want %+v", rep, want)
	}
	assertVerifyClean(t, st)
}

// TestDetachOfAnOnlyTrackLeavesItsGroup: the only track of an album keyed on its release group's id
// takes the album out of that group into one of its names, whether or not the album holds a release
// id in its column. The group and its other albums keep theirs.
func TestDetachOfAnOnlyTrackLeavesItsGroup(t *testing.T) {
	t.Parallel()
	for _, matched := range []bool{false, true} {
		t.Run(fmt.Sprintf("the album matched %v", matched), func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			ctx := context.Background()
			const rgMBID = "88888888-8888-8888-8888-888888888888"
			for i, title := range []string{"Solo", "Solo (Live)"} {
				putTrack(t, st, lib.ID, trackSpec{path: fmt.Sprintf("/lib/Alpha/%d/01.flac", i), essence: fmt.Sprint("e", i), content: fmt.Sprint("c", i),
					title: fmt.Sprint("T", i), artist: "Alpha", albumArt: "Alpha", album: title, year: 2001, mbReleaseGroup: rgMBID})
			}
			pid := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='T0'"))
			rgPID := scalarStr(t, st, "SELECT pid FROM release_group")
			albumPID := model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE title = 'Solo'"))
			if matched {
				enrichAlbumID(t, st, albumPID, "89898989-8989-8989-8989-898989898989")
			}
			rep, err := st.DetachItemFromMBIDAlbum(ctx, pid, false)
			if err != nil {
				t.Fatalf("detach: %v", err)
			}
			if rep.OldAlbumPID != albumPID || rep.NewAlbumPID != albumPID || string(rep.NewReleaseGroupPID) == rgPID || rep.NewReleaseGroupPID == "" {
				t.Errorf("report = %+v, want album %s out of group %s", rep, albumPID, rgPID)
			}
			if got := scalarStr(t, st, "SELECT COALESCE(al.mbid, '-') || ' ' || rg.match_key FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(albumPID)); got !=
				"- "+identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "Solo") {
				t.Errorf("album and group = %q, want no id and a group of the names", got)
			}
			if got := scalarStr(t, st, "SELECT rg.pid || ' ' || rg.match_key FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.title = 'Solo (Live)'"); got != rgPID+" mbid:"+rgMBID {
				t.Errorf("the other album's group = %q, want %s as it was", got, rgPID)
			}
			if s, ok := stripOn(t, st, model.OwedReleaseGroupMBID, memberFile(t, st, pid)); !ok || !s.All {
				t.Errorf("group strip = %+v, want the whole tag", s)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestDetachRefusesHeuristicAlbum: a member of an album keyed on tags and folder already
// resolves from its own tags, so there is nothing to detach it from, an id enrichment gave
// the release group above it included, which ties no member to the album.
func TestDetachRefusesHeuristicAlbum(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	for i, title := range []string{"T1", "T2"} {
		putTrack(t, st, lib.ID, trackSpec{
			path: "/lib/Alpha/One/0" + string(rune('1'+i)) + ".flac", essence: "e" + title, content: "c" + title,
			title: title, artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock", year: 2001,
		})
	}
	pid := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='T1'"))
	albumID := memberAlbumID(t, st, pid)

	_, err := st.DetachItemFromMBIDAlbum(ctx, pid, false)
	album := model.PID(scalarStr(t, st, "SELECT pid FROM album"))
	group := model.PID(scalarStr(t, st, "SELECT pid FROM release_group"))
	want := model.DetachRefusal{ItemPID: pid, AlbumPID: album, ReleaseGroupPID: group}
	wantRefusal(t, err, model.ReasonDetachNoID, want, album)
	if err := st.ApplyReleaseGroupEnrichment(ctx, model.ReleaseGroupEnrichment{ReleaseGroupID: int64(scalarInt(t, st, "SELECT id FROM release_group")),
		PID: group, Matched: true, MBID: "90909090-9090-4090-8090-909090909090"}); err != nil {
		t.Fatalf("group match: %v", err)
	}
	_, err = st.DetachItemFromMBIDAlbum(ctx, pid, false)
	wantRefusal(t, err, model.ReasonDetachNoID, want, album)
	if strings.Contains(err.Error(), "release group") {
		t.Errorf("refusal = %q, which says a release group holding an id holds none", err)
	}
	if id := memberAlbumID(t, st, pid); id != albumID {
		t.Errorf("the refused detach moved the member to album %d, want %d", id, albumID)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Errorf("album rows after the refusal = %d, want 1", n)
	}
	assertVerifyClean(t, st)
}

// TestDetachRefusesNonTrack: only a track sits on an album chain, so a book is refused
// rather than sent through the track re-resolve.
func TestDetachRefusesNonTrack(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putBook(t, st, lib.ID, bookSpec{
		path: "/lib/Books/Dune/01.m4b", essence: "b1", content: "bc1",
		title: "Dune", author: "Frank Herbert", durationMS: 100,
	})
	pid := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='Dune'"))

	_, err := st.DetachItemFromMBIDAlbum(ctx, pid, false)
	wantRefusal(t, err, model.ReasonDetachNotTrack, model.DetachRefusal{ItemPID: pid})
	assertVerifyClean(t, st)
}

// TestDetachRefusesATrackOnNoAlbum: a track whose tags name no album sits on none.
func TestDetachRefusesATrackOnNoAlbum(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/loose.flac", essence: "e1", content: "c1", title: "T1", artist: "Alpha"})
	pid := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item"))
	_, err := st.DetachItemFromMBIDAlbum(context.Background(), pid, false)
	wantRefusal(t, err, model.ReasonDetachNoAlbum, model.DetachRefusal{ItemPID: pid})
}

// TestDetachRetagRescanReadopts pins both sides of the durability caveat the CLI warns
// about. The detach is a catalog re-resolve, and the file's tags still name the release,
// so a scan that re-resolves entities re-adopts the member. That scan is gated on a
// created, new, relinked, or content-changed file: a byte-identical rescan does not
// re-resolve and leaves the detach standing, while a retag (same essence, new bytes)
// puts the member straight back on the identified album.
func TestDetachRetagRescanReadopts(t *testing.T) {
	t.Parallel()
	const relMBID = "66666666-6666-6666-6666-666666666666"
	st, lib, albumID, _, _, _, pid1, _ := detachFixture(t, relMBID)
	ctx := context.Background()

	if _, err := st.DetachItemFromMBIDAlbum(ctx, pid1, false); err != nil {
		t.Fatalf("detach: %v", err)
	}
	detachedTo := memberAlbumID(t, st, pid1)
	if detachedTo == albumID {
		t.Fatalf("detach left the member on the identified album %d", albumID)
	}

	// A byte-identical re-put: same path, same essence, same content hash. The entity
	// block never runs, so the release id in the file's tags is not consulted.
	member := trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "eT1", content: "cT1",
		title: "T1", artist: "Alpha", albumArt: "Alpha", album: "One",
		genre: "Rock", year: 2001, mbRelease: relMBID,
	}
	putTrack(t, st, lib.ID, member)
	if id := memberAlbumID(t, st, pid1); id != detachedTo {
		t.Errorf("a byte-identical rescan moved the member to album %d, want the detached %d", id, detachedTo)
	}

	// A retag: the same audio essence with different bytes, which is what a tag write
	// leaves behind. That re-resolves, and the file's release id wins again.
	member.content = "cT1-retagged"
	putTrack(t, st, lib.ID, member)
	if id := memberAlbumID(t, st, pid1); id != albumID {
		t.Errorf("after a retag rescan the member sits on album %d, want the identified %d", id, albumID)
	}
	assertVerifyClean(t, st)
}

// memberFile returns the pid of an item's file.
func memberFile(t *testing.T, st *Store, item model.PID) model.PID {
	t.Helper()
	return model.PID(scalarStr(t, st, `SELECT f.pid FROM file f JOIN item_file itf ON itf.file_id = f.id
		JOIN playable_item pi ON pi.id = itf.item_id WHERE pi.pid = ?`, string(item)))
}

// stripOn reads what file's owed row for key strips, and whether it has one.
func stripOn(t *testing.T, st *Store, key string, file model.PID) (model.OwedStrip, bool) {
	t.Helper()
	got, err := st.OwedStrips(context.Background(), key, []model.PID{file})
	if err != nil {
		t.Fatalf("owed strips: %v", err)
	}
	s, ok := got[file]
	return s, ok
}

// TestDetachFinishesAnOwedStrip: a catalog-only detach owes the file the album's release
// id whole, and nothing of a release group that holds no id. Detaching the member again,
// now on an album with no id, is refused unless it strips, when it names where the member
// sits and writes nothing, leaving the strip owed until the write-back lands.
func TestDetachFinishesAnOwedStrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _, _, _, _, _, pid1, _ := detachFixture(t, "4e4e4e4e-4e4e-4e4e-4e4e-4e4e4e4e4e4e")
	rep, err := st.DetachItemFromMBIDAlbum(ctx, pid1, false)
	if err != nil {
		t.Fatalf("detach: %v", err)
	}
	file := memberFile(t, st, pid1)
	owes := func(stage string) {
		t.Helper()
		if s, ok := stripOn(t, st, model.OwedAlbumMBID, file); !ok || !s.All {
			t.Errorf("%s: album strip = %+v, want the whole tag", stage, s)
		}
		if s, ok := stripOn(t, st, model.OwedReleaseGroupMBID, file); ok {
			t.Errorf("%s: release group strip = %+v, want none for a group with no id", stage, s)
		}
	}
	owes("after the detach")

	seq, err := st.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatalf("seq: %v", err)
	}
	_, err = st.DetachItemFromMBIDAlbum(ctx, pid1, false)
	wantRefusal(t, err, model.ReasonDetachStripOwed, model.DetachRefusal{ItemPID: pid1, AlbumPID: rep.NewAlbumPID,
		ReleaseGroupPID: rep.NewReleaseGroupPID}, rep.NewAlbumPID)
	if !strings.Contains(err.Error(), "write-back") {
		t.Errorf("detach again without a strip = %v, want it to say write-back strips it", err)
	}
	again, err := st.DetachItemFromMBIDAlbum(ctx, pid1, true)
	if err != nil {
		t.Fatalf("detach again with a strip: %v", err)
	}
	want := model.DetachReport{ItemPID: pid1, NewAlbumPID: rep.NewAlbumPID, NewReleaseGroupPID: rep.NewReleaseGroupPID}
	if *again != want {
		t.Errorf("report = %+v, want %+v", *again, want)
	}
	if now, _ := st.LatestChangeSeq(ctx); now != seq {
		t.Errorf("change log moved from %d to %d, want nothing written", seq, now)
	}
	owes("after the second detach")
}

// TestDetachLeavesTheTagOfAGroupTheMemberStaysUnder: a member leaving an album keyed on its
// release id stays under a release group that holds its id in its column alone, so its
// file keeps naming that group, and only the album's id is owed.
func TestDetachLeavesTheTagOfAGroupTheMemberStaysUnder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const group = "4f4f4f4f-4f4f-4f4f-4f4f-4f4f4f4f4f4f"
	st, _, _, _, rgID, rgPID, pid1, pid2 := detachFixture(t, "50505050-5050-5050-5050-505050505050")
	if err := st.ApplyReleaseGroupEnrichment(ctx, model.ReleaseGroupEnrichment{
		ReleaseGroupID: int64(rgID), PID: model.PID(rgPID), Matched: true, MBID: group}); err != nil {
		t.Fatalf("group match: %v", err)
	}
	at := int64(scalarInt(t, st, `SELECT updated_at FROM entity_curation
		WHERE entity_type = 'release_group' AND entity_id = ? AND field = 'mbid'`, rgID))
	for _, item := range []model.PID{pid1, pid2} {
		if err := st.SettleEnrichmentWrite(ctx, memberFile(t, st, item), 0, 0, at); err != nil {
			t.Fatalf("settle the group's write: %v", err)
		}
	}
	rep, err := st.DetachItemFromMBIDAlbum(ctx, pid1, false)
	if err != nil {
		t.Fatalf("detach: %v", err)
	}
	if rep.NewReleaseGroupPID != model.PID(rgPID) {
		t.Fatalf("report = %+v, want the member still under %s", rep, rgPID)
	}
	file := memberFile(t, st, pid1)
	if s, ok := stripOn(t, st, model.OwedAlbumMBID, file); !ok || !s.All {
		t.Errorf("album strip = %+v, want the whole tag", s)
	}
	if s, ok := stripOn(t, st, model.OwedReleaseGroupMBID, file); ok {
		t.Errorf("release group strip = %+v, want none: the member stays under the group", s)
	}
	assertVerifyClean(t, st)
}

// TestDetachRefusesAMemberItsOwnTagsKeepOnTheAlbum: an album holding its id in its column
// alone, as enrichment leaves one, is where its members' own tags and folder put them, so
// detaching one would move nothing and owe nothing. That is refused, naming the album's
// clear. A member whose own file's id adopted it from another folder does leave, and owes
// the album's id.
func TestDetachRefusesAMemberItsOwnTagsKeepOnTheAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release = "51525152-5152-5152-5152-515251525152"
	st, album, _ := twoUntaggedMembers(t)
	enrichAlbumID(t, st, album, release)
	pid1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title = 'T1'"))
	seq, err := st.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatalf("seq: %v", err)
	}
	_, err = st.DetachItemFromMBIDAlbum(ctx, pid1, false)
	wantRefusal(t, err, model.ReasonDetachOwnTags, model.DetachRefusal{ItemPID: pid1, AlbumPID: album,
		ReleaseGroupPID: model.PID(scalarStr(t, st, "SELECT pid FROM release_group")), Holder: model.MergeAlbum}, album)
	if now, _ := st.LatestChangeSeq(ctx); now != seq {
		t.Errorf("change log moved from %d to %d, want nothing written", seq, now)
	}
	if n := owedRowCount(t, st, model.OwedAlbumMBID) + owedRowCount(t, st, model.OwedReleaseGroupMBID); n != 0 {
		t.Errorf("owed id rows = %d, want none", n)
	}

	libID := int64(scalarInt(t, st, "SELECT id FROM library"))
	putTrack(t, st, libID, trackSpec{
		path: "/lib/Alpha/Bonus/01.flac", essence: "eT3", content: "cT3",
		title: "T3", artist: "Alpha", albumArt: "Alpha", album: "One", durationMS: 100, mbRelease: release,
	})
	adopted := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title = 'T3'"))
	if got := scalarStr(t, st, `SELECT a.pid FROM album a JOIN track t ON t.album_id = a.id
		JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?`, string(adopted)); got != string(album) {
		t.Fatalf("the file naming the id sits on %s, want it adopted onto %s", got, album)
	}
	rep, err := st.DetachItemFromMBIDAlbum(ctx, adopted, false)
	if err != nil {
		t.Fatalf("detach the adopted member: %v", err)
	}
	if rep.OldAlbumPID != album || rep.NewAlbumPID == album {
		t.Errorf("report = %+v, want the member moved off %s", rep, album)
	}
	if s, ok := stripOn(t, st, model.OwedAlbumMBID, memberFile(t, st, adopted)); !ok || !s.All {
		t.Errorf("album strip = %+v, want the whole tag", s)
	}
	assertVerifyClean(t, st)
}

// TestDetachOwesTheEnrichedIDOnlyWhereItWasWritten: a member leaving an album keyed on its
// release group's id owes that id, which its file names. The release id enrichment matched
// for the album is owed only once its tag write reached the file, the first member's here.
func TestDetachOwesTheEnrichedIDOnlyWhereItWasWritten(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release, group = "53545354-5354-5354-5354-535453545354", "55565556-5556-5556-5556-555655565556"
	st, lib, _, albumPID := groupKeyedFixture(t, group)
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/03.flac", essence: "eT3", content: "cT3", title: "T3", artist: "Alpha", albumArt: "Alpha",
		album: "One", genre: "Rock", year: 2001, mbReleaseGroup: group,
	})
	at := enrichAlbumID(t, st, model.PID(albumPID), release)
	pid1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title = 'T1'"))
	pid2 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title = 'T2'"))
	if err := st.SettleEnrichmentWrite(ctx, memberFile(t, st, pid1), 0, at, 0); err != nil {
		t.Fatalf("settle the write: %v", err)
	}
	writeReleaseIDs(t, st, memberFile(t, st, pid1), model.ReleaseIDs{Release: release, Group: group})
	for _, c := range []struct {
		item  model.PID
		album bool
	}{{pid1, true}, {pid2, false}} {
		if _, err := st.DetachItemFromMBIDAlbum(ctx, c.item, false); err != nil {
			t.Fatalf("detach %s: %v", c.item, err)
		}
		file := memberFile(t, st, c.item)
		if s, ok := stripOn(t, st, model.OwedAlbumMBID, file); ok != c.album || ok && !s.All {
			t.Errorf("%s: album strip = %+v (owed %t), want owed %t", c.item, s, ok, c.album)
		}
		if s, ok := stripOn(t, st, model.OwedReleaseGroupMBID, file); !ok || !s.All {
			t.Errorf("%s: release group strip = %+v, want the whole tag", c.item, s)
		}
	}
	assertVerifyClean(t, st)
}

// TestDetachRefusesAMemberAMergeFoldsBackOntoTheAlbum: a member of an album a merge folded
// into another lands back on the survivor by the fold, so a detach would move nothing and
// owe nothing. That is refused, naming the folds.
func TestDetachRefusesAMemberAMergeFoldsBackOntoTheAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	for _, f := range []struct{ path, title string }{
		{"/lib/Alpha/One/01.flac", "T1"}, {"/lib/Alpha/One/02.flac", "T2"}, {"/lib/Alpha/One Bonus/01.flac", "T3"},
	} {
		putTrack(t, st, lib.ID, trackSpec{path: f.path, essence: "e" + f.title, content: "c" + f.title, title: f.title,
			artist: "Alpha", albumArt: "Alpha", album: "One", durationMS: 100})
	}
	survivor := model.PID(scalarStr(t, st, `SELECT a.pid FROM album a JOIN track t ON t.album_id = a.id
		JOIN playable_item pi ON pi.id = t.item_id WHERE pi.title = 'T1'`))
	loser := model.PID(scalarStr(t, st, `SELECT a.pid FROM album a JOIN track t ON t.album_id = a.id
		JOIN playable_item pi ON pi.id = t.item_id WHERE pi.title = 'T3'`))
	if survivor == loser {
		t.Fatalf("both folders sit on album %s, want two albums", survivor)
	}
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, survivor, loser); err != nil {
		t.Fatalf("merge: %v", err)
	}
	enrichAlbumID(t, st, survivor, "57585758-5758-5758-5758-575857585758")
	bonus := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title = 'T3'"))
	seq, err := st.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatalf("seq: %v", err)
	}
	_, err = st.DetachItemFromMBIDAlbum(ctx, bonus, false)
	wantRefusal(t, err, model.ReasonDetachFolded, model.DetachRefusal{ItemPID: bonus, AlbumPID: survivor, Holder: model.MergeAlbum,
		ReleaseGroupPID: model.PID(scalarStr(t, st, "SELECT rg.pid FROM release_group rg JOIN album a ON a.release_group_id = rg.id WHERE a.pid = ?", string(survivor)))}, survivor)
	if now, _ := st.LatestChangeSeq(ctx); now != seq {
		t.Errorf("change log moved from %d to %d, want nothing written", seq, now)
	}
	if n := owedRowCount(t, st, model.OwedAlbumMBID) + owedRowCount(t, st, model.OwedReleaseGroupMBID); n != 0 {
		t.Errorf("owed id rows = %d, want none", n)
	}
	assertVerifyClean(t, st)
}

// TestDetachPaysAStripWhereItsOwnTagsKeepTheMember: a catalog-only clear of the release
// group id the files name re-keys their album, which holds enrichment's release id in its
// column alone, onto the key the members' own tags make. A member there cannot be detached,
// but its file still owes the group's strip: a detach with the strip takes off only that,
// and one without says to strip it.
func TestDetachPaysAStripWhereItsOwnTagsKeepTheMember(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release, group = "63646364-6364-6364-6364-636463646364", "65666566-6566-6566-6566-656665666566"
	st, lib, _, albumPID := groupKeyedFixture(t, group)
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/03.flac", essence: "eT3", content: "cT3", title: "T3", artist: "Alpha", albumArt: "Alpha",
		album: "One", genre: "Rock", year: 2001, mbReleaseGroup: group,
	})
	enrichAlbumID(t, st, model.PID(albumPID), release)
	clearEntityMBID(t, st, model.MergeReleaseGroup, entityPIDByCol(t, st, "release_group", "match_key", "mbid:"+group))
	pid1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title = 'T1'"))
	if s, ok := stripOn(t, st, model.OwedReleaseGroupMBID, memberFile(t, st, pid1)); !ok || !slices.Equal(s.Values, []string{group}) {
		t.Fatalf("group strip after the clear = %+v (owed %t), want the group's id", s, ok)
	}
	seq, err := st.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatalf("seq: %v", err)
	}
	if _, err := st.DetachItemFromMBIDAlbum(ctx, pid1, false); waxerr.ReasonOf(err) != model.ReasonDetachStripOwed || !strings.Contains(err.Error(), "write-back") {
		t.Fatalf("detach without the strip = %v, want it refused for the strip it owes, naming write-back", err)
	}
	rep, err := st.DetachItemFromMBIDAlbum(ctx, pid1, true)
	if err != nil {
		t.Fatalf("detach with the strip: %v", err)
	}
	sits := model.PID(scalarStr(t, st, `SELECT a.pid FROM album a JOIN track t ON t.album_id = a.id
		JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?`, string(pid1)))
	if rep.OldAlbumPID != "" || rep.NewAlbumPID != sits {
		t.Errorf("report = %+v, want no album left and the member still on %s", rep, sits)
	}
	if now, _ := st.LatestChangeSeq(ctx); now != seq {
		t.Errorf("change log moved from %d to %d, want nothing written", seq, now)
	}
}

// TestDetachOfAMatchedSingleUndoesTheMatch: the only member of an album holding its id in its column
// alone, whose file names nothing, has the album give the id up and owes no strip.
func TestDetachOfAMatchedSingleUndoesTheMatch(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/Single/01.flac", essence: "e1", content: "c1", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "Single", durationMS: 100})
	album := model.PID(scalarStr(t, st, "SELECT pid FROM album"))
	enrichAlbumID(t, st, album, "67686768-6768-6768-6768-676867686768")
	pid := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item"))
	rep, err := st.DetachItemFromMBIDAlbum(context.Background(), pid, false)
	if err != nil {
		t.Fatalf("detach: %v", err)
	}
	if rep.OldAlbumPID != album || rep.NewAlbumPID != album {
		t.Errorf("report = %+v, want album %s left and kept", rep, album)
	}
	if got := scalarStr(t, st, "SELECT COALESCE(mbid, '-') || ' ' || (SELECT COUNT(*) FROM entity_curation) || ' ' || (SELECT COUNT(*) FROM file_diagnostic WHERE strip <> '') FROM album"); got != "- 0 0" {
		t.Errorf("id, rows about it and strips = %q, want none of each", got)
	}
	assertVerifyClean(t, st)
}

// TestDetachPastAFoldOfNames: a song tied to its album by the release its file names has names that
// are folded into the album as well, as an edit leaves them. A fold for the song alone goes with it.
// One that another song of its folder rests on leads it back, and the refusal blames no merge.
func TestDetachPastAFoldOfNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("another song rests on it %v", shared), func(t *testing.T) {
			t.Parallel()
			st, lib, albumID, albumPID, _, rgPID, _, _ := detachFixture(t, "4c4c4c4c-4c4c-4c4c-4c4c-4c4c4c4c4c4c")
			song := trackSpec{path: "/lib/Beta/Solo/01.flac", essence: "e3", content: "c3", title: "T3", artist: "Beta", albumArt: "Beta", album: "Solo", mbRelease: "4c4c4c4c-4c4c-4c4c-4c4c-4c4c4c4c4c4c"}
			putTrack(t, st, lib.ID, song)
			key := identity.AlbumKey("", identity.ReleaseGroupKey("", identity.MatchKey("Beta"), "Solo"), 0, "/lib/Beta/Solo")
			if _, err := st.wdb().ExecContext(ctx, "INSERT INTO entity_fold(entity_type, key, entity_pid, created_at, name, named) VALUES ('album', ?, ?, 1, 'Solo', 1)", key, albumPID); err != nil {
				t.Fatal(err)
			}
			if shared {
				song.path, song.essence, song.content, song.title, song.mbRelease = "/lib/Beta/Solo/02.flac", "e4", "c4", "T4", ""
				putTrack(t, st, lib.ID, song)
			}
			pid := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='T3'"))
			if got := memberAlbumID(t, st, pid); got != albumID {
				t.Fatalf("the song is on album %d; the test's premise is gone", got)
			}
			rep, err := st.DetachItemFromMBIDAlbum(ctx, pid, false)
			if shared {
				wantRefusal(t, err, model.ReasonDetachFolded, model.DetachRefusal{ItemPID: pid, AlbumPID: model.PID(albumPID), ReleaseGroupPID: model.PID(rgPID), Holder: model.MergeAlbum}, model.PID(albumPID))
				if strings.Contains(err.Error(), "merge") {
					t.Errorf("refusal %q blames a merge, where there was none", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := scalarStr(t, st, "SELECT match_key FROM album WHERE pid = ?", string(rep.NewAlbumPID)); got != key {
				t.Errorf("the song landed on %q, want an album of its names", got)
			}
			if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_fold"); n != 0 {
				t.Errorf("%d folds are left, want none", n)
			}
			assertVerifyClean(t, st)
		})
	}
}
