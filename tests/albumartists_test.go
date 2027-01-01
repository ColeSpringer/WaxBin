package tests

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
)

// jointAlbum is a library of two songs off one album, each file stating its album artists in
// a value each beside both their ids.
type jointAlbum struct {
	lib    *waxbin.Library
	db     string
	files  []string
	items  []model.PID
	album  model.PID
	artist map[string]model.PID
}

func newJointAlbum(t *testing.T, ctx context.Context) jointAlbum {
	t.Helper()
	root := t.TempDir()
	j := jointAlbum{db: filepath.Join(t.TempDir(), "catalog.db"), artist: map[string]model.PID{}}
	for i, title := range []string{"One", "Two"} {
		p := filepath.Join(root, "album", title+".mp3")
		writeCreditedSong(t, ctx, p, title, "Joint", byte(i+1), []string{"Guest"}, nil)
		tagFile(t, ctx, p, [][]string{{"ALBUMARTIST", "Alpha", "Beta"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID, betaMBID}})
		j.files = append(j.files, p)
	}
	j.lib = openManaged(t, ctx, j.db, root)
	scanLib(t, ctx, j.lib)
	for _, title := range []string{"One", "Two"} {
		j.items = append(j.items, itemPIDByTitle(t, ctx, j.lib, title))
	}
	j.album = albumPIDByTitle(t, ctx, j.db, "Joint")
	for _, name := range []string{"Alpha", "Beta"} {
		j.artist[name] = artistPIDByName(t, ctx, j.db, name)
	}
	return j
}

// want checks what every song's file and catalog say of its album artists, that the ids
// beside them are ids, and that both songs sit on the album they started on.
func (j jointAlbum) want(t *testing.T, ctx context.Context, step, shown string, credited, stated, ids []string) {
	t.Helper()
	for i, pid := range j.items {
		v, err := j.lib.Get(ctx, pid)
		if err != nil {
			t.Fatal(err)
		}
		if v.AlbumArtist != shown || v.AlbumPID != j.album {
			t.Errorf("%s: %s shows %q on album %s, want %q on %s", step, v.Title, v.AlbumArtist, v.AlbumPID, shown, j.album)
		}
		if got := creditNames(t, ctx, j.lib, pid, model.RoleAlbumArtist); !slices.Equal(got, credited) {
			t.Errorf("%s: %s credits album artists %q, want %q", step, v.Title, got, credited)
		}
		if got := rawTag(t, ctx, j.files[i], "ALBUMARTIST"); !slices.Equal(got, stated) {
			t.Errorf("%s: %s states ALBUMARTIST %q, want %q", step, v.Title, got, stated)
		}
		if got := rawTag(t, ctx, j.files[i], meta.AlbumArtistIDTagKey); !slices.Equal(got, ids) {
			t.Errorf("%s: %s lists album artist ids %q, want %q", step, v.Title, got, ids)
		}
	}
}

// rescan files every song again as its tags say, locks and all.
func (j jointAlbum) rescan(t *testing.T, ctx context.Context) {
	t.Helper()
	if _, err := j.lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true, IgnoreLocks: true}); err != nil {
		t.Fatalf("rescan: %v", err)
	}
}

// TestBothAlbumArtistsAFileStates: a file stating its album artists one by one is an album by
// both. The catalog shows and credits both and gives each their own id, and renaming either
// changes their name alone, in the catalog and the files.
func TestBothAlbumArtistsAFileStates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	j := newJointAlbum(t, ctx)
	both := []string{alphaMBID, betaMBID}
	j.want(t, ctx, "as scanned", "Alpha, Beta", []string{"Alpha", "Beta"}, []string{"Alpha", "Beta"}, both)
	for name, id := range map[string]string{"Alpha": alphaMBID, "Beta": betaMBID} {
		if got := catalogScalar[string](t, ctx, j.db, "SELECT COALESCE(mbid, '') FROM artist WHERE name = ?", name); got != id {
			t.Errorf("%s's id = %q, want %s", name, got, id)
		}
	}
	for _, r := range []struct {
		from, to, shown string
		names           []string
	}{
		{"Alpha", "Gamma", "Gamma, Beta", []string{"Gamma", "Beta"}},
		{"Beta", "Delta", "Gamma, Delta", []string{"Gamma", "Delta"}},
	} {
		rep, err := j.lib.RenameEntity(ctx, model.MergeArtist, j.artist[r.from], map[string]string{"name": r.to}, waxbin.RenameOptions{WriteBack: true})
		if err != nil {
			t.Fatalf("rename %s: %v", r.from, err)
		}
		if rep.Members != 2 || rep.Credits != 0 {
			t.Errorf("rename %s = %+v, want both songs as members", r.from, rep)
		}
		j.want(t, ctx, "after renaming "+r.from, r.shown, r.names, r.names, both)
		j.rescan(t, ctx)
		j.want(t, ctx, "after a rescan", r.shown, r.names, r.names, both)
		if got := artistPIDByName(t, ctx, j.db, r.to); got != j.artist[r.from] {
			t.Errorf("%s = %s, want %s's pid %s", r.to, got, r.from, j.artist[r.from])
		}
	}
	if n := catalogScalar[int](t, ctx, j.db, "SELECT COUNT(*) FROM artist"); n != 3 {
		t.Errorf("artists = %d, want the two and the guest", n)
	}
}

// TestAnEditedAlbumArtistReplacesTheWholeCredit: an edit shows both album artists, so what it
// says is the whole of the credit. The file takes text as it was typed and names a value
// each, so one song read again on its own stays on the album. An album artist the credit still
// names keeps their id, where everybody it names has one.
func TestAnEditedAlbumArtistReplacesTheWholeCredit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name, sent, shown string
		names, stated     []string
		ids               []string
		edit              func(j jointAlbum, sent string, names []string) error
	}{
		{"the field to one name", "Delta", "Delta", []string{"Delta"}, []string{"Delta"}, nil, nil},
		{"the field to the first alone", "Alpha", "Alpha", []string{"Alpha"}, []string{"Alpha"}, []string{alphaMBID}, nil},
		{"the field to two names", "Alpha; Delta", "Alpha; Delta", []string{"Alpha", "Delta"}, []string{"Alpha; Delta"}, nil, nil},
		{"the same two typed apart", "Alpha; Beta", "Alpha; Beta", []string{"Alpha", "Beta"}, []string{"Alpha; Beta"}, []string{alphaMBID, betaMBID}, nil},
		{"one name where it stands", "Delta, Beta", "Delta, Beta", []string{"Delta", "Beta"}, []string{"Delta", "Beta"}, nil, nil},
		{"the credit to two names", "", "Beta, Delta", []string{"Beta", "Delta"}, []string{"Beta", "Delta"}, nil, func(j jointAlbum, _ string, names []string) error {
			for _, pid := range j.items {
				if _, _, err := j.lib.SetCredits(ctx, pid, model.RoleAlbumArtist, names, waxbin.CreditEditOptions{Lock: model.LockOff, WriteBack: true}); err != nil && !idsKeptOut(err) {
					return err
				}
			}
			return nil
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			j := newJointAlbum(t, ctx)
			edit := c.edit
			if edit == nil {
				edit = func(j jointAlbum, sent string, _ []string) error {
					_, err := j.lib.EditManyFields(ctx, j.items, map[string]string{"album_artist": sent}, waxbin.EditOptions{Lock: model.LockOff, WriteBack: true})
					return err
				}
			}
			if err := edit(j, c.sent, c.names); err != nil {
				t.Fatalf("edit: %v", err)
			}
			j.want(t, ctx, "edited", c.shown, c.names, c.stated, c.ids)
			if got := catalogScalar[string](t, ctx, j.db, "SELECT a.name FROM release_group rg JOIN artist a ON a.id = rg.primary_artist_id"); got != c.names[0] {
				t.Errorf("the album is filed under %q, want %q", got, c.names[0])
			}
			tagFile(t, ctx, j.files[0], [][]string{{"COMMENT", "retagged elsewhere"}})
			scanLib(t, ctx, j.lib)
			j.want(t, ctx, "with one song read again", c.shown, c.names, c.stated, c.ids)
			j.rescan(t, ctx)
			j.want(t, ctx, "after a rescan", c.shown, c.names, c.stated, c.ids)
		})
	}
}

// TestAnAlbumMixingOneAndTwoAlbumArtistsStaysOne: tracks of an album stating its first album
// artist alone, beside others stating both and others only as their own artists, are filed
// together under the first, in the catalog and in the folder an organize gives them.
func TestAnAlbumMixingOneAndTwoAlbumArtistsStaysOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	for i, tags := range [][]string{{"ALBUMARTIST", "Alpha", "Beta"}, {"ALBUMARTIST", "Alpha"}, {"ARTIST", "Alpha", "Guest"}, {"ARTIST", "Alpha"}} {
		p := filepath.Join(root, "album", string(rune('a'+i))+".mp3")
		writeCreditedSong(t, ctx, p, string(rune('a'+i)), "Joint", byte(i+1), []string{"Guest"}, nil)
		tagFile(t, ctx, p, [][]string{tags})
	}
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Errorf("albums = %d, want one", n)
	}
	plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	for _, a := range plan.Actions {
		if got := filepath.Dir(a.RelDst); got != filepath.Join("Alpha", "Joint") {
			t.Errorf("%s would go to %s, want Alpha/Joint", filepath.Base(a.Src), got)
		}
	}
}

// TestBothAuthorsAnAudiobookStates: an audiobook stating its authors in an ALBUMARTIST value
// each credits both. A rescan of the file as an edit of one author leaves it credits both
// still, and the book keeps its pid.
func TestBothAuthorsAnAudiobookStates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db, src := filepath.Join(t.TempDir(), "catalog.db"), filepath.Join(root, "omens.m4b")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Good Omens", Album: "Good Omens", Artist: "N. Gaiman"}))
	tagFile(t, ctx, src, [][]string{{"ALBUMARTIST", "N. Gaiman", "Terry Pratchett"}})
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	pid := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM playable_item"))
	if got := creditNames(t, ctx, lib, pid, model.RoleAuthor); !slices.Equal(got, []string{"N. Gaiman", "Terry Pratchett"}) {
		t.Fatalf("authors = %q, want both", got)
	}
	if _, err := lib.RenameEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, db, "N. Gaiman"), map[string]string{"name": "Neil Gaiman"},
		waxbin.RenameOptions{WriteBack: true}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	want := []string{"Neil Gaiman", "Terry Pratchett"}
	if got := rawTag(t, ctx, src, "ALBUMARTIST"); !slices.Equal(got, want) {
		t.Errorf("ALBUMARTIST = %q, want %q", got, want)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true, IgnoreLocks: true}); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if got := creditNames(t, ctx, lib, pid, model.RoleAuthor); !slices.Equal(got, want) {
		t.Errorf("authors after a rescan = %q, want %q", got, want)
	}
}

// TestOrganizeTagWriteLeavesBothAlbumArtists: organize files the album under its first artist,
// as the catalog does, and, writing the album artist into the files as it goes, leaves them
// stating both beside their ids.
func TestOrganizeTagWriteLeavesBothAlbumArtists(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "in", "song.mp3")
	writeCreditedSong(t, ctx, src, "Song", "Joint", 1, []string{"Guest"}, nil)
	tagFile(t, ctx, src, [][]string{{"ALBUMARTIST", "Alpha", "Beta"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID, betaMBID}})
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath:   filepath.Join(t.TempDir(), "catalog.db"),
		Roots:    []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "mine"}},
		Profiles: []config.ProfileDef{{Name: "mine", Music: "{albumartist}/{album}/{title}.{ext}", TagWrite: true}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	scanLib(t, ctx, lib)
	plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if rep, err := lib.ApplyOrganize(ctx, plan); err != nil || rep.Moved != 1 {
		t.Fatalf("apply = %+v (err %v), want the song moved", rep, err)
	}
	dst := filepath.Join(root, "Alpha", "Joint", "Song.mp3")
	if got := rawTag(t, ctx, dst, "ALBUMARTIST"); !slices.Equal(got, []string{"Alpha", "Beta"}) {
		t.Errorf("ALBUMARTIST = %q, want both", got)
	}
	if got := rawTag(t, ctx, dst, meta.AlbumArtistIDTagKey); !slices.Equal(got, []string{alphaMBID, betaMBID}) {
		t.Errorf("album artist ids = %q, want both", got)
	}
}

// TestEditingOneNameLeavesTheOther: a track's two artists and a book's two authors are shown
// joined with a comma. Correcting one of them in that text corrects one, in the catalog and
// the file, and taking one out takes out one.
func TestEditingOneNameLeavesTheOther(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		file, field, key, was, sent string
		role                        model.ContributorRole
		tags                        [][]string
		want, stated                []string
	}{
		{"song.mp3", "artist", "ARTIST", "Alfa, Beta", "Alpha, Beta", model.RoleArtist,
			[][]string{{"ARTIST", "Alfa", "Beta"}}, []string{"Alpha", "Beta"}, []string{"Alpha", "Beta"}},
		{"song.mp3", "artist", "ARTIST", "Alpha, Beta", "Alpha", model.RoleArtist,
			[][]string{{"ARTIST", "Alpha", "Beta"}}, []string{"Alpha"}, []string{"Alpha"}},
		{"book.m4b", "author", "ALBUMARTIST", "Neil Gayman, Terry Pratchett", "Neil Gaiman, Terry Pratchett", model.RoleAuthor,
			[][]string{{"ALBUMARTIST", "Neil Gayman & Terry Pratchett"}}, []string{"Neil Gaiman", "Terry Pratchett"}, []string{"Neil Gaiman; Terry Pratchett"}},
	} {
		t.Run(c.was+" to "+c.sent, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			db, src := filepath.Join(t.TempDir(), "catalog.db"), filepath.Join(root, c.file)
			writeFile(t, src, testaudio.BuildMP3("Title", "x", "Title", 1))
			tagFile(t, ctx, src, c.tags)
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			pid := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM playable_item"))
			if v, err := lib.Get(ctx, pid); err != nil || v.Artist != c.was {
				t.Fatalf("shown %+v (err %v), want %q; the test's premise is gone", v, err, c.was)
			}
			if err := lib.EditFields(ctx, pid, map[string]string{c.field: c.sent}, waxbin.EditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
				t.Fatalf("edit: %v", err)
			}
			if got := creditNames(t, ctx, lib, pid, c.role); !slices.Equal(got, c.want) {
				t.Errorf("credited %q, want %q", got, c.want)
			}
			if got := rawTag(t, ctx, src, c.key); !slices.Equal(got, c.stated) {
				t.Errorf("%s = %q, want %q", c.key, got, c.stated)
			}
			if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
				t.Fatalf("rescan: %v", err)
			}
			if got := creditNames(t, ctx, lib, pid, c.role); !slices.Equal(got, c.want) {
				t.Errorf("credited %q after a rescan, want %q", got, c.want)
			}
		})
	}
}

// TestAlbumArtistsSetByNameSurviveARescan: two album artists given by name to one song of an
// album go into its file a value each, though it held one, so a rescan finds the same two on
// the album they were put on, and the other song where it was.
func TestAlbumArtistsSetByNameSurviveARescan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tone := testaudio.ReferenceSignal(44100, time.Second)
	for name, data := range map[string]func(t *testing.T) []byte{
		"song.mp3":  func(*testing.T) []byte { return testaudio.BuildMP3("x", "x", "x", 1) },
		"song.flac": func(t *testing.T) []byte { return testaudio.EncodeAs(t, "flac", "", 44100, tone) },
		"song.m4a":  func(t *testing.T) []byte { return testaudio.Fixture(t, "sample.m4a") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			db, src, other := filepath.Join(t.TempDir(), "catalog.db"), filepath.Join(root, name), filepath.Join(root, "other.mp3")
			writeFile(t, src, data(t))
			tagFile(t, ctx, src, [][]string{{"TITLE", "Song"}, {"ARTIST", "Guest"}, {"ALBUM", "One"}, {"ALBUMARTIST", "Alpha"}})
			writeCreditedSong(t, ctx, other, "Other", "One", 2, []string{"Guest"}, nil)
			tagFile(t, ctx, other, [][]string{{"ALBUMARTIST", "Alpha"}})
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			pid, want := itemPIDByTitle(t, ctx, lib, "Song"), []string{"Alpha", "Beta"}
			if _, _, err := lib.SetCredits(ctx, pid, model.RoleAlbumArtist, want, waxbin.CreditEditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
				t.Fatalf("credit: %v", err)
			}
			if got := rawTag(t, ctx, src, "ALBUMARTIST"); !slices.Equal(got, want) {
				t.Errorf("ALBUMARTIST = %q, want %q", got, want)
			}
			album := func(title string) string {
				return catalogScalar[string](t, ctx, db, "SELECT al.pid || ' ' || t.album_artist FROM track t JOIN album al ON al.id = t.album_id JOIN playable_item pi ON pi.id = t.item_id WHERE pi.title = ?", title)
			}
			song, sibling := album("Song"), album("Other")
			if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
				t.Fatalf("rescan: %v", err)
			}
			if s, o := album("Song"), album("Other"); s != song || o != sibling {
				t.Errorf("after a rescan the songs sit on %q and %q, want %q and %q", s, o, song, sibling)
			}
		})
	}
}
