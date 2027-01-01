package sqlite

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
	"github.com/colespringer/waxbin/waxerr"
)

func bucketByDisplay(r *read.FacetResult, display string) (read.Bucket, bool) {
	for _, b := range r.Buckets {
		if b.Display == display {
			return b, true
		}
	}
	return read.Bucket{}, false
}

func TestFacetByGenre(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/1.flac", essence: "e1", content: "c1", title: "A", artist: "X", album: "Al", genre: "Rock; Pop"})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/2.flac", essence: "e2", content: "c2", title: "B", artist: "Y", album: "Bl", genre: "Rock"})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/3.flac", essence: "e3", content: "c3", title: "C", artist: "Z", album: "Cl", genre: ""})

	res, err := st.Facet(ctx, query.New(query.EntityItems).Build(), read.GroupGenre, "", 0, "")
	if err != nil {
		t.Fatalf("facet: %v", err)
	}
	rock, ok := bucketByDisplay(res, "Rock")
	if !ok || rock.Count != 2 {
		t.Errorf("Rock bucket = %+v, want count 2", rock)
	}
	if rock.EntityPID == "" {
		t.Error("genre bucket should carry the entity pid for drilldown")
	}
	pop, ok := bucketByDisplay(res, "Pop")
	if !ok || pop.Count != 1 {
		t.Errorf("Pop bucket = %+v, want count 1", pop)
	}
	noGenre, ok := bucketByDisplay(res, read.NoGenre)
	if !ok || noGenre.Count != 1 || !noGenre.IsUnknown {
		t.Errorf("No-Genre bucket = %+v, want count 1 + unknown", noGenre)
	}
}

func TestFacetByArtistUnknownBucket(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/1.flac", essence: "e1", content: "c1", title: "A", artist: "Radiohead", album: "OK"})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/2.flac", essence: "e2", content: "c2", title: "B", artist: "", album: ""})

	res, err := st.Facet(ctx, query.New(query.EntityItems).Build(), read.GroupArtist, "", 0, "")
	if err != nil {
		t.Fatalf("facet: %v", err)
	}
	if b, ok := bucketByDisplay(res, "Radiohead"); !ok || b.Count != 1 {
		t.Errorf("Radiohead bucket = %+v, want count 1", b)
	}
	if b, ok := bucketByDisplay(res, read.UnknownArtist); !ok || b.Count != 1 || !b.IsUnknown {
		t.Errorf("Unknown-Artist bucket = %+v, want count 1 + unknown", b)
	}
}

func TestFacetByAlbum(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/1.flac", essence: "e1", content: "c1", title: "A", artist: "X", album: "First"})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/2.flac", essence: "e2", content: "c2", title: "B", artist: "X", album: "First"})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/3.flac", essence: "e3", content: "c3", title: "C", artist: "Y", album: "Second"})
	// A book is track-only-absent (no t.album_id), so it lands in [Non-Album].
	putBook(t, st, lib.ID, bookSpec{path: "/lib/book.m4b", essence: "be1", content: "bc1", title: "Memoir", author: "Author", durationMS: 100})

	res, err := st.Facet(ctx, query.New(query.EntityItems).Build(), read.GroupAlbum, "", 0, "")
	if err != nil {
		t.Fatalf("facet album: %v", err)
	}
	first, ok := bucketByDisplay(res, "First")
	if !ok || first.Count != 2 {
		t.Errorf("First bucket = %+v, want count 2", first)
	}
	if first.EntityPID == "" {
		t.Error("album bucket should carry the entity pid for drilldown")
	}
	if b, ok := bucketByDisplay(res, "Second"); !ok || b.Count != 1 {
		t.Errorf("Second bucket = %+v, want count 1", b)
	}
	if b, ok := bucketByDisplay(res, read.NonAlbum); !ok || b.Count != 1 || !b.IsUnknown {
		t.Errorf("Non-Album bucket = %+v, want count 1 + unknown (the book)", b)
	}

	// Drilldown: the bucket's EntityPID pairs with the album_pid query field and
	// returns exactly that album's tracks, whose item-view AlbumPID matches.
	items, err := st.QueryItems(ctx, query.New(query.EntityItems).
		Where("album_pid", query.OpIs, string(first.EntityPID)).Build(), "")
	if err != nil {
		t.Fatalf("album drilldown: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("album drilldown returned %d items, want the 2 First tracks", len(items))
	}
	for _, it := range items {
		if it.Album != "First" {
			t.Errorf("drilldown item album = %q, want First", it.Album)
		}
		if it.AlbumPID != first.EntityPID {
			t.Errorf("drilldown item AlbumPID = %s, want the bucket pid %s", it.AlbumPID, first.EntityPID)
		}
	}
}

// detachReleaseGroup clears one album's release group, the state a scan never
// produces on its own (resolveAlbumChain always chains an album to a group) but the
// schema explicitly allows: album.release_group_id is nullable with
// ON DELETE SET NULL, so a merged or GC'd group leaves exactly this behind. It is
// what separates [No Release Group] from [Non-Album].
func detachReleaseGroup(t *testing.T, st *Store, albumTitle string) {
	t.Helper()
	res, err := st.wdb().ExecContext(context.Background(),
		"UPDATE album SET release_group_id = NULL WHERE title = ?", albumTitle)
	if err != nil {
		t.Fatalf("detach release group from %q: %v", albumTitle, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		t.Fatalf("no album titled %q to detach", albumTitle)
	}
}

// TestFacetByReleaseGroup covers the dimension above album: its buckets, the two
// distinct unknown states it has to keep apart, and the drilldown through
// release_group_pid that a bucket's EntityPID is for.
func TestFacetByReleaseGroup(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	// Two editions of one record: same album artist and album title, different
	// folders, so they are two albums under one release group.
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/cd/1.flac", essence: "e1", content: "c1",
		title: "A", artist: "X", albumArt: "X", album: "Kid A"})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/vinyl/2.flac", essence: "e2", content: "c2",
		title: "B", artist: "X", albumArt: "X", album: "Kid A"})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/other/3.flac", essence: "e3", content: "c3",
		title: "C", artist: "Y", albumArt: "Y", album: "Insides"})
	// A track on an album that has no release group, which is not the same state as
	// having no album.
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/orphan/4.flac", essence: "e4", content: "c4",
		title: "D", artist: "Z", albumArt: "Z", album: "Orphan"})
	detachReleaseGroup(t, st, "Orphan")
	// A book has no track row at all, so it lands in the same unknown bucket.
	putBook(t, st, lib.ID, bookSpec{path: "/lib/book.m4b", essence: "be1", content: "bc1",
		title: "Memoir", author: "Author", durationMS: 100})
	// An episode is excluded from the dimension entirely (kindWhere), like every
	// other music dimension.
	putFeed(t, st, "http://cast.example/f", "Ep1")

	res, err := st.Facet(ctx, query.New(query.EntityItems).Build(), read.GroupReleaseGroup, "", 0, "")
	if err != nil {
		t.Fatalf("facet releaseGroup: %v", err)
	}
	kidA, ok := bucketByDisplay(res, "Kid A")
	if !ok || kidA.Count != 2 {
		t.Fatalf("Kid A bucket = %+v, want count 2 (both editions under one group)", kidA)
	}
	if kidA.EntityPID == "" {
		t.Error("release group bucket should carry the entity pid for drilldown")
	}
	if b, ok := bucketByDisplay(res, "Insides"); !ok || b.Count != 1 {
		t.Errorf("Insides bucket = %+v, want count 1", b)
	}
	// The group-less track and the book share the unknown bucket; the episode is not
	// in the dimension at all.
	if b, ok := bucketByDisplay(res, read.NoReleaseGroup); !ok || b.Count != 2 || !b.IsUnknown {
		t.Errorf("%s bucket = %+v, want count 2 + unknown (the group-less track and the book)",
			read.NoReleaseGroup, b)
	}
	if _, ok := bucketByDisplay(res, "Cast"); ok {
		t.Error("the episode's feed leaked into the release-group dimension")
	}

	// Drilldown: the bucket's EntityPID pairs with release_group_pid and returns
	// exactly the bucket's count, whose item views carry the same handle.
	items, err := st.QueryItems(ctx, query.New(query.EntityItems).
		Where("release_group_pid", query.OpIs, string(kidA.EntityPID)).Build(), "")
	if err != nil {
		t.Fatalf("release group drilldown: %v", err)
	}
	if len(items) != kidA.Count {
		t.Fatalf("drilldown returned %d items, want the bucket's %d", len(items), kidA.Count)
	}
	for _, it := range items {
		if it.ReleaseGroupPID != kidA.EntityPID {
			t.Errorf("drilldown item ReleaseGroupPID = %s, want the bucket pid %s",
				it.ReleaseGroupPID, kidA.EntityPID)
		}
	}
	// isMissing is the complement over the whole dimension plus the episode, since a
	// NULL release_group_id covers no album, no group, and not a track.
	if n := countWhere(t, st, "release_group_pid", query.OpIsMissing, nil); n != 3 {
		t.Errorf("release_group_pid isMissing = %d, want 3 (the group-less track, the book, the episode)", n)
	}
}

func TestFacetByYearAndKind(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/1.flac", essence: "e1", content: "c1", title: "A", artist: "X", album: "Al", year: 1997})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/2.flac", essence: "e2", content: "c2", title: "B", artist: "Y", album: "Bl", year: 1997})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/3.flac", essence: "e3", content: "c3", title: "C", artist: "Z", album: "Cl"}) // no year

	res, err := st.Facet(ctx, query.New(query.EntityItems).Build(), read.GroupYear, "", 0, "")
	if err != nil {
		t.Fatalf("facet year: %v", err)
	}
	if b, ok := bucketByDisplay(res, "1997"); !ok || b.Count != 2 {
		t.Errorf("1997 bucket = %+v, want count 2", b)
	}
	if b, ok := bucketByDisplay(res, read.UnknownYear); !ok || b.Count != 1 {
		t.Errorf("Unknown-Year bucket = %+v, want count 1", b)
	}

	kindRes, err := st.Facet(ctx, query.New(query.EntityItems).Build(), read.GroupKind, "", 0, "")
	if err != nil {
		t.Fatalf("facet kind: %v", err)
	}
	if b, ok := bucketByDisplay(kindRes, string(model.KindTrack)); !ok || b.Count != 3 {
		t.Errorf("track kind bucket = %+v, want count 3", b)
	}
}

func TestFacetHonorsFilter(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/1.flac", essence: "e1", content: "c1", title: "A", artist: "X", album: "Al", genre: "Rock", year: 2000})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/2.flac", essence: "e2", content: "c2", title: "B", artist: "Y", album: "Bl", genre: "Rock", year: 1990})

	q := query.New(query.EntityItems).Where("year", query.OpGte, 2000).Build()
	res, err := st.Facet(ctx, q, read.GroupGenre, "", 0, "")
	if err != nil {
		t.Fatalf("facet: %v", err)
	}
	rock, ok := bucketByDisplay(res, "Rock")
	if !ok || rock.Count != 1 {
		t.Errorf("filtered Rock bucket = %+v, want count 1 (year>=2000)", rock)
	}
}

// playlistFacetFixture seeds the shape the owner-scoped facet has to get right: the
// default user's private "Mine" holds A twice plus B, bob owns a shared "BobShared"
// (B) and a private "BobPrivate" (C), and D sits in no playlist at all.
func playlistFacetFixture(t *testing.T) (st *Store, bob *model.User, mine, bobShared, bobPrivate model.PID) {
	t.Helper()
	st, lib := entityFixture(t)
	ctx := context.Background()
	a := putTrack(t, st, lib.ID, trackSpec{path: "/lib/a.flac", essence: "ea", content: "ca", title: "A", artist: "X", album: "Al"}).ItemPID
	b := putTrack(t, st, lib.ID, trackSpec{path: "/lib/b.flac", essence: "eb", content: "cb", title: "B", artist: "X", album: "Al"}).ItemPID
	c := putTrack(t, st, lib.ID, trackSpec{path: "/lib/c.flac", essence: "ec", content: "cc", title: "C", artist: "X", album: "Al"}).ItemPID
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/d.flac", essence: "ed", content: "cd", title: "D", artist: "X", album: "Al"})

	bob, err := st.CreateUser(ctx, "bob")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	mkList := func(name string, owner model.PID, vis model.PlaylistVisibility, items ...model.PID) model.PID {
		t.Helper()
		pid, err := st.CreatePlaylist(ctx, name, "", owner, model.PlaylistStatic, vis, nil)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if err := st.AddPlaylistItems(ctx, pid, items); err != nil {
			t.Fatalf("add to %s: %v", name, err)
		}
		return pid
	}
	// A held twice, so the COUNT(DISTINCT pi.id) contract has something to bite on.
	mine = mkList("Mine", "", model.VisibilityPrivate, a, a, b)
	bobShared = mkList("BobShared", bob.PID, model.VisibilityShared, b)
	bobPrivate = mkList("BobPrivate", bob.PID, model.VisibilityPrivate, c)
	return st, bob, mine, bobShared, bobPrivate
}

func TestFacetByPlaylist(t *testing.T) {
	t.Parallel()
	st, _, mine, bobShared, _ := playlistFacetFixture(t)
	ctx := context.Background()

	res, err := st.Facet(ctx, query.New(query.EntityItems).Build(), read.GroupPlaylist, "", 0, "")
	if err != nil {
		t.Fatalf("facet playlist: %v", err)
	}
	// A sits at two positions and counts once: COUNT(DISTINCT pi.id), not entries.
	if b, ok := bucketByDisplay(res, "Mine"); !ok || b.Count != 2 || b.EntityPID != mine {
		t.Errorf("Mine bucket = %+v, want count 2 keyed by its pid (A is held twice)", b)
	}
	if b, ok := bucketByDisplay(res, "BobShared"); !ok || b.Count != 1 || b.EntityPID != bobShared {
		t.Errorf("BobShared bucket = %+v, want count 1", b)
	}
	if b, ok := bucketByDisplay(res, "BobPrivate"); ok {
		t.Errorf("BobPrivate bucket = %+v, want none (another user's private list)", b)
	}
	if len(res.Buckets) != 2 {
		t.Errorf("buckets = %+v, want just Mine and BobShared", res.Buckets)
	}
	for _, b := range res.Buckets {
		if b.IsUnknown {
			t.Errorf("unexpected unknown bucket %+v: the dimension has none, so D is absent "+
				"rather than bucketed", b)
		}
		if b.EntityPID == "" {
			t.Errorf("bucket %+v carries no EntityPID", b)
		}
	}
}

// TestFacetByPlaylistBucketSetVariesByUser is the property no other dimension has:
// the same query faceted by the same dimension returns a different bucket set per
// caller.
func TestFacetByPlaylistBucketSetVariesByUser(t *testing.T) {
	t.Parallel()
	st, bob, _, bobShared, bobPrivate := playlistFacetFixture(t)
	ctx := context.Background()
	all := query.New(query.EntityItems).Build()

	res, err := st.Facet(ctx, all, read.GroupPlaylist, "", 0, bob.PID)
	if err != nil {
		t.Fatalf("facet as bob: %v", err)
	}
	if b, ok := bucketByDisplay(res, "BobPrivate"); !ok || b.Count != 1 || b.EntityPID != bobPrivate {
		t.Errorf("BobPrivate bucket as bob = %+v, want count 1", b)
	}
	if b, ok := bucketByDisplay(res, "BobShared"); !ok || b.EntityPID != bobShared {
		t.Errorf("BobShared bucket as bob = %+v, want its own list", b)
	}
	if _, ok := bucketByDisplay(res, "Mine"); ok {
		t.Error("bob sees the default user's private Mine bucket")
	}

	if _, err := st.Facet(ctx, all, read.GroupPlaylist, "", 0, model.PID("no-such-user")); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("facet for an unknown user = %v, want CodeNotFound", err)
	}
}

func TestFacetByPlaylistExcludesSmart(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/a.flac", essence: "ea", content: "ca", title: "A", artist: "X", album: "Al"})
	rule := query.New(query.EntityItems).Where("artist", query.OpIs, "X").Build()
	if _, err := st.CreatePlaylist(ctx, "Smart", "", "", model.PlaylistSmart, "", &rule); err != nil {
		t.Fatalf("create smart: %v", err)
	}

	res, err := st.Facet(ctx, query.New(query.EntityItems).Build(), read.GroupPlaylist, "", 0, "")
	if err != nil {
		t.Fatalf("facet playlist: %v", err)
	}
	if len(res.Buckets) != 0 {
		t.Errorf("buckets = %+v, want none: a smart playlist stores no membership rows", res.Buckets)
	}
}

// TestFacetByPlaylistWithUserFilter is the arg-ordering assertion for the second
// dimension with joinArgs: the user id binds twice, once for the play_state join and
// once for the visibility clause, and the WHERE args follow. Any swap makes the
// visibility clause test a non-id and the facet comes back empty or wrong.
func TestFacetByPlaylistWithUserFilter(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	a := putTrack(t, st, lib.ID, trackSpec{path: "/lib/a.flac", essence: "ea", content: "ca", title: "A", artist: "X", album: "Al"}).ItemPID
	b := putTrack(t, st, lib.ID, trackSpec{path: "/lib/b.flac", essence: "eb", content: "cb", title: "B", artist: "X", album: "Al"}).ItemPID

	bob, err := st.CreateUser(ctx, "bob")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	pl, err := st.CreatePlaylist(ctx, "Bobs", "", bob.PID, model.PlaylistStatic, model.VisibilityPrivate, nil)
	if err != nil {
		t.Fatalf("create playlist: %v", err)
	}
	if err := st.AddPlaylistItems(ctx, pl, []model.PID{a, b}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := st.SetStar(ctx, bob.PID, a, true, nil); err != nil {
		t.Fatalf("star: %v", err)
	}

	q := query.New(query.EntityItems).
		Where("starred", query.OpIs, 1).
		Where("kind", query.OpIs, "track").Build()
	res, err := st.Facet(ctx, q, read.GroupPlaylist, "", 0, bob.PID)
	if err != nil {
		t.Fatalf("facet: %v", err)
	}
	if bk, ok := bucketByDisplay(res, "Bobs"); !ok || bk.Count != 1 {
		t.Fatalf("Bobs bucket = %+v, want count 1 (only A is starred); arg order likely wrong", bk)
	}
	if len(res.Buckets) != 1 {
		t.Errorf("buckets = %+v, want just Bobs:1", res.Buckets)
	}
}

// TestFacetByPlaylistDrivesFromPlaylistItem pins the plan the dimension is cheap
// because of: the drive is playlist_item, not playable_item. The invariant holds
// without statistics, which is what production and every fixture run with, and it is
// what a flip to LEFT JOIN would break. SCAN fpl is deliberately not asserted: it
// appears only after ANALYZE.
func TestFacetByPlaylistDrivesFromPlaylistItem(t *testing.T) {
	t.Parallel()
	st, _, _, _, _ := playlistFacetFixture(t)
	fm, ok := fieldMapFor(query.EntityItems)
	if !ok {
		t.Fatal("no field map for items")
	}
	c, err := query.Compile(query.New(query.EntityItems).Build(), fm)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	spec, ok := facetSpecFor(read.GroupPlaylist, 1)
	if !ok {
		t.Fatal("no playlist facet spec")
	}
	stmt := "SELECT " + spec.keyExpr + ", " + spec.display + ", COUNT(DISTINCT pi.id)" +
		itemJoins + spec.join + " WHERE 1=1 GROUP BY " + spec.groupBy
	args := append(append([]any{}, spec.joinArgs...), c.Args...)
	plan := explainPlan(t, st, stmt, args...)
	if !strings.Contains(plan, "SCAN fpli") {
		t.Errorf("the playlist facet no longer drives off playlist_item:\n%s", plan)
	}
	if strings.Contains(plan, "SCAN pi") {
		t.Errorf("the playlist facet scans playable_item, which is the cost this dimension "+
			"exists to avoid (a LEFT JOIN would do this):\n%s", plan)
	}
}

// TestFacetSpecUserScopedMatchesFlag keeps read.GroupBy.UserScoped honest against the
// specs it describes. Without it a future user-scoped dimension that forgets the flag
// would silently bind userID = 0 and return an empty bucket set instead of an error,
// and the read package's own test cannot see the specs.
func TestFacetSpecUserScopedMatchesFlag(t *testing.T) {
	t.Parallel()
	for _, g := range read.GroupBys() {
		zero, ok := facetSpecFor(g, 0)
		if !ok {
			t.Fatalf("no spec for %s", g)
		}
		one, _ := facetSpecFor(g, 1)
		differs := !reflect.DeepEqual(zero, one)
		if differs != g.UserScoped() {
			t.Errorf("%s: spec varies with the user id = %v, but UserScoped() = %v",
				g, differs, g.UserScoped())
		}
	}
}

func TestFacetRejectsBadGroupBy(t *testing.T) {
	t.Parallel()
	st, _ := entityFixture(t)
	if _, err := st.Facet(context.Background(), query.New(query.EntityItems).Build(), read.GroupBy("bogus"), "", 0, ""); err == nil {
		t.Fatal("expected an error for an unsupported group-by")
	}
	if _, err := st.Facet(context.Background(), query.New(query.EntityItems).Build(), read.GroupGenre, "bogus", 0, ""); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("unsupported facet order = %v, want CodeInvalid", err)
	}
}

// orderLimitFixture catalogs genres of deliberately unequal size with two of them
// tied, so both facet orders have something to distinguish: counts 3, 2, 2, 1, with
// the tied pair adjacent in collation order.
func orderLimitFixture(t *testing.T) (*Store, *model.Library) {
	st, lib := entityFixture(t)
	genres := []string{"Rock", "Rock", "Rock", "Ambient", "Ambient", "Blues", "Blues", "Country"}
	for i, g := range genres {
		n := string(rune('a' + i))
		putTrack(t, st, lib.ID, trackSpec{
			path: "/lib/" + n + ".flac", essence: "e" + n, content: "c" + n,
			title: "T" + n, artist: "X", album: "Al", genre: g,
		})
	}
	return st, lib
}

// TestFacetCountOrderAndLimit pins the top-N shelf: count order is descending by
// bucket size with ties left in collation order (so the result is deterministic, not
// whatever the grouping produced), and limit truncates that order without reshaping
// it. The tied pair is the load-bearing case; without the collation tiebreak the two
// could swap between runs.
func TestFacetCountOrderAndLimit(t *testing.T) {
	t.Parallel()
	st, _ := orderLimitFixture(t)
	ctx := context.Background()
	all := query.New(query.EntityItems).Build()

	res, err := st.Facet(ctx, all, read.GroupGenre, read.FacetOrderCount, 0, "")
	if err != nil {
		t.Fatalf("count-order facet: %v", err)
	}
	// Rock 3, then the tied Ambient/Blues in collation order, then Country 1.
	want := []struct {
		display string
		count   int
	}{{"Rock", 3}, {"Ambient", 2}, {"Blues", 2}, {"Country", 1}}
	if len(res.Buckets) != len(want) {
		t.Fatalf("count-order buckets = %d, want %d", len(res.Buckets), len(want))
	}
	for i, w := range want {
		if res.Buckets[i].Display != w.display || res.Buckets[i].Count != w.count {
			t.Errorf("count-order bucket[%d] = %+v, want %s/%d", i, res.Buckets[i], w.display, w.count)
		}
	}

	// A limit truncates that same order rather than changing it.
	top, err := st.Facet(ctx, all, read.GroupGenre, read.FacetOrderCount, 2, "")
	if err != nil {
		t.Fatalf("limited count-order facet: %v", err)
	}
	if len(top.Buckets) != 2 {
		t.Fatalf("limit 2 returned %d buckets", len(top.Buckets))
	}
	for i := range top.Buckets {
		if top.Buckets[i] != res.Buckets[i] {
			t.Errorf("limited bucket[%d] = %+v, want the unlimited %+v", i, top.Buckets[i], res.Buckets[i])
		}
	}

	// A limit on the default label order truncates that order instead.
	labeled, err := st.Facet(ctx, all, read.GroupGenre, "", 0, "")
	if err != nil {
		t.Fatalf("label-order facet: %v", err)
	}
	shortLabeled, err := st.Facet(ctx, all, read.GroupGenre, read.FacetOrderLabel, 2, "")
	if err != nil {
		t.Fatalf("limited label-order facet: %v", err)
	}
	if len(shortLabeled.Buckets) != 2 {
		t.Fatalf("label-order limit 2 returned %d buckets", len(shortLabeled.Buckets))
	}
	for i := range shortLabeled.Buckets {
		if shortLabeled.Buckets[i] != labeled.Buckets[i] {
			t.Errorf("limited label bucket[%d] = %+v, want %+v", i, shortLabeled.Buckets[i], labeled.Buckets[i])
		}
	}
}

// TestFacetDefaultOrderUnchanged pins the compatibility half of the order/limit
// change on every dimension, custom-tag dimensions included: ("", 0) is collation
// order with the unknown bucket last, which is what every existing call site was
// already getting, and FacetOrderLabel is that same order spelled explicitly.
//
// The unknown-last assertion is what makes this test bite. Comparing the two orders
// alone would be tautological, since both take the same branch by construction; it
// is dropping the (sortExpr IS NULL) term that this has to catch, and that only
// shows up against a dimension with an unknown bucket to misplace.
func TestFacetDefaultOrderUnchanged(t *testing.T) {
	t.Parallel()
	st, lib := orderLimitFixture(t)
	ctx := context.Background()
	all := query.New(query.EntityItems).Build()

	// A track with no artist, album, genre, or year lands in the unknown bucket of
	// every music dimension at once, and a remote episode has no file so it lands in
	// the library dimension's. A tagged item and a feed complete the sweep over the
	// spec shapes: music, kind-agnostic, episode-scoped, and custom-tag.
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/bare.flac", essence: "ebare", content: "cbare", title: "Bare"})
	putFeed(t, st, "http://cast.example/f", "Ep1", "Ep2")
	// Two books, one in a series and one in none, so the series dimension has a bucket
	// and an unknown bucket to misplace.
	putBook(t, st, lib.ID, bookSpec{path: "/lib/b1.m4b", essence: "eb1", content: "cb1",
		title: "In Saga", author: "Au", series: "Saga", seq: "1"})
	putBook(t, st, lib.ID, bookSpec{path: "/lib/b2.m4b", essence: "eb2", content: "cb2", title: "Alone", author: "Au"})
	items, err := st.QueryItems(ctx, all, "")
	if err != nil || len(items) == 0 {
		t.Fatalf("items = %d (err %v)", len(items), err)
	}
	if _, _, err := setTag(ctx, st, items[0].PID, "MOOD", []string{"calm"}, model.Attribution{Source: model.SourceUser}, model.LockOf(false), false); err != nil {
		t.Fatalf("set tag: %v", err)
	}
	// The playlist dimension needs a default-user playlist or its loop iteration
	// asserts nothing.
	pl, err := st.CreatePlaylist(ctx, "Mix", "", "", model.PlaylistStatic, "", nil)
	if err != nil {
		t.Fatalf("create playlist: %v", err)
	}
	if err := st.AddPlaylistItems(ctx, pl, []model.PID{items[0].PID}); err != nil {
		t.Fatalf("add to playlist: %v", err)
	}

	withUnknown := 0
	unknownIn := map[read.GroupBy]bool{}
	dims := append(read.GroupBys(), read.GroupBy("tag.MOOD"))
	for _, g := range dims {
		base, err := st.Facet(ctx, all, g, "", 0, "")
		if err != nil {
			t.Fatalf("facet %s: %v", g, err)
		}
		explicit, err := st.Facet(ctx, all, g, read.FacetOrderLabel, 0, "")
		if err != nil {
			t.Fatalf("facet %s (explicit label): %v", g, err)
		}
		if !reflect.DeepEqual(base.Buckets, explicit.Buckets) {
			t.Errorf("%s: explicit label order differs from the default\n got %+v\nwant %+v",
				g, explicit.Buckets, base.Buckets)
		}
		for i, b := range base.Buckets {
			if !b.IsUnknown {
				continue
			}
			withUnknown++
			unknownIn[g] = true
			if i != len(base.Buckets)-1 {
				t.Errorf("%s: unknown bucket %q is at %d of %d, want last: %+v",
					g, b.Display, i, len(base.Buckets), base.Buckets)
			}
		}
	}
	// Guard the guard: if the fixture stops producing unknown buckets the loop above
	// asserts nothing and the (sortExpr IS NULL) term goes unpinned again.
	if withUnknown < 5 {
		t.Fatalf("fixture produced %d unknown buckets across %d dimensions, want the five music dimensions at least", withUnknown, len(dims))
	}
	for _, g := range []read.GroupBy{read.GroupLibrary, read.GroupPrimaryLibrary, read.GroupSeries} {
		if !unknownIn[g] {
			t.Fatalf("the %s dimension produced no unknown bucket, so its order went unpinned", g)
		}
	}
}

// TestFacetLabelOrderIsCollation pins the label order as the SORT KEY's order, not
// the display label's. The two are chosen to disagree: sort keys drop a leading
// article, so "The Aardvark" keys to "aardvark" and sorts before "Beta", while by
// title "Beta" comes first. Ordering by display ahead of sort_key, or dropping the
// sort_key term, flips the result.
func TestFacetLabelOrderIsCollation(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	for i, album := range []string{"Beta", "The Aardvark"} {
		n := string(rune('a' + i))
		putTrack(t, st, lib.ID, trackSpec{path: "/lib/" + n + ".flac", essence: "e" + n, content: "c" + n,
			title: "T" + n, artist: "X", album: album})
	}
	res, err := st.Facet(context.Background(), query.New(query.EntityItems).Build(), read.GroupAlbum, "", 0, "")
	if err != nil {
		t.Fatalf("facet: %v", err)
	}
	var got []string
	for _, b := range res.Buckets {
		got = append(got, b.Display)
	}
	want := []string{"The Aardvark", "Beta"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("album label order = %v, want %v (sort_key order: aardvark, beta)", got, want)
	}
}

func TestQueryPageKeysetCoversAllOnce(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	titles := []string{"Echo", "Alpha", "Delta", "Bravo", "Charlie"}
	for i, title := range titles {
		putTrack(t, st, lib.ID, trackSpec{
			path:    "/lib/" + title + ".flac",
			essence: "e" + title, content: "c" + title, title: title, artist: "X", album: "Al",
		})
		_ = i
	}

	seen := map[model.PID]int{}
	var order []string
	cursor := read.Cursor("")
	pages := 0
	for {
		page, err := st.QueryPage(ctx, query.New(query.EntityItems).Build(), cursor, 2, false, "")
		if err != nil {
			t.Fatalf("page: %v", err)
		}
		for _, it := range page.Items {
			seen[it.PID]++
			order = append(order, it.Title)
		}
		pages++
		if !page.HasMore {
			break
		}
		cursor = page.Next
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
	}

	if len(seen) != len(titles) {
		t.Fatalf("saw %d distinct items, want %d", len(seen), len(titles))
	}
	for pid, n := range seen {
		if n != 1 {
			t.Errorf("item %s returned %d times, want exactly 1", pid, n)
		}
	}
	want := []string{"Alpha", "Bravo", "Charlie", "Delta", "Echo"} // collation order
	for i := range want {
		if order[i] != want[i] {
			t.Errorf("page order[%d] = %q, want %q (full order %v)", i, order[i], want[i], order)
		}
	}
}

func TestQueryPageDescending(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	for _, title := range []string{"Alpha", "Bravo", "Charlie"} {
		putTrack(t, st, lib.ID, trackSpec{
			path: "/lib/" + title + ".flac", essence: "e" + title, content: "c" + title,
			title: title, artist: "X", album: "Al",
		})
	}

	var order []string
	cursor := read.Cursor("")
	for {
		page, err := st.QueryPage(ctx, query.New(query.EntityItems).Build(), cursor, 2, true, "") // desc
		if err != nil {
			t.Fatalf("page: %v", err)
		}
		for _, it := range page.Items {
			order = append(order, it.Title)
		}
		if !page.HasMore {
			break
		}
		cursor = page.Next
	}
	want := []string{"Charlie", "Bravo", "Alpha"} // reverse collation order, no dups
	if len(order) != len(want) {
		t.Fatalf("desc paging returned %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Errorf("desc order[%d] = %q, want %q (full %v)", i, order[i], want[i], order)
		}
	}
}

func TestQueryPageStableUnderConcurrentInsert(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	for _, title := range []string{"Alpha", "Charlie", "Echo"} {
		putTrack(t, st, lib.ID, trackSpec{
			path: "/lib/" + title + ".flac", essence: "e" + title, content: "c" + title,
			title: title, artist: "X", album: "Al",
		})
	}

	page1, err := st.QueryPage(ctx, query.New(query.EntityItems).Build(), "", 2, false, "")
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if len(page1.Items) != 2 || !page1.HasMore {
		t.Fatalf("page1 = %d items, hasMore=%v; want 2 + more", len(page1.Items), page1.HasMore)
	}

	// Insert rows that sort before (Bravo) and after (Delta) the cursor position.
	for _, title := range []string{"Bravo", "Delta"} {
		putTrack(t, st, lib.ID, trackSpec{
			path: "/lib/" + title + ".flac", essence: "e" + title, content: "c" + title,
			title: title, artist: "X", album: "Al",
		})
	}

	page2, err := st.QueryPage(ctx, query.New(query.EntityItems).Build(), page1.Next, 10, false, "")
	if err != nil {
		t.Fatalf("page2: %v", err)
	}

	seen := map[string]bool{}
	for _, it := range append(append([]*model.ItemView{}, page1.Items...), page2.Items...) {
		if seen[it.Title] {
			t.Errorf("title %q returned on more than one page (keyset must not duplicate)", it.Title)
		}
		seen[it.Title] = true
	}
	// Every item present when pagination started and sorting after the cursor
	// must still be returned (no skips): Alpha, Charlie from page1; Echo after.
	for _, title := range []string{"Alpha", "Charlie", "Echo"} {
		if !seen[title] {
			t.Errorf("item %q present at page-1 time was skipped across pages", title)
		}
	}
}

// TestFacetArgumentErrorsBeatUserLookup pins the error a caller gets when more than one
// argument is wrong. Resolving the user before validating the dimension and the order
// masked both with "no such user", sending the caller after the wrong argument.
func TestFacetArgumentErrorsBeatUserLookup(t *testing.T) {
	t.Parallel()
	st, _, _, _, _ := playlistFacetFixture(t)
	ctx := context.Background()
	all := query.New(query.EntityItems).Build()
	bogus := model.PID("no-such-user")

	if _, err := st.Facet(ctx, all, read.GroupBy("bogus"), "", 0, bogus); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("bad dimension + bad user = %v, want CodeInvalid naming the dimension", err)
	}
	if _, err := st.Facet(ctx, all, read.GroupPlaylist, "bogus-order", 0, bogus); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("bad order + bad user = %v, want CodeInvalid naming the order", err)
	}
	// With every other argument sound, the user error is the one that surfaces.
	if _, err := st.Facet(ctx, all, read.GroupPlaylist, "", 0, bogus); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("bad user alone = %v, want CodeNotFound", err)
	}
}

// TestSeriesFacetCountsBooksOnly: the series dimension buckets books by their series and
// leaves tracks and episodes out, a book in no series landing in [No Series]; a bucket
// drills down through series_pid, and the item view carries the same pid.
func TestSeriesFacetCountsBooksOnly(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/t.flac", essence: "et", content: "ct", title: "Song", artist: "X", album: "Al"})
	putFeed(t, st, "http://cast.example/f", "Ep1")
	putBook(t, st, lib.ID, bookSpec{path: "/lib/b1.m4b", essence: "eb1", content: "cb1",
		title: "A Wizard of Earthsea", author: "Ursula K. Le Guin", series: "Earthsea", seq: "1"})
	putBook(t, st, lib.ID, bookSpec{path: "/lib/b2.m4b", essence: "eb2", content: "cb2",
		title: "The Tombs of Atuan", author: "Ursula K. Le Guin", series: "Earthsea", seq: "2"})
	putBook(t, st, lib.ID, bookSpec{path: "/lib/b3.m4b", essence: "eb3", content: "cb3",
		title: "Lathe", author: "Ursula K. Le Guin"})

	res, err := st.Facet(ctx, query.New(query.EntityItems).Build(), read.GroupSeries, "", 0, "")
	if err != nil {
		t.Fatalf("facet series: %v", err)
	}
	if len(res.Buckets) != 2 {
		t.Fatalf("series buckets = %+v, want Earthsea and the unknown bucket", res.Buckets)
	}
	earthsea, unknown := res.Buckets[0], res.Buckets[1]
	if earthsea.Display != "Earthsea" || earthsea.Count != 2 || earthsea.EntityPID == "" {
		t.Errorf("first bucket = %+v, want Earthsea with 2 books and its pid", earthsea)
	}
	if !unknown.IsUnknown || unknown.Display != read.NoSeries || unknown.Count != 1 {
		t.Errorf("last bucket = %+v, want %s with the one book outside a series", unknown, read.NoSeries)
	}
	if n := countWhere(t, st, "series_pid", query.OpIs, string(earthsea.EntityPID)); n != 2 {
		t.Errorf("series_pid is Earthsea = %d, want 2", n)
	}
	// Every item outside a series reads NULL: the track, the episode and the third book.
	if n := countWhere(t, st, "series_pid", query.OpIsMissing, nil); n != 3 {
		t.Errorf("series_pid isMissing = %d, want 3", n)
	}
	items, err := st.QueryItems(ctx, query.New(query.EntityItems).
		Where("series_pid", query.OpIs, string(earthsea.EntityPID)).Build(), "")
	if err != nil {
		t.Fatalf("query by series: %v", err)
	}
	for _, it := range items {
		if it.SeriesPID != earthsea.EntityPID {
			t.Errorf("%s SeriesPID = %q, want the bucket's %q", it.Title, it.SeriesPID, earthsea.EntityPID)
		}
	}
	all, err := st.QueryItems(ctx, query.New(query.EntityItems).Where("title", query.OpIs, "Lathe").Build(), "")
	if err != nil || len(all) != 1 || all[0].SeriesPID != "" {
		t.Errorf("a book in no series = %+v (err %v), want an empty SeriesPID", all, err)
	}
}

// TestSeriesTextFields: series compares the series name a book's row shows and series_seq
// the sequence as stored, both empty outside a series, while series_seq_sort orders by the
// sequence's key, so 10 follows 2.
func TestSeriesTextFields(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/t.flac", essence: "et", content: "ct", title: "Song", artist: "X", album: "Al"})
	for i, seq := range []string{"10", "2", "1.5"} {
		n := string(rune('a' + i))
		putBook(t, st, lib.ID, bookSpec{path: "/lib/" + n + ".m4b", essence: "eb" + n, content: "cb" + n,
			title: "Book " + seq, author: "Author", series: "Saga", seq: seq})
	}
	if n := countWhere(t, st, "series", query.OpIs, "Saga"); n != 3 {
		t.Errorf("series is Saga = %d, want 3", n)
	}
	if n := countWhere(t, st, "series", query.OpIsMissing, nil); n != 1 {
		t.Errorf("series isMissing = %d, want 1 (the track)", n)
	}
	if n := countWhere(t, st, "series", query.OpIsNot, "Saga"); n != 1 {
		t.Errorf("series isNot Saga = %d, want 1 (the track, whose series reads '')", n)
	}
	if n := countWhere(t, st, "series_seq", query.OpIs, "1.5"); n != 1 {
		t.Errorf("series_seq is 1.5 = %d, want 1", n)
	}
	items, err := st.QueryItems(ctx, query.New(query.EntityItems).
		Where("series", query.OpIs, "Saga").OrderBy("series_seq_sort", false).Build(), "")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if got := strings.Join(titlesOf(items), ","); got != "Book 1.5,Book 2,Book 10" {
		t.Errorf("by series_seq_sort = %s, want Book 1.5,Book 2,Book 10", got)
	}
}

// TestAuthorFacetFansOutOverEveryAuthor is the point of the dimension: the artist facet
// files a co-authored book under its first author alone, while this one gives every
// author a bucket, so a second author is browsable. A book crediting no author lands
// in the unknown bucket, a track by someone of the same name stays out (the role is
// what counts, not the artist), and so does an episode.
func TestAuthorFacetFansOutOverEveryAuthor(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/t.flac", essence: "et", content: "ct",
		title: "Song", artist: "Neil Gaiman", album: "Al"})
	putFeed(t, st, "http://cast.example/f", "Ep1")
	putBook(t, st, lib.ID, bookSpec{path: "/lib/omens.m4b", essence: "e1", content: "c1",
		title: "Good Omens", author: "Terry Pratchett & Neil Gaiman",
		authors: []string{"Terry Pratchett", "Neil Gaiman"}})
	mort := putBook(t, st, lib.ID, bookSpec{path: "/lib/mort.m4b", essence: "e2", content: "c2",
		title: "Mort", author: "Terry Pratchett"})
	putBook(t, st, lib.ID, bookSpec{path: "/lib/anon.m4b", essence: "e3", content: "c3",
		title: "Anonymous Memoir"})

	all := query.New(query.EntityItems).Build()
	buckets := func(g read.GroupBy) map[string]int {
		res, err := st.Facet(ctx, all, g, "", 0, "")
		if err != nil {
			t.Fatalf("facet %s: %v", g, err)
		}
		out := map[string]int{}
		for _, b := range res.Buckets {
			out[b.Display] = b.Count
		}
		return out
	}

	// The artist facet: the co-authored book under Pratchett alone, the track under
	// Gaiman, the authorless book unknown.
	if got := buckets(read.GroupArtist); got["Terry Pratchett"] != 2 || got["Neil Gaiman"] != 1 || got[read.UnknownArtist] != 1 {
		t.Errorf("artist buckets = %v, want Pratchett 2, Gaiman 1 (the track), unknown 1", got)
	}
	res, err := st.Facet(ctx, all, read.GroupAuthor, "", 0, "")
	if err != nil {
		t.Fatalf("facet author: %v", err)
	}
	if len(res.Buckets) != 3 {
		t.Fatalf("author buckets = %+v, want Gaiman, Pratchett and the unknown bucket", res.Buckets)
	}
	gaiman, pratchett, unknown := res.Buckets[0], res.Buckets[1], res.Buckets[2]
	if gaiman.Display != "Neil Gaiman" || gaiman.Count != 1 || gaiman.EntityPID == "" {
		t.Errorf("first bucket = %+v, want Neil Gaiman with the one book he co-wrote and his pid", gaiman)
	}
	if pratchett.Display != "Terry Pratchett" || pratchett.Count != 2 || pratchett.EntityPID == "" {
		t.Errorf("second bucket = %+v, want Terry Pratchett with both books and his pid", pratchett)
	}
	if !unknown.IsUnknown || unknown.Display != read.UnknownAuthor || unknown.Count != 1 || unknown.EntityPID != "" {
		t.Errorf("last bucket = %+v, want %s holding the authorless book", unknown, read.UnknownAuthor)
	}
	info, err := st.EntityByPID(ctx, read.EntityArtist, gaiman.EntityPID)
	if err != nil || info.Name != "Neil Gaiman" {
		t.Errorf("bucket pid resolves to %+v (err %v), want the artist Neil Gaiman", info, err)
	}

	// The field mirrors the bucket: Gaiman's author credit matches the book he co-wrote
	// and not the track he performs on.
	if n := countWhere(t, st, "author_pid", query.OpIs, string(gaiman.EntityPID)); n != 1 {
		t.Errorf("author_pid is Gaiman = %d, want 1 (the co-written book, not the track)", n)
	}
	if n := countWhere(t, st, "author_pid", query.OpIs, string(pratchett.EntityPID)); n != 2 {
		t.Errorf("author_pid is Pratchett = %d, want 2", n)
	}
	// No author row at all: the authorless book, the track and the episode.
	if n := countWhere(t, st, "author_pid", query.OpIsMissing, nil); n != 3 {
		t.Errorf("author_pid isMissing = %d, want 3", n)
	}
	// isNot is the deny-list the other set fields have: everything not crediting him.
	if n := countWhere(t, st, "author_pid", query.OpIsNot, string(pratchett.EntityPID)); n != 3 {
		t.Errorf("author_pid isNot Pratchett = %d, want 3", n)
	}
	// Only books carry the role, so a filter on the track entity matches nothing.
	n, err := st.CountItems(ctx, query.New(query.EntityTracks).
		Where("author_pid", query.OpIs, string(gaiman.EntityPID)).Build(), "")
	if err != nil || n != 0 {
		t.Errorf("author_pid over tracks = %d (err %v), want 0", n, err)
	}

	// A credit edit moves the bucket: Mort re-credited to Gaiman leaves Pratchett one
	// book and gives Gaiman two.
	if _, _, err := st.SetItemCredits(ctx, mort.ItemPID, model.RoleAuthor, []string{"Neil Gaiman"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(false).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("re-credit Mort: %v", err)
	}
	if got := buckets(read.GroupAuthor); got["Neil Gaiman"] != 2 || got["Terry Pratchett"] != 1 {
		t.Errorf("author buckets after the edit = %v, want Gaiman 2 and Pratchett 1", got)
	}
}

// TestNarratorFacetAndField gives a book's narrators the bucket and the field the
// author has: one bucket per narrator, a book read by two in both, a book read by
// nobody in the unknown bucket, and tracks and episodes out. A narrator who is nothing
// else in the catalog is a real artist entity here, where the artist facet never
// surfaces one.
func TestNarratorFacetAndField(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/t.flac", essence: "et", content: "ct",
		title: "Song", artist: "X", album: "Al"})
	putFeed(t, st, "http://cast.example/f", "Ep1")
	putBook(t, st, lib.ID, bookSpec{path: "/lib/dune.m4b", essence: "e1", content: "c1",
		title: "Dune", author: "Frank Herbert", narrators: []string{"Scott Brick", "Simon Vance"}})
	putBook(t, st, lib.ID, bookSpec{path: "/lib/messiah.m4b", essence: "e2", content: "c2",
		title: "Dune Messiah", author: "Frank Herbert", narrators: []string{"Scott Brick"}})
	putBook(t, st, lib.ID, bookSpec{path: "/lib/silent.m4b", essence: "e3", content: "c3",
		title: "Silent", author: "Frank Herbert"})

	all := query.New(query.EntityItems).Build()
	res, err := st.Facet(ctx, all, read.GroupNarrator, "", 0, "")
	if err != nil {
		t.Fatalf("facet narrator: %v", err)
	}
	if len(res.Buckets) != 3 {
		t.Fatalf("narrator buckets = %+v, want Brick, Vance and the unknown bucket", res.Buckets)
	}
	brick, vance, unknown := res.Buckets[0], res.Buckets[1], res.Buckets[2]
	if brick.Display != "Scott Brick" || brick.Count != 2 || brick.EntityPID == "" {
		t.Errorf("first bucket = %+v, want Scott Brick with both Dune books", brick)
	}
	if vance.Display != "Simon Vance" || vance.Count != 1 || vance.EntityPID == "" {
		t.Errorf("second bucket = %+v, want Simon Vance with Dune", vance)
	}
	if !unknown.IsUnknown || unknown.Display != read.NoNarrator || unknown.Count != 1 || unknown.EntityPID != "" {
		t.Errorf("last bucket = %+v, want %s holding the unnarrated book", unknown, read.NoNarrator)
	}
	// Narrators never reach the artist facet, which files a book under its author.
	artists, err := st.Facet(ctx, all, read.GroupArtist, "", 0, "")
	if err != nil {
		t.Fatalf("facet artist: %v", err)
	}
	if _, ok := bucketByDisplay(artists, "Scott Brick"); ok {
		t.Errorf("artist buckets = %+v, want no narrator among them", artists.Buckets)
	}
	// A narrator who is nothing else is still an entity a consumer can read back.
	info, err := st.EntityByPID(ctx, read.EntityArtist, vance.EntityPID)
	if err != nil || info.Name != "Simon Vance" {
		t.Errorf("bucket pid resolves to %+v (err %v), want the artist Simon Vance", info, err)
	}

	if n := countWhere(t, st, "narrator_pid", query.OpIs, string(brick.EntityPID)); n != 2 {
		t.Errorf("narrator_pid is Brick = %d, want 2", n)
	}
	// Dune counts once however many of its narrators the list names.
	if n := countValuesWhere(t, st, "narrator_pid", query.OpIn, string(brick.EntityPID), string(vance.EntityPID)); n != 2 {
		t.Errorf("narrator_pid in [Brick Vance] = %d, want 2", n)
	}
	// The deny-list keeps every item Vance did not narrate: Messiah, Silent, the track
	// and the episode.
	if n := countValuesWhere(t, st, "narrator_pid", query.OpNotIn, string(vance.EntityPID)); n != 4 {
		t.Errorf("narrator_pid notIn [Vance] = %d, want 4", n)
	}
	// No narrator row: the unnarrated book, the track and the episode.
	if n := countWhere(t, st, "narrator_pid", query.OpIsMissing, nil); n != 3 {
		t.Errorf("narrator_pid isMissing = %d, want 3", n)
	}
	if n := countWhere(t, st, "narrator_pid", query.OpIsPresent, nil); n != 2 {
		t.Errorf("narrator_pid isPresent = %d, want 2", n)
	}
	// A query scoped to one narrator still facets by the other: Vance's books by
	// narrator show Brick beside him, since Dune credits both.
	scoped, err := st.Facet(ctx, query.New(query.EntityItems).
		Where("narrator_pid", query.OpIs, string(vance.EntityPID)).Build(), read.GroupNarrator, "", 0, "")
	if err != nil {
		t.Fatalf("scoped facet: %v", err)
	}
	if len(scoped.Buckets) != 2 || scoped.Buckets[0].Display != "Scott Brick" || scoped.Buckets[0].Count != 1 ||
		scoped.Buckets[1].Display != "Simon Vance" || scoped.Buckets[1].Count != 1 {
		t.Errorf("narrator facet over Vance's books = %+v, want Brick 1 and Vance 1", scoped.Buckets)
	}
}

// TestAuthorAndNarratorTextFields: author and narrator compare the displays a book's row
// shows, both the empty string for every other kind, the way series does. A joined
// display matches whole or by substring; the pid fields are the exact path for one of
// several names.
func TestAuthorAndNarratorTextFields(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/t.flac", essence: "et", content: "ct",
		title: "Song", artist: "Frank Herbert", album: "Al"})
	putFeed(t, st, "http://cast.example/f", "Ep1")
	putBook(t, st, lib.ID, bookSpec{path: "/lib/dune.m4b", essence: "e1", content: "c1",
		title: "Dune", author: "Frank Herbert", narrators: []string{"Scott Brick", "Simon Vance"}})
	putBook(t, st, lib.ID, bookSpec{path: "/lib/messiah.m4b", essence: "e2", content: "c2",
		title: "Dune Messiah", author: "Frank Herbert", narrators: []string{"Scott Brick"}})
	putBook(t, st, lib.ID, bookSpec{path: "/lib/silent.m4b", essence: "e3", content: "c3",
		title: "Silent", author: "Frank Herbert"})

	// author is the book's own column: the track by a performer of the same name reads ''.
	if n := countWhere(t, st, "author", query.OpIs, "Frank Herbert"); n != 3 {
		t.Errorf("author is Frank Herbert = %d, want 3 (the books, not the track)", n)
	}
	if n := countWhere(t, st, "author", query.OpIsMissing, nil); n != 2 {
		t.Errorf("author isMissing = %d, want 2 (the track and the episode)", n)
	}
	if n := countWhere(t, st, "narrator", query.OpIs, "Scott Brick"); n != 1 {
		t.Errorf("narrator is Scott Brick = %d, want 1 (Messiah; Dune's display names two)", n)
	}
	if n := countWhere(t, st, "narrator", query.OpContains, "Vance"); n != 1 {
		t.Errorf("narrator contains Vance = %d, want 1", n)
	}
	if n := countWhere(t, st, "narrator", query.OpIsMissing, nil); n != 3 {
		t.Errorf("narrator isMissing = %d, want 3 (the unnarrated book, the track and the episode)", n)
	}
	items, err := st.QueryItems(ctx, query.New(query.EntityItems).
		Where("narrator", query.OpIsPresent, nil).OrderBy("narrator", true).Build(), "")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if got := strings.Join(titlesOf(items), ","); got != "Dune,Dune Messiah" {
		t.Errorf("narrated books by narrator descending = %s, want Dune,Dune Messiah", got)
	}
	n, err := st.CountItems(ctx, query.New(query.EntityTracks).Where("author", query.OpIsPresent, nil).Build(), "")
	if err != nil || n != 0 {
		t.Errorf("author isPresent over tracks = %d (err %v), want 0", n, err)
	}
}
