package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
)

// TestEntityInfoViewJSON pins the `entity info --json` payload shape: field
// names are part of the CLI contract, and the omitempty set keeps kind-foreign
// fields (a genre's mbid, a track entity's year) out of the document.
func TestEntityInfoViewJSON(t *testing.T) {
	t.Parallel()
	full := &read.EntityInfo{
		Kind: read.EntityReleaseGroup, PID: "rg1", Name: "OK Computer", SortKey: "ok computer",
		MBID: "11111111-2222-3333-4444-555555555555", Type: "album",
		ArtistPID: "a1", ItemCount: 12, TotalDurationMS: 3600000,
		LibraryPIDs: []model.PID{"l1", "l2"}, PrimaryLibraryPIDs: []model.PID{"l1"},
	}
	b, err := json.Marshal(toEntityInfoView(full))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"kind":"release_group","pid":"rg1","name":"OK Computer","sortKey":"ok computer",` +
		`"mbid":"11111111-2222-3333-4444-555555555555","type":"album","artistPid":"a1",` +
		`"itemCount":12,"totalDurationMs":3600000,"libraryPids":["l1","l2"],"primaryLibraryPids":["l1"]}`
	if string(b) != want {
		t.Errorf("json = %s\nwant %s", b, want)
	}

	album := &read.EntityInfo{Kind: read.EntityAlbum, PID: "al1", Name: "Hits", SortKey: "hits", AlbumArtist: "Queen feat. David Bowie",
		AlbumArtists: []read.CreditedArtist{{PID: "a1", Name: "Queen"}, {PID: "a2", Name: "David Bowie"}}, ReleaseGroupPID: "rg1", ItemCount: 1}
	if b, err = json.Marshal(toEntityInfoView(album)); err != nil {
		t.Fatal(err)
	}
	want = `{"kind":"album","pid":"al1","name":"Hits","sortKey":"hits","albumArtist":"Queen feat. David Bowie",` +
		`"albumArtists":[{"pid":"a1","name":"Queen"},{"pid":"a2","name":"David Bowie"}],"releaseGroupPid":"rg1",` +
		`"itemCount":1,"totalDurationMs":0,"libraryPids":[],"primaryLibraryPids":[]}`
	if string(b) != want {
		t.Errorf("json = %s\nwant %s", b, want)
	}

	minimal := &read.EntityInfo{Kind: read.EntityGenre, PID: "g1", Name: "Rock", SortKey: "rock", ItemCount: 3}
	b, err = json.Marshal(toEntityInfoView(minimal))
	if err != nil {
		t.Fatal(err)
	}
	want = `{"kind":"genre","pid":"g1","name":"Rock","sortKey":"rock","itemCount":3,` +
		`"totalDurationMs":0,"libraryPids":[],"primaryLibraryPids":[]}`
	if string(b) != want {
		t.Errorf("json = %s\nwant %s", b, want)
	}
}

// TestAlbumBucketViewJSON: an album's bucket says when it was added and released and whose it is, and
// one of another dimension carries no such object.
func TestAlbumBucketViewJSON(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(bucketViews([]read.Bucket{
		{Key: "al1", Display: "Hits", Count: 2, EntityPID: "al1", Album: &read.AlbumBucket{AddedNS: 900, Year: 2011, OriginalDate: "1981-10-26",
			AlbumArtist: "Queen", AlbumArtists: []read.CreditedArtist{{PID: "a1", Name: "Queen"}}}},
		{Key: "g1", Display: "Rock", Count: 1, EntityPID: "g1"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"key":"al1","display":"Hits","count":2,"entityPid":"al1","album":{"addedNs":900,"year":2011,"originalDate":"1981-10-26",` +
		`"albumArtist":"Queen","albumArtists":[{"pid":"a1","name":"Queen"}]}},{"key":"g1","display":"Rock","count":1,"entityPid":"g1"}]`
	if string(b) != want {
		t.Errorf("json = %s\nwant %s", b, want)
	}
}

// TestEntityStarRateArgValidation checks the star/rate argument errors fire in the
// command itself, before the catalog is opened and its write lock taken. Reaching the
// errors with an empty globals (no database configured) proves they run on the early
// path, ahead of openMutator.
func TestEntityStarRateArgValidation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args []string
		want string
	}{
		// A non-star-able type is rejected before anything opens. An unknown type and a
		// known one that carries no per-user state (series merges, but nothing stars it)
		// refuse on their own grounds.
		{"bad star type", []string{"star", "bogus", "01J0X"}, "unknown entity type"},
		{"bad rate type", []string{"rate", "series", "01J0X", "50"}, "carries no per-user state"},
		// A rating outside 0-100 (or a non-integer, non-"clear") is rejected.
		{"rating over 100", []string{"rate", "album", "01J0X", "150"}, "0-100"},
		{"rating not a number", []string{"rate", "album", "01J0X", "high"}, "0-100"},
		// A malformed --as-of is caught by the shared parser before opening.
		{"bad as-of", []string{"star", "album", "01J0X", "--as-of", "notatime"}, "invalid --as-of"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newEntityCmd(&globals{})
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			cmd.SetArgs(tc.args)
			err := cmd.Execute()
			if err == nil {
				t.Fatalf("args %v: expected a validation error, got nil", tc.args)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("args %v: error = %q, want it to mention %q", tc.args, err, tc.want)
			}
		})
	}
}

// TestEntityClearDurabilityWarning: the caveat rides on an mbid clear alone, and on whether
// files still owe its strip once the call is done
// (EntityEditReport.StripsOwed), not on whether --write-back was asked for. A clear that
// took nothing back and left nothing owed, as on an album that never had an id, says
// nothing.
func TestEntityClearDurabilityWarning(t *testing.T) {
	t.Parallel()
	clear := map[string]string{"mbid": ""}
	owed, none := &model.EntityEditReport{StripsOwed: 2}, &model.EntityEditReport{}
	for _, tc := range []struct {
		name      string
		et        model.MergeEntity
		edits     map[string]string
		writeBack bool
		rep       *model.EntityEditReport
		want      string
	}{
		{"no write-back", model.MergeAlbum, clear, false, owed, "Repeat this clear with --write-back"},
		{"no write-back names the files", model.MergeAlbum, clear, false, owed, "2 member file(s) still name the id"},
		{"no write-back, nothing owed", model.MergeAlbum, clear, false, none, ""},
		{"clean strip", model.MergeAlbum, clear, true, none, ""},
		{"failed strip", model.MergeAlbum, clear, true, owed, "the strip did not reach 2 member file(s)"},
		{"failed strip names the repeat", model.MergeAlbum, clear, true, owed, "Repeat this clear with --write-back"},
		{"release group without write-back", model.MergeReleaseGroup, clear, false, owed, "--force while the field is locked"},
		{"artist", model.MergeArtist, clear, false, owed, "2 file(s) still list the id beside the artist. Repeat this clear with --write-back"},
		{"artist whose files refused", model.MergeArtist, clear, true, owed, "did not come off 2 file(s)"},
		{"artist, nothing owed", model.MergeArtist, clear, false, none, ""},
		// A set is not a clear, so it is not the gesture the caveat is about.
		{"mbid set", model.MergeAlbum, map[string]string{"mbid": "  " + strings.Repeat("a", 8) + "  "}, false, owed, ""},
		{"other field", model.MergeAlbum, map[string]string{"label": ""}, false, owed, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := entityClearDurabilityWarning(tc.et, tc.edits, tc.writeBack, tc.rep)
			if tc.want == "" {
				if got != "" {
					t.Fatalf("warning = %q, want none", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("warning = %q, want it to mention %q", got, tc.want)
			}
			// A cue rip's tracks take no release id from the rip, so its clear is durable
			// and no warning may say otherwise.
			if strings.Contains(got, "cue sheet") {
				t.Fatalf("warning = %q, want no claim about cue rips", got)
			}
		})
	}
}

// TestAClearOfAnIDNoFileNamesSaysNothing: an album id set without --write-back never
// reached the member files, so clearing it leaves nothing on disk to strip, and the clear
// prints no warning and reports no strip owed.
func TestAClearOfAnIDNoFileNamesSaysNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	for i, title := range []string{"One", "Two"} {
		writeAsset(t, filepath.Join(root, "Both", title+".mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: title, Artist: "Alpha", AlbumArtist: "Alpha", Album: "Both", Track: i + 1,
			Audio: testaudio.AudioWithSeed(byte(71 + i)),
		}))
	}
	lib := openCLILib(t, ctx, db, root, false)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 2 {
		t.Fatalf("items = %d (err %v), want 2", len(items), err)
	}
	album := string(items[0].AlbumPID)
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, string) {
		t.Helper()
		cmd := newRootCmd(&globals{})
		var stdout, stderr bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs(append([]string{"--db", db, "--root", root + ":managed:waxbin-native"}, args...))
		if err := cmd.ExecuteContext(ctx); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return stdout.String(), stderr.String()
	}
	const id = "72727272-7272-7272-7272-727272727272"
	run("entity", "edit", "album", album, "--set", "mbid="+id)
	if out, stderr := run("--json", "entity", "edit", "album", album, "--set", "mbid=", "--force"); strings.Contains(out, "stripsOwed") ||
		strings.Contains(stderr, "warning") {
		t.Errorf("clear --json printed %s and %q, want no strip owed and no warning", out, stderr)
	}
	run("entity", "edit", "album", album, "--set", "mbid="+id, "--force")
	if _, stderr := run("entity", "edit", "album", album, "--set", "mbid=", "--force"); strings.Contains(stderr, "warning") {
		t.Errorf("clear printed %q, want no warning", stderr)
	}
}

// TestEntityEditWritesAnArtistsID: `entity edit artist --write-back` puts the id in the files
// and says how many it wrote, and a clear without it says how many still list the id.
func TestEntityEditWritesAnArtistsID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	for i, artist := range []string{"Alpha", "Beta feat. Alpha"} {
		writeAsset(t, filepath.Join(root, "song"+strconv.Itoa(i)+".mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: "Song" + strconv.Itoa(i), Artist: artist, Album: "One", Track: i + 1, Audio: testaudio.AudioWithSeed(byte(81 + i))}))
	}
	lib := openCLILib(t, ctx, db, root, false)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatal(err)
	}
	page, err := lib.EntityPage(ctx, read.EntityArtist, "", 0)
	if err != nil || len(page.Entities) != 2 {
		t.Fatalf("artists = %+v (err %v), want 2", page, err)
	}
	alpha := string(page.Entities[0].PID)
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, string) {
		t.Helper()
		cmd := newRootCmd(&globals{})
		var stdout, stderr bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs(append([]string{"--db", db, "--root", root + ":managed:waxbin-native", "entity", "edit", "artist", alpha, "--set"}, args...))
		if err := cmd.ExecuteContext(ctx); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return stdout.String(), stderr.String()
	}
	const id = "72727272-7272-7272-7272-727272727272"
	out, stderr := run("mbid="+id, "--write-back")
	if !strings.Contains(out, "1 file(s) written") || !strings.Contains(stderr, "MUSICBRAINZ_ARTISTID") || !strings.Contains(stderr, "Beta") {
		t.Errorf("set printed %q and %q, want one file written and the other reported with Beta", out, stderr)
	}
	if out, stderr = run("mbid=", "--force", "--json"); !strings.Contains(out, `"stripsOwed": 1`) || strings.Contains(out, "written") || !strings.Contains(stderr, "1 file(s) still list the id") {
		t.Errorf("clear printed %q and %q, want one file still listing the id", out, stderr)
	}
	if out, stderr = run("mbid=", "--force", "--write-back", "--json"); !strings.Contains(out, `"written": 1`) || strings.Contains(out, "stripsOwed") || stderr != "" {
		t.Errorf("clear with write-back printed %q and %q, want the file written and nothing owed", out, stderr)
	}
}

// TestEntityClearHintFollowsTheMembers: the way to strip the files later names where the
// members went. A clear that merged the entity away names the survivor and the rule for
// paying through it, and one that moved albums to another group names them and the
// one-file detach.
func TestEntityClearHintFollowsTheMembers(t *testing.T) {
	t.Parallel()
	clear := map[string]string{"mbid": ""}
	merged := entityClearDurabilityWarning(model.MergeAlbum, clear, false,
		&model.EntityEditReport{MergedInto: "al2", StripsOwed: 1})
	for _, want := range []string{"al2", "if it holds no id", "set its id again with --write-back"} {
		if !strings.Contains(merged, want) {
			t.Errorf("merged hint = %q, want it to mention %q", merged, want)
		}
	}
	if strings.Contains(merged, "Repeat this clear") {
		t.Errorf("merged hint = %q, want no repeat on a pid that is gone", merged)
	}
	moved := entityClearDurabilityWarning(model.MergeReleaseGroup, clear, false,
		&model.EntityEditReport{MovedAlbums: []model.PID{"al3", "al4"}, StripsOwed: 3})
	for _, want := range []string{"Repeat this clear", "al3, al4", "waxbin detach <item> --write-back"} {
		if !strings.Contains(moved, want) {
			t.Errorf("moved hint = %q, want it to mention %q", moved, want)
		}
	}
}

// TestParseEntityRating covers the `entity rate` rating argument: a 0-100 integer, a
// case-insensitive "clear" keyword to a nil pointer (the clear), and out-of-range or
// non-numeric input rejected.
func TestParseEntityRating(t *testing.T) {
	t.Parallel()
	for _, clear := range []string{"clear", "CLEAR", "Clear", "cLeAr"} {
		got, err := parseEntityRating(clear)
		if err != nil || got != nil {
			t.Errorf("parseEntityRating(%q) = (%v, %v), want (nil, nil)", clear, got, err)
		}
	}
	if got, err := parseEntityRating("80"); err != nil || got == nil || *got != 80 {
		t.Errorf("parseEntityRating(\"80\") = (%v, %v), want (80, nil)", got, err)
	}
	if got, err := parseEntityRating("0"); err != nil || got == nil || *got != 0 {
		t.Errorf("parseEntityRating(\"0\") = (%v, %v), want (0, nil)", got, err)
	}
	for _, bad := range []string{"150", "-1", "high", "", "8.5"} {
		if _, err := parseEntityRating(bad); err == nil {
			t.Errorf("parseEntityRating(%q) = nil error, want a validation error", bad)
		}
	}
}

// TestEntityPlayStateViewJSON pins the `entity state --json` payload shape: the change
// stamps are decimal strings (the ns-precision contract shared with playStateView), a
// zero stamp and an unset rating are omitted, and starred is always present.
func TestEntityPlayStateViewJSON(t *testing.T) {
	t.Parallel()
	full := &model.EntityPlayState{
		Kind: model.MergeAlbum, EntityPID: "al1", Rating: 80, HasRating: true,
		Starred: true, StarredAt: 100, RatingChangedAt: 200, StarredChangedAt: 100, UpdatedAt: 300,
	}
	b, err := json.Marshal(toEntityPlayStateView(full))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"kind":"album","entityPid":"al1","rating":80,"starred":true,` +
		`"starredAt":"100","ratingChangedAt":"200","starredChangedAt":"100","updatedAt":"300"}`
	if string(b) != want {
		t.Errorf("json = %s\nwant %s", b, want)
	}

	zero := &model.EntityPlayState{Kind: model.MergeArtist, EntityPID: "ar1"}
	b, err = json.Marshal(toEntityPlayStateView(zero))
	if err != nil {
		t.Fatal(err)
	}
	want = `{"kind":"artist","entityPid":"ar1","starred":false}`
	if string(b) != want {
		t.Errorf("json = %s\nwant %s", b, want)
	}
}

// TestEntityStateListText: entity stars and entity ratings print each entity's rating,
// whether it is starred and when its state last changed, a dash for what it lacks.
func TestEntityStateListText(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	printEntityStates(&buf, []model.EntityPlayState{
		{Kind: model.MergeAlbum, EntityPID: "al1", Rating: 80, HasRating: true, Starred: true, UpdatedAt: 300},
		{Kind: model.MergeAlbum, EntityPID: "al2", Rating: 0, HasRating: true},
	})
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("printed %q, want two lines", buf.String())
	}
	for i, want := range [][]string{
		{"album", "al1", "80/100", "starred", time.Unix(0, 300).Format(time.RFC3339)},
		{"album", "al2", "0/100", "-", "-"},
	} {
		if got := strings.Fields(lines[i]); strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("line %d = %q, want the fields %v", i, lines[i], want)
		}
	}
}

// TestEntityRenameNamesWhatItMerged: an artist renamed onto another takes along its
// release group of a title the survivor has, and its album sharing the survivor's folder.
// The text names each beside the outcome line, and --json lists every merge, the artist's
// own included.
func TestEntityRenameNamesWhatItMerged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	for i, artist := range []string{"Alpha", "Beta"} {
		writeAsset(t, filepath.Join(root, "Same", artist+".mp3"),
			testaudio.BuildMP3WithAudio("Song "+artist, artist, "Same", i+1, testaudio.AudioWithSeed(byte(91+i))))
	}
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: db,
		Roots: []config.Root{{Path: root, Mode: model.ModeInPlace, Profile: "waxbin-native"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatal(err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 2 {
		t.Fatalf("items = %d (err %v), want 2", len(items), err)
	}
	byArtist := map[string]*model.ItemView{}
	for _, it := range items {
		byArtist[it.Artist] = it
	}
	alpha, beta := byArtist["Alpha"], byArtist["Beta"]
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}

	text, err := runLibraryCmd(t, db, false, "entity", "rename", "artist", string(alpha.ArtistPID), "--set", "name=Beta")
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	for _, line := range []string{
		"artist " + string(alpha.ArtistPID) + " merged into " + string(beta.ArtistPID),
		"release_group " + string(alpha.ReleaseGroupPID) + " merged into " + string(beta.ReleaseGroupPID),
		"album " + string(alpha.AlbumPID) + " merged into " + string(beta.AlbumPID),
	} {
		if !strings.Contains(text, line) {
			t.Errorf("rename printed %q, want a line %q", text, line)
		}
	}
	if n := strings.Count(text, string(alpha.ArtistPID)+" merged into"); n != 1 {
		t.Errorf("rename printed the artist's own merge %d times, want once, on the outcome line", n)
	}
}

// TestEntityMergeViewsJSON pins the --json shape of a report's merges, in the merge
// command's own words.
func TestEntityMergeViewsJSON(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(entityRenameView{Outcome: "merged", Merges: entityMergeViews([]model.EntityMerge{
		{EntityType: model.MergeAlbum, Loser: "al-1", Survivor: "al-2"},
	})})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"merges":[{"entityType":"album","loser":"al-1","survivor":"al-2"}]`) {
		t.Errorf("view = %s, want the merge under its documented names", b)
	}
	if b, _ := json.Marshal(entityRenameView{Outcome: "renamed"}); strings.Contains(string(b), "merges") {
		t.Errorf("view = %s, want no merges key when nothing merged", b)
	}
}

// TestRenameOutcomeLineNamesWhatMoved: the line counts the halves a rename has, so an author
// credited on books alone does not read as having moved no member. The counts are of what
// carries the rename, which a second run of it finds in place, so the line does not say they
// were renamed.
func TestRenameOutcomeLineNamesWhatMoved(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		members, credits int
		want             string
	}{{2, 0, "2 member(s) carry the rename; "}, {2, 1, "2 member(s) and 1 credit(s) carry the rename; "}, {0, 3, "3 credit(s) carry the rename; "}} {
		got := renameOutcomeLine(model.MergeArtist, "p", &model.EntityRenameReport{Outcome: model.EntityRenamed, Members: c.members, Credits: c.credits})
		if !strings.HasPrefix(got, c.want) {
			t.Errorf("line for %d members and %d credits = %q, want it to open %q", c.members, c.credits, got, c.want)
		}
	}
}
