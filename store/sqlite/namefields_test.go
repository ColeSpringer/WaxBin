package sqlite

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
)

// namesFixture catalogs one item for each way of naming several things: songs, titled by a letter,
// two books and a show's episode.
func namesFixture(t *testing.T) (*Store, *model.Library) {
	t.Helper()
	st, lib := entityFixture(t)
	for _, s := range []trackSpec{
		{title: "a", artist: "Queen", albumArt: "Queen", genre: "Rock; Dub", composer: "Freddie Mercury"},
		{title: "b", artist: "Queen feat. David Bowie", albumArt: "Queen", genre: "Punk Rock", composer: "Queen; David Bowie"},
		{title: "c", artist: "David Bowie", genre: "Hip-Hop", composer: "J.S. Bach"},
		{title: "d", artist: "Queensrÿche", albumArt: "Various Artists", genre: "hip hop/R&B"},
		{title: "e"},
		// Beside d, which says whose compilation it is.
		{title: "f", path: "/lib/d/2.flac", album: "Al d", artist: "Somebody", compilation: true, genre: "Bar Blues", composer: "Lennon & McCartney"},
		{title: "g", artist: "AC/DC", albumArt: "AC/DC", genre: "Rock"},
	} {
		s.path, s.essence, s.content, s.album = cmp.Or(s.path, "/lib/"+s.title+"/1.flac"), "e"+s.title, "c"+s.title, cmp.Or(s.album, "Al "+s.title)
		putTrack(t, st, lib.ID, s)
	}
	putBook(t, st, lib.ID, bookSpec{path: "/lib/book.m4b", essence: "b1", content: "b1", title: "omens",
		author: "Neil Gaiman & Terry Pratchett", asin: "B1", genres: []string{"Fantasy", "Humor"}})
	putBook(t, st, lib.ID, bookSpec{path: "/lib/book2.m4b", essence: "b2", content: "b2", title: "plain", author: "Queen", asin: "B2"})
	putFeed(t, st, "http://cast.example/f", "episode")
	if _, err := st.wdb().ExecContext(context.Background(), "UPDATE podcast SET title = 'The Queen''s Hour', title_joined_key = ?, sort_key = ?", joinedKey("The Queen's Hour"), model.SortKey("The Queen's Hour")); err != nil {
		t.Fatal(err)
	}
	return st, lib
}

// ruled returns the titles of the items a condition matches, in order, and checks that Count agrees
// and that every item is on one side of the condition or its negation.
func ruled(t *testing.T, st *Store, c query.Cond) string {
	t.Helper()
	titles := func(n query.Node) []string {
		t.Helper()
		q := query.Query{Entity: query.EntityItems, Where: n, Sorts: []query.Sort{{Field: "title"}}}
		items, err := st.QueryItems(context.Background(), q, "")
		if err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
		if n, err := st.CountItems(context.Background(), q, ""); err != nil || n != len(items) {
			t.Errorf("%+v counts %d (err %v), lists %d", c, n, err, len(items))
		}
		var out []string
		for _, it := range items {
			out = append(out, it.Title)
		}
		return out
	}
	is, not := titles(c), titles(query.Not{Node: c})
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM playable_item"); len(is)+len(not) != n {
		t.Errorf("%+v matches %d and leaves %d of %d items", c, len(is), len(not), n)
	}
	return strings.Join(is, " ")
}

func ruleOn(field string, op query.Op, v string) query.Cond {
	return query.Cond{Field: field, Op: op, Value: v}
}

const everyTitle = "a b c d e episode f g omens plain"

// allBut is everyTitle less some.
func allBut(titles ...string) string {
	return strings.Join(slices.DeleteFunc(strings.Fields(everyTitle), func(s string) bool { return slices.Contains(titles, s) }), " ")
}

// TestARuleMatchesOneNameOfSeveral: genre, artist, album_artist and composer compare each name an
// item has, under the key the catalog files it by.
func TestARuleMatchesOneNameOfSeveral(t *testing.T) {
	t.Parallel()
	st, _ := namesFixture(t)
	for _, c := range []struct {
		field string
		op    query.Op
		value string
		want  string
	}{
		{"genre", query.OpIs, "Rock", "a g"},
		{"genre", query.OpIs, "rock", "a g"},
		{"genre", query.OpIs, "Hip Hop", "c d"},
		{"genre", query.OpIs, "R&B", "d"},
		{"genre", query.OpIs, "Humor", "omens"},
		{"genre", query.OpIs, "Rock; Dub", "a"},
		{"genre", query.OpIs, "Dub; Rock", "a"},
		{"genre", query.OpIs, "Polka", ""},
		{"genre", query.OpIsNot, "Rock", allBut("a", "g")},
		{"genre", query.OpContains, "rock", "a b g"},
		{"genre", query.OpStartsWith, "Rock", "a g"},
		{"genre", query.OpStartsWith, "Dub", "a"},
		{"genre", query.OpEndsWith, "Rock", "a b g"},
		{"genre", query.OpContains, "Rock; Dub", "a"},
		{"genre", query.OpContains, "ock; Du", "a"},
		{"artist", query.OpContains, "Queen feat. David Bowie", "b"},
		// However the genre is spelled in the catalog, and with no "r b" found inside "Bar Blues".
		{"genre", query.OpContains, "hip hop", "c d"},
		{"genre", query.OpStartsWith, "hip hop", "c d"},
		{"genre", query.OpEndsWith, "HIP HOP", "c d"},
		{"genre", query.OpContains, "R&B", "d"},
		{"genre", query.OpContains, "%", ""},

		{"artist", query.OpIs, "Queen", "a b plain"},
		{"artist", query.OpIs, "queen", "a b plain"},
		{"artist", query.OpIs, "David Bowie", "b c"},
		{"artist", query.OpIs, "Queen feat. David Bowie", "b"},
		{"artist", query.OpIs, "David Bowie; Queen", "b"},
		{"artist", query.OpIs, "Queen, David Bowie", "b"},
		{"artist", query.OpIs, "AC-DC", "g"},
		{"artist", query.OpIs, "Terry Pratchett", "omens"},
		{"artist", query.OpIs, "Neil Gaiman, Terry Pratchett", "omens"},
		{"artist", query.OpIs, "The Queen's Hour", "episode"},
		{"artist", query.OpIs, "the queens hour", ""},
		{"artist", query.OpIsNot, "Queen", allBut("a", "b", "plain")},
		{"artist", query.OpContains, "queen", "a b d episode plain"},
		{"artist", query.OpStartsWith, "David", "b c"},
		{"artist", query.OpEndsWith, "Bowie", "b c"},
		{"artist", query.OpContains, "Queensryche", "d"},

		// A song stating no album artist goes by the one it is filed under, as in the facet.
		{"album_artist", query.OpIs, "Queen", "a b plain"},
		{"albumartist", query.OpIs, "Queen", "a b plain"},
		{"album_artist", query.OpIs, "David Bowie", "c"},
		{"album_artist", query.OpIs, "Various Artists", "d f"},
		{"album_artist", query.OpIs, "Somebody", ""},
		{"album_artist", query.OpIsNot, "Various Artists", allBut("d", "f")},
		{"album_artist", query.OpContains, "Various", "d f"},

		{"composer", query.OpIs, "David Bowie", "b"},
		{"composer", query.OpIs, "js bach", ""},
		{"composer", query.OpIs, "J. S. Bach", "c"},
		{"composer", query.OpIs, "McCartney", "f"},
		{"composer", query.OpIs, "Lennon & McCartney", "f"},
		{"composer", query.OpIs, "Queen; David Bowie", "b"},
		{"composer", query.OpIsNot, "David Bowie", allBut("b")},
		{"composer", query.OpContains, "Bach", "c"},
		{"composer", query.OpStartsWith, "David", "b"},
		{"composer", query.OpEndsWith, "Queen", "b"},

		// A value that names nothing is compared with the text as it stands.
		{"genre", query.OpIs, "", "e episode plain"},
		{"genre", query.OpContains, "", everyTitle},
		{"composer", query.OpIs, "", "d e episode g omens plain"},
		{"artist", query.OpGt, "T", "episode"},
	} {
		if got := ruled(t, st, ruleOn(c.field, c.op, c.value)); got != c.want {
			t.Errorf("%s %s %q matches %q, want %q", c.field, c.op, c.value, got, c.want)
		}
	}
}

// TestARuleOfSeveralNames: in and notIn are is and isNot of any of them.
func TestARuleOfSeveralNames(t *testing.T) {
	t.Parallel()
	st, _ := namesFixture(t)
	for _, c := range []struct {
		field  string
		op     query.Op
		values []any
		want   string
	}{
		{"genre", query.OpIn, []any{"dub", "Hip Hop", "Nothing"}, "a c d"},
		{"genre", query.OpNotIn, []any{"dub", "Hip Hop"}, allBut("a", "c", "d")},
		{"genre", query.OpIn, []any{"", "Dub"}, "a e episode plain"},
		{"artist", query.OpIn, []any{"Queen feat. David Bowie", "AC/DC", "The Queen's Hour"}, "b episode g"},
		{"artist", query.OpNotIn, []any{"Queen", "David Bowie"}, allBut("a", "b", "c", "plain")},
		{"album_artist", query.OpIn, []any{"AC/DC", "David Bowie"}, "c g"},
		{"composer", query.OpIn, []any{"Lennon", "Freddie Mercury"}, "a f"},
	} {
		if got := ruled(t, st, query.Cond{Field: c.field, Op: c.op, Values: c.values}); got != c.want {
			t.Errorf("%s %s %q matches %q, want %q", c.field, c.op, c.values, got, c.want)
		}
	}
}

// TestARuleFollowsAMergedName: a name merged into another finds that one's items, and what is found
// is what the facet counts under it.
func TestARuleFollowsAMergedName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := namesFixture(t)
	for _, m := range []struct {
		et         model.MergeEntity
		table      string
		into, from string
	}{{model.MergeGenre, "genre", "Rock", "Punk Rock"}, {model.MergeArtist, "artist", "David Bowie", "Queen"}} {
		if _, err := st.MergeEntity(ctx, m.et, entityPID(t, st, m.table, m.into), entityPID(t, st, m.table, m.from)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ field, value, want string }{
		{"genre", "Punk Rock", "a b g"}, {"genre", "Rock", "a b g"},
		{"artist", "Queen", "a b c plain"}, {"artist", "David Bowie", "a b c plain"}, {"artist", "Queen feat. David Bowie", "a b c plain"},
		{"album_artist", "Queen", "a b c plain"},
	} {
		if got := ruled(t, st, ruleOn(c.field, query.OpIs, c.value)); got != c.want {
			t.Errorf("%s is %q matches %q, want %q", c.field, c.value, got, c.want)
		}
	}
	if got := ruled(t, st, ruleOn("genre", query.OpContains, "Punk")); got != "a b g" {
		t.Errorf("genre contains Punk matches %q, want the genre it was merged into", got)
	}
	for _, g := range []struct {
		by    read.GroupBy
		field string
	}{{read.GroupGenre, "genre"}, {read.GroupAlbumArtist, "album_artist"}, {read.GroupCreditArtist, "artist"}} {
		res, err := st.Facet(ctx, query.New(query.EntityTracks).Build(), g.by, "", 0, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range res.Buckets {
			if b.IsUnknown {
				continue
			}
			if n, err := st.CountItems(ctx, query.New(query.EntityTracks).Where(g.field, query.OpIs, b.Display).Build(), ""); err != nil || n != b.Count {
				t.Errorf("%s is %q counts %d (err %v), the facet %d", g.field, b.Display, n, err, b.Count)
			}
		}
	}
}

// TestAnEditedNameMovesTheRule: the names a rule reads follow each way a composer or a credit is set.
func TestAnEditedNameMovesTheRule(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := namesFixture(t)
	pid := heldPID(t, st, "a")
	want := func(step, value, titles string) {
		t.Helper()
		if got := ruled(t, st, ruleOn("composer", query.OpIs, value)); got != titles {
			t.Errorf("%s: composer is %q matches %q, want %q", step, value, got, titles)
		}
		assertVerifyClean(t, st)
	}
	if err := st.EditItemField(ctx, pid, "composer", "Brian May; Roger Taylor", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	want("an edit", "Roger Taylor", "a")
	want("an edit", "Freddie Mercury", "")
	if _, _, err := st.SetItemCredits(ctx, pid, model.RoleComposer, []string{"John Deacon", "Brian May"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	want("a credit", "John Deacon", "a")
	want("a credit", "Roger Taylor", "")
	if err := st.EditItemField(ctx, pid, "composer", "", userAttr, model.LockUnchanged.By(nil), model.ForceAll); err != nil {
		t.Fatal(err)
	}
	want("a clear", "Brian May", "")
}

// TestVerifyCountsAndRepairsComposerRows: composers are kept one to a row beside their text, which
// `db verify` holds them to.
func TestVerifyCountsAndRepairsComposerRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := namesFixture(t)
	for _, q := range []string{"DELETE FROM track_composer WHERE name = 'David Bowie'", "UPDATE track_composer SET name = 'Else' WHERE name = 'J.S. Bach'",
		"INSERT INTO track_composer(item_id, position, name, match_key) SELECT item_id, 0, 'Nobody', 'nobody' FROM track WHERE artist = 'AC/DC'"} {
		if _, err := st.wdb().ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if rep, err := st.VerifyDerived(ctx); err != nil || rep.ComposerDrift != 3 || rep.Consistent() {
		t.Errorf("verify = %+v (err %v), want three tracks' composers off", rep, err)
	}
	if rep, err := st.RefreshRollups(ctx); err != nil || rep.Composers != 3 {
		t.Errorf("repair = %+v (err %v), want three tracks", rep, err)
	}
	assertVerifyClean(t, st)
	if got := ruled(t, st, ruleOn("composer", query.OpIs, "David Bowie")); got != "b" {
		t.Errorf("composer is David Bowie matches %q after the repair, want b", got)
	}
}

// TestNameRulePlans: a rule on a name is answered from the name's index and reaches the items by id.
func TestNameRulePlans(t *testing.T) {
	t.Parallel()
	st, _ := namesFixture(t)
	fm, _ := fieldMapFor(query.EntityItems)
	for field, seeks := range map[string][]string{
		"genre":        {"genre_match (facet=? AND match_key=?)", "item_genre_genre (genre_id=?)"},
		"artist":       {"item_contributor_artist (artist_id=? AND role=?)", "podcast_title_joined_key (title_joined_key=?)", "episode_podcast (podcast_id=?)"},
		"album_artist": {"item_contributor_artist (artist_id=? AND role=?)", "track_album_artist_id (album_artist_id=?)", "podcast_title_joined_key (title_joined_key=?)"},
		"composer":     {"track_composer_key (match_key=?)"},
		"producer":     {"item_contributor_artist (artist_id=? AND role=?)"},
	} {
		for _, q := range []query.Query{
			query.New(query.EntityItems).Where(field, query.OpIs, "Queen feat. David Bowie").Build(),
			query.New(query.EntityItems).WhereValues(field, query.OpIn, "Queen", "Rock").Build(),
		} {
			c, err := query.Compile(q, fm)
			if err != nil {
				t.Fatal(err)
			}
			plan := explainPlan(t, st, itemSelect+" WHERE "+c.Where, c.Args...)
			for _, want := range append(seeks, "SEARCH pi USING INTEGER PRIMARY KEY (rowid=?)") {
				if !strings.Contains(plan, want) {
					t.Errorf("%s does not seek %s:\n%s", field, want, plan)
				}
			}
			for _, scan := range []string{"SCAN pi", "SCAN m", "SCAN f", "SCAN p\n"} {
				if strings.Contains(plan, scan) {
					t.Errorf("%s reads a table whole (%s):\n%s", field, scan, plan)
				}
			}
		}
	}
}

// TestARuleFindsTheTextItsItemShows: the credit an item shows finds it whole, under every operator,
// though its names are kept apart: one read with a guest, a book's authors, and one a person took
// apart by hand, which goes on showing the text it had.
func TestARuleFindsTheTextItsItemShows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := namesFixture(t)
	res := putTrack(t, st, lib.ID, trackSpec{path: "/lib/h/1.flac", essence: "eh", content: "ch", title: "h", artist: "Simon & Garfunkel", albumArt: "Simon & Garfunkel", album: "Al h"})
	for _, role := range []model.ContributorRole{model.RoleArtist, model.RoleAlbumArtist} {
		if _, _, err := st.SetItemCredits(ctx, res.ItemPID, role, []string{"Simon", "Garfunkel"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
			t.Fatal(err)
		}
	}
	for _, field := range []string{"artist", "album_artist", "genre", "composer"} {
		items, err := st.QueryItems(ctx, query.New(query.EntityItems).WherePresence(field, query.OpIsPresent).Build(), "")
		if err != nil || len(items) == 0 {
			t.Fatalf("%s: %d items (err %v)", field, len(items), err)
		}
		for _, it := range items {
			shown := map[string]string{"artist": it.Artist, "album_artist": it.AlbumArtist, "genre": it.Genre, "composer": it.Composer}[field]
			for _, op := range []query.Op{query.OpIs, query.OpContains, query.OpStartsWith, query.OpEndsWith} {
				if got := ruled(t, st, ruleOn(field, op, shown)); !slices.Contains(strings.Fields(got), it.Title) {
					t.Errorf("%s %s %q matches %q, not %s, which shows it", field, op, shown, got, it.Title)
				}
			}
			if got := ruled(t, st, ruleOn(field, query.OpIsNot, shown)); slices.Contains(strings.Fields(got), it.Title) {
				t.Errorf("%s isNot %q matches %s, which shows it", field, shown, it.Title)
			}
		}
	}
}

// TestAPageOfANameWalksItsOrder: a page, a browse list and a capped sort stop at the rows they want,
// so a name most of the catalog has must not have them read and sorted first. A count and a whole
// read start from the name.
func TestAPageOfANameWalksItsOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := namesFixture(t)
	rock := query.New(query.EntityItems).Where("genre", query.OpIs, "Rock")
	page, pageArgs, err := st.queryPageStmt(ctx, rock.Build(), "", 50, false, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	browse, browseArgs, err := st.browseStmt(ctx, read.ListRecentlyAdded, read.BrowseOptions{Query: rock.Build()}, 50, "test")
	if err != nil {
		t.Fatal(err)
	}
	newest, newestArgs, _, err := st.queryItemsStmt(ctx, query.New(query.EntityItems).Where("genre", query.OpIs, "Rock").OrderBy("sort_key", false).Limit(50).Build(), "", false, "test")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		stmt string
		args []any
	}{"page": {page, pageArgs}, "browse": {browse, browseArgs}, "newest": {newest, newestArgs}} {
		if plan := explainPlan(t, st, c.stmt, c.args...); !strings.Contains(plan, "SCAN pi USING INDEX") || strings.Contains(plan, "TEMP B-TREE FOR ORDER BY") {
			t.Errorf("a %s of a genre does not walk its order:\n%s", name, plan)
		}
	}
}

// TestARuleFindsTextNoNameHolds: a filler, a name lost to its character set, a credit an edit put a
// guest on and a long list with a comma in a name are found by the text they show, as is the word
// before a guest, which is in no name.
func TestARuleFindsTextNoNameHolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	put := func(title string, set func(*trackSpec)) model.PID {
		t.Helper()
		s := trackSpec{path: "/lib/" + title + "/1.flac", essence: "e" + title, content: "c" + title, title: title, album: "Al " + title}
		set(&s)
		return putTrack(t, st, lib.ID, s).ItemPID
	}
	put("dash", func(s *trackSpec) { s.artist, s.albumArt = "-", "-" })
	put("lost", func(s *trackSpec) { s.artist, s.albumArt, s.genre, s.composer = "????", "????", "??", "????" })
	put("plain", func(s *trackSpec) { s.artist, s.albumArt, s.genre, s.composer = "Queen", "Queen", "Rock", "Brian May" })
	guest := put("guest", func(s *trackSpec) { s.artist = "Alpha" })
	long := put("long", func(s *trackSpec) { s.artist = "Alpha" })
	crew := []string{"One", "Two", "Three", "Four", "Five", "Six", "Tyler, The Creator"}
	for pid, names := range map[model.PID][]string{guest: {"Alpha", "Beta"}, long: crew} {
		if _, _, err := st.SetItemCredits(ctx, pid, model.RoleArtist, names, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.EditItemField(ctx, guest, "artist", "Alpha, Beta feat. Gamma", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if got := ruled(t, st, ruleOn("artist", query.OpIs, "Beta")); got != "guest" {
		t.Fatalf("artist is Beta matches %q, want the edited song to keep its two artists apart", got)
	}
	shown := strings.Join(crew, ", ")
	for _, c := range []struct {
		field string
		op    query.Op
		value string
		want  string
	}{
		{"artist", query.OpIs, "-", "dash"},
		{"artist", query.OpIsNot, "-", "guest long lost plain"},
		{"album_artist", query.OpIs, "-", "dash"},
		{"artist", query.OpContains, "?", "lost"},
		{"artist", query.OpStartsWith, "??", "lost"},
		{"album_artist", query.OpEndsWith, "?", "lost"},
		{"genre", query.OpContains, "?", "lost"},
		{"composer", query.OpContains, "?", "lost"},
		{"artist", query.OpIs, "Alpha, Beta feat. Gamma", "guest"},
		{"artist", query.OpContains, "Alpha, Beta feat. Gamma", "guest"},
		{"artist", query.OpIsNot, "Alpha, Beta feat. Gamma", "dash long lost plain"},
		{"artist", query.OpIs, shown, "long"},
		{"artist", query.OpContains, shown, "long"},
		{"artist", query.OpIsNot, shown, "dash guest lost plain"},
		{"artist", query.OpContains, "feat", "guest"},
		{"artist", query.OpContains, "Beta feat", "guest"},
	} {
		if got := ruled(t, st, ruleOn(c.field, c.op, c.value)); got != c.want {
			t.Errorf("%s %s %q matches %q, want %q", c.field, c.op, c.value, got, c.want)
		}
	}
	if got := ruled(t, st, query.Cond{Field: "artist", Op: query.OpIn, Values: []any{"-", shown, "Queen"}}); got != "dash long plain" {
		t.Errorf("artist in a list of the three matches %q, want dash, long and plain", got)
	}
}

// TestACappedSortNoIndexHoldsStartsFromTheName: with nothing to walk, the few songs of a name are
// read and sorted, not the catalog.
func TestACappedSortNoIndexHoldsStartsFromTheName(t *testing.T) {
	t.Parallel()
	st, _ := namesFixture(t)
	for _, field := range []string{"play_count", "album"} {
		q := query.New(query.EntityItems).Where("artist", query.OpIs, "Queen").OrderBy(field, true).Limit(25).Build()
		stmt, args, _, err := st.queryItemsStmt(context.Background(), q, "", false, "test")
		if err != nil {
			t.Fatal(err)
		}
		if plan := explainPlan(t, st, stmt, args...); !strings.Contains(plan, "SEARCH pi USING INTEGER PRIMARY KEY") || strings.Contains(plan, "SCAN pi") {
			t.Errorf("a capped sort by %s reads the catalog whole:\n%s", field, plan)
		}
	}
}
