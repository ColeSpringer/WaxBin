package tests

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
)

// TestTheLastSongOffItsReleaseLeavesTheGuests: both songs of a rip are taken off its release, by one
// call each or together. The song somebody put on the album stays there, on the release, with the ids
// its file was lent, until it is let go too.
func TestTheLastSongOffItsReleaseLeavesTheGuests(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, how := range []string{"detached", "taken off", "taken off together", "detached and written later"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			m := ripAndUpload(t, ctx, releaseX, releaseGroupX)
			m.putOn(t, ctx, m.album, true, nil)
			off := waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged, Album: model.AlbumTarget{Off: true}}
			detach := func(writeBack bool, want int) {
				t.Helper()
				for i, pid := range m.pids[:2] {
					rep, err := m.lib.Detach(ctx, pid, waxbin.DetachOptions{WriteBack: writeBack})
					if err != nil {
						t.Fatal(err)
					}
					if rep.StripsOwed != want {
						t.Errorf("the detach of song %d, written %v, says %d files owe a strip, want %d", i+1, writeBack, rep.StripsOwed, want)
					}
				}
			}
			switch how {
			case "detached":
				detach(true, 0)
			case "detached and written later":
				detach(false, 1)
				detach(true, 0)
			case "taken off":
				for _, pid := range m.pids[:2] {
					if err := m.lib.EditFields(ctx, pid, nil, off); err != nil {
						t.Fatal(err)
					}
				}
			case "taken off together":
				if res, err := m.lib.EditManyFields(ctx, m.pids[:2], nil, off); err != nil || len(res.WriteBackErrors) > 0 {
					t.Fatalf("batch = %+v (err %v)", res, err)
				}
			}
			for i, p := range m.paths {
				release, group := releaseX, releaseGroupX
				if i < 2 {
					release, group = "", ""
				}
				if r, g := fileIDs(t, p); r != release || g != group {
					t.Errorf("song %d's file names %q in %q, want %q in %q", i+1, r, g, release, group)
				}
				if owed := owesAny(t, ctx, m.lib, m.pids[i], model.OwedAlbumMBID, model.OwedReleaseGroupMBID); len(owed) > 0 {
					t.Errorf("song %d's file is owed %q, want nothing of the ids", i+1, owed)
				}
			}
			if got := m.albums(t); got != "112" || m.on(t, 2) != m.album || m.titleOf(t, ctx, 2) != "One "+releaseX {
				t.Errorf("the songs are on albums %s, the last on %q, want it alone on the release", got, m.titleOf(t, ctx, 2))
			}
			m.putOn(t, ctx, "", true, nil)
			if r, g := fileIDs(t, m.paths[2]); r != "" || g != "" {
				t.Errorf("let go, the last song's file names %q in %q, want neither", r, g)
			}
			m.reread(t)
			if got := m.albums(t); got != "112" || m.on(t, 2) == m.album {
				t.Errorf("let go and read again, the songs are on albums %s, want the last on its own", got)
			}
		})
	}
}

// TestAGuestGivesUpAnIDWrittenOverItsOwn: a download of another release was put on the album, whose
// only song is then taken off its release, and is let go itself. Where the album's id was written over
// the download's own it comes off with the hold, and not before. A file that names its own still keeps it.
func TestAGuestGivesUpAnIDWrittenOverItsOwn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, lent := range []bool{true, false} {
		t.Run(fmt.Sprintf("written over %v", lent), func(t *testing.T) {
			t.Parallel()
			m := soloAndUpload(t, ctx, false)
			tagFile(t, ctx, m.paths[2], [][]string{{"MUSICBRAINZ_ALBUMID", releaseY}})
			scanLib(t, ctx, m.lib)
			m.putOn(t, ctx, m.album, lent, nil)
			held, own := releaseX, ""
			if !lent {
				held, own = releaseY, releaseY
			}
			for _, c := range []struct {
				song int
				want string
			}{{0, held}, {2, own}} {
				rep, err := m.lib.Detach(ctx, m.pids[c.song], waxbin.DetachOptions{WriteBack: true})
				if err != nil || rep.StripsOwed != 0 {
					t.Fatalf("detach of song %d = %+v (err %v), want nothing owed", c.song+1, rep, err)
				}
				if r, _ := fileIDs(t, m.paths[2]); r != c.want {
					t.Errorf("song %d detached, the download's file names %q, want %q", c.song+1, r, c.want)
				}
			}
		})
	}
}

// TestAHeldSongMovedMakesNoFold: the songs of an album known by its release are in the trash, all but
// one somebody put there, whose folder is renamed twice by hand. The album needs no fold for that.
func TestAHeldSongMovedMakesNoFold(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := ripAndUpload(t, ctx, releaseX, releaseGroupX)
	m.putOn(t, ctx, m.album, false, nil)
	for _, pid := range m.pids[:2] {
		trashOne(t, ctx, m.lib, pid, model.DeleteTrash)
	}
	for range 2 {
		dir := filepath.Dir(m.path(t, 2))
		if err := os.Rename(dir, dir+" moved"); err != nil {
			t.Fatal(err)
		}
		scanLib(t, ctx, m.lib)
		if page, err := m.lib.EntityFolds(ctx, model.MergeAlbum, "", 10); err != nil || len(page.Folds) > 0 {
			t.Errorf("folds = %+v (err %v), want none", page.Folds, err)
		}
		if m.on(t, 2) != m.album {
			t.Error("the song is off the album")
		}
	}
	gone, err := m.lib.Trash(ctx, false, 0)
	if err != nil || len(gone) != 2 {
		t.Fatalf("trash = %v (err %v), want two files", gone, err)
	}
	for _, e := range gone {
		if err := m.lib.RestoreTrash(ctx, e.PID); err != nil {
			t.Fatal(err)
		}
	}
	m.wantAsItWas(t, ctx, "restored", releaseX, releaseGroupX, true)
}

// openAsking opens and scans a library whose enrichment asks one provider.
func openAsking(t *testing.T, ctx context.Context, db, root string, p enrich.Provider) *waxbin.Library {
	t.Helper()
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: db, EnrichmentProviders: []enrich.Provider{p},
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	scanLib(t, ctx, lib)
	return lib
}

// guestLib is a library with One by Alfa, a song that has no cover and names the release X, and one
// uploaded by a channel that somebody put on it. Its enrichment asks the given provider.
func guestLib(t *testing.T, ctx context.Context, title string, p enrich.Provider) *identified {
	t.Helper()
	root := t.TempDir()
	m := &identified{db: filepath.Join(t.TempDir(), "catalog.db")}
	for i, s := range []testaudio.MP3Spec{{Artist: "Alfa", AlbumArtist: "Alfa", Album: "One"}, {Artist: "Channel", Album: title}} {
		s.Title, s.Track, s.Audio = fmt.Sprint("Song ", i+1), i+1, testaudio.AudioWithSeed(byte(i+1))
		f := filepath.Join(root, []string{"one", "yt"}[i], fmt.Sprintf("%d.mp3", i+1))
		writeFile(t, f, testaudio.BuildMP3FromSpec(s))
		m.paths = append(m.paths, f)
	}
	tagFile(t, ctx, m.paths[0], [][]string{{"MUSICBRAINZ_ALBUMID", releaseX}})
	m.lib = openAsking(t, ctx, m.db, root, p)
	m.pids = []model.PID{itemPIDByTitle(t, ctx, m.lib, "Song 1"), itemPIDByTitle(t, ctx, m.lib, "Song 2")}
	m.album = m.on(t, 0)
	m.putSongOn(t, ctx, 1, m.album)
	return m
}

// TestAGuestsCoverGivesWayToAFetchedOne: the album's own song has no cover, and the one put there has.
// The album takes the cover its release has, whether the guest's came before that was asked for or after.
func TestAGuestsCoverGivesWayToAFetchedOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("the guest's came first %v", before), func(t *testing.T) {
			t.Parallel()
			m := guestLib(t, ctx, "Upload", &enrich.Mock{ProviderName: "covers", Caps: enrich.CapCover,
				EnrichFunc: func(_ context.Context, req enrich.Request) (*enrich.Candidate, error) {
					if req.Type != enrich.TargetRelease {
						return nil, nil
					}
					return &enrich.Candidate{Cover: &model.ArtImage{Data: solidPNG(t, color.RGBA{B: 255, A: 255}), Format: "png"}}, nil
				}})
			cover := func() {
				t.Helper()
				writeFile(t, filepath.Join(filepath.Dir(m.paths[1]), "cover.png"), bigCoverPNG(t, 5))
				scanLib(t, ctx, m.lib)
			}
			if before {
				cover()
			}
			if _, err := m.lib.Enrich(ctx, waxbin.EnrichOptions{}); err != nil {
				t.Fatal(err)
			}
			if !before {
				cover()
			}
			if !hasFetchedCover(t, ctx, m.lib, model.ArtAlbum, m.album) {
				t.Error("the album has no fetched cover")
			}
			// One of the album's own is the first claim all the same.
			writeFile(t, filepath.Join(filepath.Dir(m.paths[0]), "cover.png"), bigCoverPNG(t, 6))
			scanLib(t, ctx, m.lib)
			if hasFetchedCover(t, ctx, m.lib, model.ArtAlbum, m.album) {
				t.Error("the album shows the fetched cover over its own song's")
			}
		})
	}
}

// TestAGuestHoldsTheIDFromNoOther: the album is given its release, by a person or a lookup, and the
// file of the song put on it takes no tags: a WMA, or a rip that several tracks play. The album's own
// file gets the id. The guest's is reported once and leaves nothing for each later pass.
func TestAGuestHoldsTheIDFromNoOther(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, kind := range []string{"wma", "cue rip"} {
		for _, by := range []string{"a person", "a lookup"} {
			t.Run(kind+", "+by, func(t *testing.T) {
				t.Parallel()
				root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
				own := filepath.Join(root, "one", "1.mp3")
				writeFile(t, own, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Own", Artist: "Alfa", AlbumArtist: "Alfa", Album: "One", Track: 1, Audio: testaudio.AudioWithSeed(3)}))
				if kind == "wma" {
					writeFile(t, filepath.Join(root, "yt", "Second.wma"), testaudio.Fixture(t, "lossless-s16.wma"))
				} else {
					writeCueRip(t, filepath.Join(root, "rip"), 7, "First", "Second")
				}
				lib := openAsking(t, ctx, db, root, &enrich.Mock{ProviderName: "discogs", Caps: enrich.CapFields,
					EnrichFunc: func(context.Context, enrich.Request) (*enrich.Candidate, error) { return nil, nil }})
				v, err := lib.Get(ctx, itemPIDByTitle(t, ctx, lib, "Own"))
				if err != nil {
					t.Fatal(err)
				}
				guest := model.PID(catalogScalar[string](t, ctx, db, `SELECT pi.pid FROM playable_item pi JOIN item_file jf ON jf.item_id = pi.id JOIN file f ON f.id = jf.file_id
					WHERE f.path NOT LIKE '%.mp3' ORDER BY pi.id DESC LIMIT 1`))
				if err := lib.EditFields(ctx, guest, nil, waxbin.EditOptions{Lock: model.LockUnchanged, Album: model.AlbumTarget{On: v.AlbumPID}}); err != nil {
					t.Fatal(err)
				}
				opts := waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockUnchanged}
				if by == "a lookup" {
					opts = waxbin.EntityEditOptions{Lock: model.LockUnchanged, Source: model.SourceEnrichment, Provider: "discogs"}
				}
				_, err = lib.EditEntity(ctx, model.MergeAlbum, v.AlbumPID, map[string]string{"mbid": releaseX}, opts)
				if by == "a person" {
					var wb *waxbin.WriteBackError
					if !errors.As(err, &wb) || len(wb.Failures) != 1 || strings.HasSuffix(wb.Failures[0].Path, ".mp3") {
						t.Fatalf("setting the id = %v, want the guest's file reported alone", err)
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					for pass := range 2 {
						res, err := lib.Enrich(ctx, waxbin.EnrichOptions{WriteTags: true})
						if err != nil {
							t.Fatal(err)
						}
						if r := res.Result; r.TagsWritten != 1-pass || r.TagsFailed+r.TagsUnrepresented != 0 || pass == 1 && r.IDsHeld != 0 {
							t.Errorf("pass %d wrote %d files, failed %d, lost a value of %d and holds the id from %d, want the album's own file written once", pass+1, r.TagsWritten, r.TagsFailed, r.TagsUnrepresented, r.IDsHeld)
						}
					}
				}
				if r, _ := fileIDs(t, own); r != releaseX {
					t.Errorf("the album's own file names %q, want its id", r)
				}
			})
		}
	}
}

// TestAGuestUnderItsOwnTitleTakesTheIDsAlone: what is said of an album goes in the files of its songs,
// but for one put there that goes by another album title: it takes the ids. Taken off, its own album is
// what it was. One put there under the album's title takes the rest too.
func TestAGuestUnderItsOwnTitleTakesTheIDsAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	given := map[string]string{"sort": "Uno", "label": "Harvest", "barcode": "0602445790098", "catalog_number": "SHVL 804", "country": "GB"}
	says := func(t *testing.T, path string) string {
		t.Helper()
		return editionTags(t, ctx, path) + "|" + strings.Join(rawTag(t, ctx, path, "ALBUMSORT"), "+")
	}
	for _, own := range []bool{true, false} {
		for _, by := range []string{"an edit", "an edit written later", "a lookup"} {
			t.Run(fmt.Sprintf("a title of its own %v, %s", own, by), func(t *testing.T) {
				t.Parallel()
				m := guestLib(t, ctx, map[bool]string{true: "Upload", false: "One"}[own], &enrich.Mock{ProviderName: "discogs", Caps: enrich.CapFields,
					EnrichFunc: func(_ context.Context, req enrich.Request) (*enrich.Candidate, error) {
						if by != "a lookup" || req.Type != enrich.TargetRelease || req.Title != "One" {
							return nil, nil
						}
						return &enrich.Candidate{Fields: map[string]string{"label": "Harvest"}}, nil
					}})
				if err := m.lib.EditFields(ctx, m.pids[1], nil, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged, Album: model.AlbumTarget{On: m.album}}); err != nil {
					t.Fatal(err)
				}
				picture := func() int {
					return catalogScalar[int](t, ctx, m.db, "SELECT COUNT(*) FROM file WHERE path = ? AND front_hash <> ''", []byte(m.paths[1]))
				}
				all := "Harvest|SHVL 804|0602445790098|GB||Uno"
				switch by {
				case "a lookup":
					all = "Harvest|||||"
					if _, err := m.lib.Enrich(ctx, waxbin.EnrichOptions{WriteTags: true}); err != nil {
						t.Fatal(err)
					}
				case "an edit written later":
					if _, err := m.lib.EditEntity(ctx, model.MergeAlbum, m.album, given, waxbin.EntityEditOptions{Lock: model.LockUnchanged}); err != nil {
						t.Fatal(err)
					}
					if owed := owedOn(t, ctx, m.lib, m.pids[1]); own != (len(owed) == 0) {
						t.Errorf("the guest's file is owed %q", owed)
					}
					fallthrough
				default:
					opts := waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockUnchanged}
					if rep, err := m.lib.EditEntity(ctx, model.MergeAlbum, m.album, given, opts); err != nil || rep.Written != map[bool]int{true: 1, false: 2}[own] {
						t.Fatalf("edit = %+v (err %v)", rep, err)
					}
					if err := m.lib.SetEntityArt(ctx, model.ArtAlbum, m.album, model.ArtRoleFront, bigCoverPNG(t, 3), waxbin.ArtEditOptions{WriteBack: true}); err != nil {
						t.Fatal(err)
					}
					scanLib(t, ctx, m.lib)
					if n := picture(); (n == 0) != own {
						t.Errorf("%d pictures in the guest's file", n)
					}
				}
				if got := says(t, m.paths[0]); got != all {
					t.Errorf("the album's own file says %q, want %q", got, all)
				}
				want := all
				if own {
					want = "|||||"
				}
				if got := says(t, m.paths[1]); got != want {
					t.Errorf("the guest's file says %q, want %q", got, want)
				}
				if r, _ := fileIDs(t, m.paths[1]); r != releaseX {
					t.Errorf("the guest's file names %q, want the album's id", r)
				}
				if owed := owedOn(t, ctx, m.lib, m.pids[1]); len(owed) > 0 {
					t.Errorf("the guest's file is owed %q, want nothing", owed)
				}
				if !own {
					return
				}
				if err := m.lib.EditFields(ctx, m.pids[1], nil, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged, Album: model.AlbumTarget{Off: true}}); err != nil {
					t.Fatal(err)
				}
				m.reread(t)
				if got := albumEdition(t, ctx, m.lib, m.on(t, 1)); m.on(t, 1) == m.album || got != "||||" {
					t.Errorf("taken off, the song is on albums %s, of the edition %q, want its own with nothing said of it", m.albums(t), got)
				}
			})
		}
	}
}

// TestAReplacedEncodeKeepsWhatWasSaidOfTheSong: a download's file is replaced with another encode of
// it, which has no recording id to say it is one. The song that takes its place stays on the album
// somebody put the first on, unless the new file names another release, and keeps what was locked on it
// and what a lookup filled in that the file says nothing of.
func TestAReplacedEncodeKeepsWhatWasSaidOfTheSong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, release := range []string{"", releaseY} {
		t.Run("naming the release "+release, func(t *testing.T) {
			t.Parallel()
			m := ripAndUpload(t, ctx, releaseX, releaseGroupX)
			m.putOn(t, ctx, m.album, true, nil)
			was := m.pids[2]
			lock := waxbin.EditOptions{Lock: model.LockOn}
			if err := m.lib.EditFields(ctx, was, map[string]string{"genre": "Rock", "artist": "Alfa Live"}, lock); err != nil {
				t.Fatal(err)
			}
			if err := m.lib.EditField(ctx, was, "comment", "not locked", waxbin.EditOptions{Lock: model.LockUnchanged}); err != nil {
				t.Fatal(err)
			}
			if err := m.lib.EditField(ctx, was, "composer", "Bacharach", waxbin.EditOptions{Lock: model.LockUnchanged, Source: model.SourceEnrichment, Provider: "discogs"}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := m.lib.SetCredits(ctx, was, model.RoleProducer, []string{"Quincy", "Rick"}, waxbin.CreditEditOptions{Lock: model.LockOn}); err != nil {
				t.Fatal(err)
			}
			if err := m.lib.SetLyrics(ctx, was, &model.Lyrics{Unsynced: "la la", Source: model.SourceUser}, model.LockOn.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			if err := m.lib.SetItemArt(ctx, was, "", bigCoverPNG(t, 9), waxbin.ArtEditOptions{Lock: model.LockOn}); err != nil {
				t.Fatal(err)
			}
			cover := frontOf(t, ctx, m.lib, model.EntityRef{Type: model.ArtTrack, PID: was})
			writeFile(t, m.paths[2], testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song 3", Artist: "Alfa Official", Album: "Upload", Year: 2011, Track: 1, Audio: testaudio.AudioWithSeed(77)}))
			if release != "" {
				tagFile(t, ctx, m.paths[2], [][]string{{"MUSICBRAINZ_ALBUMID", release}})
			}
			scanLib(t, ctx, m.lib)
			if m.pids[2] = itemPIDByTitle(t, ctx, m.lib, "Song 3"); m.pids[2] == was {
				t.Fatal("the song kept its pid; the test's premise is gone")
			}
			for _, when := range []string{"replaced", "read again"} {
				m.wantAsItWas(t, ctx, when, releaseX, releaseGroupX, release == "")
				v, err := m.lib.Get(ctx, m.pids[2])
				if err != nil {
					t.Fatal(err)
				}
				if v.Genre != "Rock" || v.Artist != "Alfa Live" || v.Composer != "Bacharach" || v.Album != "Upload" {
					t.Errorf("%s: the song says %q by %q, written by %q, on %q, want what was locked and filled in, and its file's album", when, v.Genre, v.Artist, v.Composer, v.Album)
				}
				if got := catalogScalar[string](t, ctx, m.db, `SELECT COALESCE(GROUP_CONCAT(a.name, '+' ORDER BY ic.position), '') || ' ' || (SELECT comment FROM track WHERE item_id = pi.id)
					FROM playable_item pi JOIN item_contributor ic ON ic.item_id = pi.id AND ic.role = 'producer' JOIN artist a ON a.id = ic.artist_id WHERE pi.pid = ?`, string(m.pids[2])); got != "Quincy+Rick " {
					t.Errorf("%s: the producers and the comment are %q, want both producers and no comment", when, got)
				}
				if ly, err := m.lib.Lyrics(ctx, m.pids[2]); err != nil || ly == nil || ly.Unsynced != "la la" {
					t.Errorf("%s: lyrics = %+v (err %v), want the locked ones", when, ly, err)
				}
				if got := frontOf(t, ctx, m.lib, model.EntityRef{Type: model.ArtTrack, PID: m.pids[2]}); got != cover {
					t.Errorf("%s: the cover is %q, want %q", when, got, cover)
				}
				if owed := strings.Join(owesAny(t, ctx, m.lib, m.pids[2], "artist", "genre", model.OwedAlbumMBID, model.OwedReleaseGroupMBID), " "); owed != map[bool]string{true: "album.mbid artist genre release_group.mbid", false: "artist genre"}[release == ""] {
					t.Errorf("%s: the new file is owed %q", when, owed)
				}
				m.reread(t)
			}
		})
	}
}

// TestAReplacedEncodeStaysOnALockedAlbum: the song's album was edited and locked, and the encode that
// replaces its file names a release. It stays on the album it was given, and the file owes the strip.
func TestAReplacedEncodeStaysOnALockedAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := ripAndUpload(t, ctx, "", "")
	if err := m.lib.EditField(ctx, m.pids[2], "album", "Mine", waxbin.EditOptions{Lock: model.LockOn}); err != nil {
		t.Fatal(err)
	}
	album := m.on(t, 2)
	writeFile(t, m.paths[2], testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song 3", Artist: "Alfa Official", Album: "Upload", Year: 2011, Track: 1, Audio: testaudio.AudioWithSeed(77)}))
	tagFile(t, ctx, m.paths[2], [][]string{{"MUSICBRAINZ_ALBUMID", releaseY}})
	scanLib(t, ctx, m.lib)
	m.pids[2] = itemPIDByTitle(t, ctx, m.lib, "Song 3")
	for _, when := range []string{"replaced", "read again"} {
		if got := catalogScalar[string](t, ctx, m.db, "SELECT title || ' ' || COALESCE(mbid, '-') FROM album WHERE pid = ?", string(m.on(t, 2))); m.on(t, 2) != album || got != "Mine -" {
			t.Errorf("%s: the song is on %q, want the album it was given", when, got)
		}
		if owing, err := m.lib.ReleaseStripsOwed(ctx, m.pids[2:]); err != nil || len(owing) != 1 {
			t.Errorf("%s: strips owed by %v (err %v), want the song's file to", when, owing, err)
		}
		m.reread(t)
	}
}

// TestOrganizeFilesAGuestUnderItsOwnArtist: the folder has the album's title and year, and the artist
// of the song somebody put there.
func TestOrganizeFilesAGuestUnderItsOwnArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := ripAndUpload(t, ctx, releaseX, releaseGroupX)
	m.putOn(t, ctx, m.album, true, nil)
	plan, err := m.lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range plan.Actions {
		want := "Alfa/One (1975)"
		if a.ItemPID == m.pids[2] {
			want = "Alfa Official/One (1975)"
		}
		if got := filepath.ToSlash(filepath.Dir(a.RelDst)); got != want {
			t.Errorf("%s goes to %s, want %s", a.Src, got, want)
		}
	}
}
