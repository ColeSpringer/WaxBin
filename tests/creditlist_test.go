package tests

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
)

const (
	alphaMBID = "a1a1a1a1-a1a1-a1a1-a1a1-a1a1a1a1a1a1"
	betaMBID  = "b2b2b2b2-b2b2-b2b2-b2b2-b2b2b2b2b2b2"
)

// writeCreditedSong writes a song crediting each of artists in an ARTIST value of its own
// beside the ids given, the way Picard tags a joint credit.
func writeCreditedSong(t *testing.T, ctx context.Context, path, title, album string, seed byte, artists, ids []string) {
	t.Helper()
	writeFile(t, path, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: title, Artist: artists[0], Album: album, Track: int(seed),
		Audio: testaudio.AudioWithSeed(seed)}))
	edits := []meta.TagEdit{{Key: "ARTIST", Values: artists}}
	if len(ids) > 0 {
		edits = append(edits, meta.TagEdit{Key: meta.ArtistIDTagKey, Values: ids})
	}
	if _, err := meta.NewWriter().Apply(ctx, path, edits); err != nil {
		t.Fatalf("tag %s: %v", path, err)
	}
}

// fileTags reads the tags of the file at path.
func fileTags(t *testing.T, ctx context.Context, path string) model.Tags {
	t.Helper()
	fm, err := meta.NewReader().Read(ctx, path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return fm.Tags
}

// creditNames lists the names an item credits in one role, in order.
func creditNames(t *testing.T, ctx context.Context, lib *waxbin.Library, pid model.PID, role model.ContributorRole) []string {
	t.Helper()
	credits, err := lib.Credits(ctx, pid)
	if err != nil {
		t.Fatalf("credits: %v", err)
	}
	var out []string
	for _, c := range credits {
		if c.Role == role {
			out = append(out, c.Name)
		}
	}
	return out
}

// TestAnUnchangedArtistWriteBackLeavesTheFilesList: the artist sent back as it stands, with
// write-back, leaves a file stating two artists stating the same two beside both their ids,
// and a scan filing it again finds the two. That holds after one of them was merged into
// another spelling, which the file goes on naming its own way.
func TestAnUnchangedArtistWriteBackLeavesTheFilesList(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name     string
		artists  []string
		merged   bool
		credited int
	}{
		{"as scanned", []string{"Alpha", "Beta"}, false, 2},
		{"after a merge", []string{"The Alpha", "Beta"}, true, 2},
		{"after a merge of the two", []string{"Alpha", "The Alpha"}, true, 1},
		{"a name holding a comma", []string{"Tyler, The Creator", "Beta"}, false, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			src := filepath.Join(root, "song.mp3")
			writeCreditedSong(t, ctx, src, "Song", "One", 1, c.artists, []string{alphaMBID, betaMBID})
			writeCreditedSong(t, ctx, filepath.Join(root, "other.mp3"), "Other", "Two", 2, []string{"Alpha"}, nil)
			db := filepath.Join(t.TempDir(), "catalog.db")
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			if c.merged {
				if _, err := lib.Merge(ctx, model.MergeArtist, artistPIDByName(t, ctx, db, "Alpha"), artistPIDByName(t, ctx, db, "The Alpha")); err != nil {
					t.Fatalf("merge: %v", err)
				}
			}
			pid := itemPIDByTitle(t, ctx, lib, "Song")
			v, err := lib.Get(ctx, pid)
			if err != nil {
				t.Fatal(err)
			}
			if err := lib.EditFields(ctx, pid, map[string]string{"artist": v.Artist, "genre": "Rock"},
				waxbin.EditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
				t.Fatalf("edit: %v", err)
			}
			tags := fileTags(t, ctx, src)
			if !slices.Equal(tags.Artists, c.artists) || !slices.Equal(tags.MBArtistIDs, []string{alphaMBID, betaMBID}) {
				t.Errorf("file credits %q with ids %q, want %q with both ids", tags.Artists, tags.MBArtistIDs, c.artists)
			}
			if tags.Genre != "Rock" {
				t.Errorf("genre on disk = %q, want the field edited beside it", tags.Genre)
			}
			if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
				t.Fatalf("rescan: %v", err)
			}
			if got := creditNames(t, ctx, lib, pid, model.RoleArtist); len(got) != c.credited {
				t.Errorf("credited artists after the rescan = %q, want %d", got, c.credited)
			}
		})
	}
}

// TestAnArtistOneIDNamesKeepsItsID: a file's one id says "AC / DC" is one artist though the
// text reads as two. Sending that artist back with write-back, as the field or as the
// credit, credits nobody else, so the id stays in the file.
func TestAnArtistOneIDNamesKeepsItsID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, credit := range []bool{false, true} {
		t.Run(map[bool]string{false: "as the field", true: "as the credit"}[credit], func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			src := filepath.Join(root, "song.mp3")
			writeCreditedSong(t, ctx, src, "Song", "One", 1, []string{"AC / DC"}, []string{alphaMBID})
			lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
			scanLib(t, ctx, lib)
			pid := itemPIDByTitle(t, ctx, lib, "Song")
			if got := creditNames(t, ctx, lib, pid, model.RoleArtist); !slices.Equal(got, []string{"AC / DC"}) {
				t.Fatalf("credited artists = %q; the test's premise is gone", got)
			}
			var err error
			if credit {
				_, _, err = lib.SetCredits(ctx, pid, model.RoleArtist, []string{"AC / DC"}, waxbin.CreditEditOptions{WriteBack: true})
			} else {
				err = lib.EditFields(ctx, pid, map[string]string{"artist": "AC / DC"}, waxbin.EditOptions{WriteBack: true})
			}
			if err != nil {
				t.Fatalf("edit: %v", err)
			}
			if got := fileTags(t, ctx, src); got.Artist != "AC / DC" || !slices.Equal(got.MBArtistIDs, []string{alphaMBID}) {
				t.Errorf("file credits %q with ids %q, want AC / DC with its id", got.Artist, got.MBArtistIDs)
			}
		})
	}
}

// TestAnOwedCreditPaidThroughItsFieldWritesTheList: a credit set in the catalog alone and
// paid later by sending the artist field back with write-back puts each name in a value of
// its own, as the credit's own write-back would.
func TestAnOwedCreditPaidThroughItsFieldWritesTheList(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "song.mp3")
	writeCreditedSong(t, ctx, src, "Song", "One", 1, []string{"Alpha", "Beta"}, nil)
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "Song")
	want := []string{"Alpha", "gamma"}
	if _, _, err := lib.SetCredits(ctx, pid, model.RoleArtist, want, waxbin.CreditEditOptions{Lock: model.LockOn}); err != nil {
		t.Fatalf("credit: %v", err)
	}
	v, err := lib.Get(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.EditFields(ctx, pid, map[string]string{"artist": v.Artist},
		waxbin.EditOptions{Lock: model.LockUnchanged, Force: model.ForceAll, WriteBack: true}); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if got := fileTags(t, ctx, src).Artists; !slices.Equal(got, want) {
		t.Errorf("file credits %q, want %q, one value each", got, want)
	}
	if got := owedOn(t, ctx, lib, pid); len(got) != 0 {
		t.Errorf("owed after the write = %v, want none", got)
	}
}

// TestAnUnchangedAuthorWriteBackLeavesTheFilesAuthors: a book's author and narrator show
// their people joined with a comma, which no reader splits, so sending the display back
// with write-back writes the people apart and a rescan credits each of them again.
func TestAnUnchangedAuthorWriteBackLeavesTheFilesAuthors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "omens.m4b"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Good Omens", Artist: "Neil Gaiman; Terry Pratchett", AlbumArtist: "Neil Gaiman; Terry Pratchett", Album: "Good Omens",
		TXXX: []testaudio.TXXXFrame{{Desc: "NARRATOR", Value: "Michael Sheen & David Tennant"}}}))
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	books, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
	if err != nil || len(books) != 1 {
		t.Fatalf("books = %d (err %v), want one", len(books), err)
	}
	pid, narrator := books[0].PID, "Michael Sheen, David Tennant"
	if books[0].Artist != "Neil Gaiman, Terry Pratchett" {
		t.Fatalf("author display = %q; the test's premise is gone", books[0].Artist)
	}
	if err := lib.EditFields(ctx, pid, map[string]string{"author": books[0].Artist, "narrator": narrator, "title": "Good Omens"},
		waxbin.EditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if got := creditNames(t, ctx, lib, pid, model.RoleAuthor); !slices.Equal(got, []string{"Neil Gaiman", "Terry Pratchett"}) {
		t.Errorf("authors after the rescan = %q, want the two", got)
	}
	if got := creditNames(t, ctx, lib, pid, model.RoleNarrator); !slices.Equal(got, []string{"Michael Sheen", "David Tennant"}) {
		t.Errorf("narrators after the rescan = %q, want the two", got)
	}
}

// TestEnrichedNarratorsAreWrittenApart: two narrators a provider names reach the file as
// two, so a rescan of it credits both rather than one named for the pair.
func TestEnrichedNarratorsAreWrittenApart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "omens.m4b"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Good Omens", Artist: "Neil Gaiman", AlbumArtist: "Neil Gaiman", Album: "Good Omens"}))
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath: filepath.Join(t.TempDir(), "catalog.db"),
		Roots:  []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		EnrichmentProviders: []enrich.Provider{&enrich.Mock{ProviderName: "audnexus", Caps: enrich.CapBookMeta,
			EnrichFunc: func(_ context.Context, req enrich.Request) (*enrich.Candidate, error) {
				if req.Type != enrich.TargetBook {
					return nil, nil
				}
				return &enrich.Candidate{Fields: map[string]string{"narrator": "Michael Sheen; David Tennant"}}, nil
			}}},
		WriteEnrichmentTags: true,
	})
	if err != nil {
		t.Fatalf("open library: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "Good Omens")
	if _, err := lib.Enrich(ctx, waxbin.EnrichOptions{}); err != nil {
		t.Fatalf("enrich: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if got := creditNames(t, ctx, lib, pid, model.RoleNarrator); !slices.Equal(got, []string{"Michael Sheen", "David Tennant"}) {
		t.Errorf("narrators after the rescan = %q, want the two the provider named", got)
	}
}
