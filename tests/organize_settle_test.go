package tests

import (
	"context"
	"database/sql"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
)

// TestOrganizePlansSettledAlbumYears: a plan files tracks under the album's settled year
// even when a scan's settle failed and left the album's year stale behind it.
func TestOrganizePlansSettledAlbumYears(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	for i, year := range []int{2001, 2002, 2002} {
		writeFile(t, filepath.Join(root, "in", string(rune('a'+i))+".mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: "Song " + string(rune('A'+i)), Artist: "X", AlbumArtist: "X", Album: "A", Track: i + 1, Year: year,
			Audio: testaudio.AudioWithSeed(byte(i + 1)),
		}))
	}
	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	raw, err := sql.Open("sqlite", "file:"+db+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE album SET year = 2001;
		INSERT INTO rollup_dirty(kind, entity_id) SELECT 'album', id FROM album`); err != nil {
		t.Fatalf("leave a failed settle behind: %v", err)
	}
	plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{ProfileName: "waxbin-native"})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if plan.Pending() != 3 {
		t.Fatalf("planned moves = %+v, want the three tracks", plan.Actions)
	}
	for _, a := range plan.Actions {
		if !strings.Contains(filepath.ToSlash(a.Dst), "A (2002)/") {
			t.Errorf("%s planned to %s, want the album's settled year 2002", a.Src, a.Dst)
		}
	}
}

// TestOrganizeTagWriteLeavesTheSourceOfWhatItCopies: organize writes a corrected album artist and
// the numbers into a file it moves. The correction stays the person's and the numbers the file's
// own. Only a compilation's "Various Artists", which the catalog does not hold, is organize's, and one
// artist's best-of with no album artist is given none though it is flagged as one.
func TestOrganizeTagWriteLeavesTheSourceOfWhatItCopies(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name        string
		compilation bool
		beside      string // the artist of another song on the album
		want        map[string]string
	}{
		{"a corrected album artist", false, "", map[string]string{"album_artist": "user"}},
		{"a compilation", true, "Beta", map[string]string{"album_artist": "organize"}},
		{"a best-of", true, "Alpha feat. Beta", map[string]string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root := t.TempDir()
			spec := testaudio.MP3Spec{Title: "Song", Artist: "Alpha", AlbumArtist: "Alfa", Album: "A", Track: 1, TrackTotal: 9, Year: 2001,
				Compilation: c.compilation, Audio: testaudio.AudioWithSeed(1)}
			if c.compilation {
				spec.AlbumArtist = ""
			}
			writeFile(t, filepath.Join(root, "in", "a.mp3"), testaudio.BuildMP3FromSpec(spec))
			files := 1
			if c.beside != "" {
				files, spec.Title, spec.Artist, spec.Track, spec.Audio = 2, "Other", c.beside, 2, testaudio.AudioWithSeed(2)
				writeFile(t, filepath.Join(root, "in", "b.mp3"), testaudio.BuildMP3FromSpec(spec))
			}
			lib, err := openSeeded(t, ctx, waxbin.Options{
				DBPath:   filepath.Join(t.TempDir(), "catalog.db"),
				Profiles: []config.ProfileDef{{Name: "waxbin-native", TagWrite: true}},
				Roots:    []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			scanLib(t, ctx, lib)
			item := itemPIDByTitle(t, ctx, lib, "Song")
			if !c.compilation {
				if err := lib.EditFields(ctx, item, map[string]string{"album_artist": "Alpha"}, waxbin.EditOptions{Lock: model.LockUnchanged}); err != nil {
					t.Fatal(err)
				}
			}
			plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{ProfileName: "waxbin-native"})
			if err != nil {
				t.Fatal(err)
			}
			if rep, err := lib.ApplyOrganize(ctx, plan); err != nil || rep.Moved != files {
				t.Fatalf("organize: %+v (err %v), want every file moved", rep, err)
			}
			rows, err := lib.Provenance(ctx, item)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, r := range rows {
				got[r.Field] = string(r.Source)
			}
			if !maps.Equal(got, c.want) {
				t.Errorf("the item's rows name %v, want %v", got, c.want)
			}
		})
	}
}
