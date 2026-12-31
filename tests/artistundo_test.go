package tests

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
)

// TestAnArtistUndoneByAReviewKeepsTheirIdentity: a file with an artist and no album artist is
// approved to another artist, and the approval is undone, both written to the file. The artist keeps
// their pid, star and MusicBrainz id, and reading the file again changes nothing.
func TestAnArtistUndoneByAReviewKeepsTheirIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const mbid = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2faa"
	for _, c := range []struct {
		name                string
		compilation         bool
		artist, albumArtist string
		dj                  bool // the album artist is somebody else, who keeps their own row
	}{
		{"plain", false, "New", "New", false},
		{"a guest in the approved artist", false, "New feat. Guest", "New", false},
		{"flagged a compilation", true, "New", "New", false},
		{"somebody else's album", false, "New", "DJ X", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			path := filepath.Join(root, "a", "1.mp3")
			writeFile(t, path, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song 1", Artist: "Old", Album: "Upload", Track: 1,
				Compilation: c.compilation, Audio: testaudio.AudioWithSeed(1)}))
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			pid := itemPIDByTitle(t, ctx, lib, "Song 1")
			star := func(artist model.PID) {
				t.Helper()
				if _, err := lib.SetEntityStar(ctx, "", model.MergeArtist, artist, true, nil); err != nil {
					t.Fatal(err)
				}
			}
			old := artistPIDByName(t, ctx, db, "Old")
			star(old)
			if _, err := lib.EditEntity(ctx, model.MergeArtist, old, map[string]string{"mbid": mbid}, waxbin.EntityEditOptions{}); err != nil {
				t.Fatal(err)
			}
			edit := func(artist, albumArtist string) {
				t.Helper()
				if err := lib.EditFields(ctx, pid, map[string]string{"artist": artist, "album_artist": albumArtist}, waxbin.EditOptions{WriteBack: true}); err != nil {
					t.Fatal(err)
				}
			}
			const identityQ = `SELECT a.name || ' ' || COALESCE(a.mbid, '-') || ' starred=' || EXISTS(SELECT 1 FROM entity_play_state es
				WHERE es.entity_type = 'artist' AND es.entity_id = a.id AND es.starred_at IS NOT NULL) FROM artist a WHERE a.pid = ?`
			edit(c.artist, c.albumArtist)
			var dj model.PID
			if c.dj {
				dj = artistPIDByName(t, ctx, db, "DJ X")
				star(dj)
			}
			edit("Old", "")
			for _, when := range []string{"undone", "read again"} {
				v, err := lib.Get(ctx, pid)
				if err != nil {
					t.Fatal(err)
				}
				if c.dj {
					if got := catalogScalar[string](t, ctx, db, identityQ, string(dj)); got != "DJ X - starred=1" || v.ArtistPID == dj {
						t.Errorf("%s: the album artist cleared is %q (the song by %s), want DJ X with the star", when, got, v.ArtistPID)
					}
				} else if got := catalogScalar[string](t, ctx, db, identityQ, string(v.ArtistPID)); v.ArtistPID != old || got != "Old "+mbid+" starred=1" {
					t.Errorf("%s: the song is by %s (%s), want %s as they were", when, v.ArtistPID, got, old)
				}
				if tags := fileTags(t, ctx, path); tags.Artist != "Old" || tags.AlbumArtist != "" {
					t.Errorf("%s: the file says artist %q and album artist %q, want Old and none", when, tags.Artist, tags.AlbumArtist)
				}
				if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
