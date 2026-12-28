package tests

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
)

// someBandMB answers a search for Some Band and the lookup of its id, and finds nobody
// else.
func someBandMB(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := strings.ToLower(r.URL.Query().Get("query"))
		switch {
		case r.URL.Path == "/artist" && strings.Contains(q, "some band"):
			_, _ = w.Write([]byte(`{"artists":[{"id":"sb-mbid","name":"Some Band","sort-name":"Some Band","score":100}]}`))
		case r.URL.Path == "/artist/sb-mbid":
			_, _ = w.Write([]byte(`{"id":"sb-mbid","name":"Some Band","sort-name":"Some Band","aliases":[{"name":"Some Band UK"}]}`))
		case q != "":
			_, _ = w.Write([]byte(`{"artists":[],"release-groups":[],"releases":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// TestAReviewRevertLeavesTheMatchBehind is the review revert end to end: a download
// credited to Some Band is matched to that band by name, and the review credits it to the
// channel that uploaded it, an artist that stands, or to a name no artist holds. Either way
// the artist the download is credited to carries none of Some Band's identity, and a pass
// after the revert, which finds nobody under the new name, leaves it so. Credited to Some Band
// again, a renamed artist is that band with its match, and a band that was left to nobody is
// matched by the next pass.
func TestAReviewRevertLeavesTheMatchBehind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name, to string
		back     []string // Some Band's id once it is credited again, and after a pass
	}{
		{"onto the standing channel artist", "The Channel", []string{"", "sb-mbid"}},
		{"onto a free name", "My Upload", []string{"sb-mbid"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			db := filepath.Join(t.TempDir(), "catalog.db")
			writeFile(t, filepath.Join(root, "download.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
				Title: "Download", Artist: "Some Band", Album: "Download - Single", Audio: testaudio.AudioWithSeed(1)}))
			writeFile(t, filepath.Join(root, "vlog.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
				Title: "Vlog", Artist: "The Channel", Album: "Vlog - Single", Audio: testaudio.AudioWithSeed(2)}))
			lib, err := openSeeded(t, ctx, waxbin.Options{
				DBPath:     db,
				Roots:      []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
				Enrichment: enrichTestConfig(someBandMB(t).URL),
			})
			if err != nil {
				t.Fatalf("open library: %v", err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			scanLib(t, ctx, lib)
			artistsOnly := waxbin.EnrichOptions{Phases: []model.EnrichPhase{model.EnrichPhaseArtist}}
			if _, err := lib.Enrich(ctx, artistsOnly); err != nil {
				t.Fatalf("enrich: %v", err)
			}
			band := artistPIDByName(t, ctx, db, "Some Band")
			if info, err := lib.EntityByPID(ctx, read.EntityArtist, band); err != nil || info.MBID != "sb-mbid" {
				t.Fatalf("Some Band after the pass = %+v (err %v), want it matched", info, err)
			}

			item := itemPIDByTitle(t, ctx, lib, "Download")
			if err := lib.EditFields(ctx, item, map[string]string{"artist": c.to}, waxbin.EditOptions{Lock: model.LockOn}); err != nil {
				t.Fatalf("revert: %v", err)
			}
			if _, err := lib.Enrich(ctx, artistsOnly); err != nil {
				t.Fatalf("enrich after the revert: %v", err)
			}
			v, err := lib.Get(ctx, item)
			if err != nil {
				t.Fatal(err)
			}
			info, err := lib.EntityByPID(ctx, read.EntityArtist, v.ArtistPID)
			if err != nil {
				t.Fatal(err)
			}
			if info.Name != c.to || info.MBID != "" || len(info.Aliases) != 0 {
				t.Errorf("the download's artist = %q with id %q and aliases %q, want %s with neither",
					info.Name, info.MBID, info.Aliases, c.to)
			}

			if err := lib.EditFields(ctx, item, map[string]string{"artist": "Some Band"}, waxbin.EditOptions{Lock: model.LockOn, Force: true, WriteBack: true}); err != nil {
				t.Fatalf("credit the band again: %v", err)
			}
			if c.to == "My Upload" {
				rows, err := lib.EntityCuration(ctx, model.MergeArtist, artistPIDByName(t, ctx, db, "Some Band"))
				if err != nil || len(rows) != 1 || rows[0].Provider != "musicbrainz" {
					t.Errorf("Some Band's id is told of by %+v (err %v), want the match that gave it", rows, err)
				}
			}
			for _, want := range c.back {
				if got := artistIDs(t, ctx, db, "Some Band")["Some Band"]; got != want {
					t.Errorf("Some Band's id = %q, want %q", got, want)
				}
				if _, err := lib.Enrich(ctx, artistsOnly); err != nil {
					t.Fatalf("enrich after the credit went back: %v", err)
				}
			}
		})
	}
}

// TestOrganizeTakesTheIDOffARecreditedAlbumArtist: a Picard file's album artist is
// re-credited catalog-only with no lock, and organize's tag write puts the new name in the
// file. The id the file listed beside the old name goes in the same write, so a scan
// reading the file again gives it to nobody.
func TestOrganizeTakesTheIDOffARecreditedAlbumArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const oldID = "f2f2f2f2-f2f2-f2f2-f2f2-f2f2f2f2f2f2"
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Song", Artist: "Performer", AlbumArtist: "Old", Album: "One", Track: 1,
		TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Artist Id", Value: oldID}}}))
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath:   filepath.Join(t.TempDir(), "catalog.db"),
		Profiles: []config.ProfileDef{{Name: "waxbin-native", TagWrite: true}},
		Roots:    []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open library: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	scanLib(t, ctx, lib)
	item := itemPIDByTitle(t, ctx, lib, "Song")
	if err := lib.EditFields(ctx, item, map[string]string{"album_artist": "New"}, waxbin.EditOptions{Lock: model.LockOff}); err != nil {
		t.Fatalf("re-credit: %v", err)
	}
	all := query.New(query.EntityItems).Build()
	plan, err := lib.PlanOrganize(ctx, all, waxbin.OrganizeOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if _, err := lib.ApplyOrganize(ctx, plan); err != nil {
		t.Fatalf("organize: %v", err)
	}
	v, err := lib.Get(ctx, item)
	if err != nil {
		t.Fatal(err)
	}
	fm, err := meta.NewReader().Read(ctx, v.DisplayPath)
	if err != nil {
		t.Fatalf("read tags: %v", err)
	}
	if fm.Tags.AlbumArtist != "New" || len(fm.Tags.MBAlbumArtistIDs) != 0 {
		t.Errorf("file's album artist = %q with ids %q, want New with none", fm.Tags.AlbumArtist, fm.Tags.MBAlbumArtistIDs)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
		t.Fatalf("re-resolving rescan: %v", err)
	}
	if v, err = lib.Get(ctx, item); err != nil {
		t.Fatal(err)
	}
	info, err := lib.EntityByPID(ctx, read.EntityArtist, v.AlbumArtistPID)
	if err != nil || info.Name != "New" || info.MBID != "" {
		t.Errorf("album artist after the rescan = %+v (err %v), want New with no id", info, err)
	}
}
