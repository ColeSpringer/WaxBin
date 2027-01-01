package tests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
)

// owedFields lists what an item's files are owed, in order.
func owedFields(t *testing.T, ctx context.Context, db string, pid model.PID) string {
	t.Helper()
	return catalogScalar[string](t, ctx, db, `SELECT COALESCE(GROUP_CONCAT(tag_key, ' '), '') FROM (SELECT d.tag_key FROM file_diagnostic d
		JOIN item_file f ON f.file_id = d.file_id JOIN playable_item pi ON pi.id = f.item_id
		WHERE pi.pid = ? AND d.code = 'tag_write_owed' ORDER BY d.tag_key)`, string(pid))
}

// TestASongRestoredAfterARenameKeepsIt: an album is renamed, its artist too and a song's
// credits set, while that song is in the trash. Its file knows none of it, so restored it
// comes back as the catalog has it since, on the album it was on, owed what it does not say. A
// write-back pays that. What was changed before the file was trashed is the file's to say.
func TestASongRestoredAfterARenameKeepsIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name      string
		writeBack bool
		lock      model.LockChange
		byHand    bool
	}{
		{"in the catalog alone", false, model.LockUnchanged, false},
		{"locked", false, model.LockOn, false},
		{"with write-back", true, model.LockUnchanged, false},
		{"with write-back and locked", true, model.LockOn, false},
		{"and the file put back by hand", true, model.LockUnchanged, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			db := filepath.Join(t.TempDir(), "catalog.db")
			kept, gone := filepath.Join(root, "in", "kept.mp3"), filepath.Join(root, "in", "gone.mp3")
			writeCreditedSong(t, ctx, kept, "Kept", "One", 1, []string{"Alfa"}, nil)
			writeCreditedSong(t, ctx, gone, "Gone", "One", 2, []string{"Alfa"}, nil)
			tagFile(t, ctx, gone, [][]string{{"GENRE", "Rock"}})
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			pid := itemPIDByTitle(t, ctx, lib, "Gone")
			album, artist := albumPIDByTitle(t, ctx, db, "One"), artistPIDByName(t, ctx, db, "Alfa")
			if err := lib.EditField(ctx, pid, "genre", "Jazz", waxbin.EditOptions{Lock: model.LockUnchanged}); err != nil {
				t.Fatal(err)
			}
			trashOne(t, ctx, lib, pid, model.DeleteTrash)

			ro := waxbin.RenameOptions{WriteBack: c.writeBack, Lock: c.lock}
			if _, err := lib.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "Uno"}, ro); err != nil {
				t.Fatalf("rename the album: %v", err)
			}
			if _, err := lib.RenameEntity(ctx, model.MergeArtist, artist, map[string]string{"name": "Alpha"}, ro); err != nil {
				t.Fatalf("rename the artist: %v", err)
			}
			if _, _, err := lib.SetCredits(ctx, pid, model.RoleProducer, []string{"Ann"}, waxbin.CreditEditOptions{Lock: c.lock}); err != nil {
				t.Fatalf("credit: %v", err)
			}

			entries, err := lib.Trash(ctx, false, 0)
			if err != nil || len(entries) != 1 {
				t.Fatalf("trash = %d entries (err %v), want one", len(entries), err)
			}
			if c.byHand {
				if err := os.Rename(entries[0].TrashDisplay, gone); err != nil {
					t.Fatal(err)
				}
				scanLib(t, ctx, lib)
			} else if err := lib.RestoreTrash(ctx, entries[0].PID); err != nil {
				t.Fatalf("restore: %v", err)
			}

			v, err := lib.Get(ctx, pid)
			if err != nil {
				t.Fatal(err)
			}
			if v.State != model.StatePresent || v.Album != "Uno" || v.Artist != "Alpha" || v.AlbumPID != album || v.ArtistPID != artist {
				t.Errorf("restored: %s, %q by %q on %s, want it present, Uno by Alpha on %s", v.State, v.Album, v.Artist, v.AlbumPID, album)
			}
			if v.Genre != "Rock" {
				t.Errorf("genre = %q, want the file's Rock, changed in the catalog before it was trashed", v.Genre)
			}
			if got := creditNames(t, ctx, lib, pid, model.RoleProducer); !slices.Equal(got, []string{"Ann"}) {
				t.Errorf("producers = %q, want Ann", got)
			}
			if got := owedFields(t, ctx, db, pid); got != "album artist credit.producer" {
				t.Errorf("the file is owed %q, want the album, the artist and the producer", got)
			}
			if got := rawTag(t, ctx, gone, "ALBUM"); !slices.Equal(got, []string{"One"}) {
				t.Errorf("ALBUM = %q, want the file as it was", got)
			}

			if err := lib.EditFields(ctx, pid, map[string]string{"album": "Uno", "artist": "Alpha"}, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged, Force: model.ForceAll}); err != nil {
				t.Fatalf("write back: %v", err)
			}
			if got := owedFields(t, ctx, db, pid); got != "credit.producer" {
				t.Errorf("once written back the file is owed %q, want the producer", got)
			}
			if got := rawTag(t, ctx, gone, "ALBUM"); !slices.Equal(got, []string{"Uno"}) {
				t.Errorf("ALBUM = %q, want Uno", got)
			}
			// The entry of a file put back by hand stays in the trash's list. The file is there to
			// be read from then on, and has the last word on what no lock holds.
			if err := lib.EditField(ctx, pid, "genre", "Jazz", waxbin.EditOptions{Lock: model.LockUnchanged}); err != nil {
				t.Fatal(err)
			}
			tagFile(t, ctx, gone, [][]string{{"GENRE", "Blues"}})
			scanLib(t, ctx, lib)
			if v, err := lib.Get(ctx, pid); err != nil || v.Genre != "Blues" {
				t.Errorf("genre = %q (err %v), want what the file was given since", v.Genre, err)
			}
			if rep, err := lib.VerifyDerived(ctx); err != nil || !rep.Consistent() {
				t.Errorf("verify = %+v (err %v), want consistent", rep, err)
			}
		})
	}
}

// TestABookRestoredAfterAnEditKeepsIt: the same for an audiobook retitled in the trash.
func TestABookRestoredAfterAnEditKeepsIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db, src := filepath.Join(t.TempDir(), "catalog.db"), filepath.Join(root, "omens.m4b")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Good Omenz", Album: "Good Omenz", AlbumArtist: "Neil Gaiman"}))
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	pid := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM playable_item"))
	trashOne(t, ctx, lib, pid, model.DeleteTrash)
	edits := map[string]string{"title": "Good Omens", "author": "Neil Gaiman & Terry Pratchett"}
	if err := lib.EditFields(ctx, pid, edits, waxbin.EditOptions{Lock: model.LockUnchanged}); err != nil {
		t.Fatal(err)
	}
	entries, err := lib.Trash(ctx, false, 0)
	if err != nil || len(entries) != 1 {
		t.Fatalf("trash = %d entries (err %v), want one", len(entries), err)
	}
	if err := lib.RestoreTrash(ctx, entries[0].PID); err != nil {
		t.Fatalf("restore: %v", err)
	}
	v, err := lib.Get(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	if v.State != model.StatePresent || v.Title != "Good Omens" || v.Artist != "Neil Gaiman, Terry Pratchett" {
		t.Errorf("restored: %s, %q by %q, want it present as edited", v.State, v.Title, v.Artist)
	}
	if got := creditNames(t, ctx, lib, pid, model.RoleAuthor); !slices.Equal(got, []string{"Neil Gaiman", "Terry Pratchett"}) {
		t.Errorf("authors = %q, want both", got)
	}
	if got := owedFields(t, ctx, db, pid); got != "author title" {
		t.Errorf("the file is owed %q, want the author and the title", got)
	}
}

// TestAPartRestoredAfterAnEditStaysWithItsBook: a book of two files is retitled while one of
// them is in the trash, by an edit or by hand in the other's tags. Restored, that one is the
// book's part again. What an edit gave the book stands over what the file says, and the file
// alone is owed it.
func TestAPartRestoredAfterAnEditStaysWithItsBook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, how := range []string{"edited", "written back", "retagged by hand"} {
		for _, gone := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s, part %d gone", how, gone), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				db := filepath.Join(t.TempDir(), "catalog.db")
				part := func(n int) string { return filepath.Join(root, "Omens", fmt.Sprintf("%02d.mp3", n)) }
				for n := 1; n <= 2; n++ {
					writeFile(t, part(n), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Good Omenz", Album: "Good Omenz",
						AlbumArtist: "Neil Gaiman", Genre: "Audiobook", Track: n, Audio: testaudio.AudioWithSeed(byte(n))}))
				}
				lib := openManaged(t, ctx, db, root)
				scanLib(t, ctx, lib)
				pid := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM playable_item"))
				plan, err := lib.PlanDeleteFiles(ctx, []model.PID{model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM file WHERE display_path = ?", part(gone)))}, model.DeleteTrash)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := lib.ApplyDelete(ctx, plan); err != nil {
					t.Fatal(err)
				}
				edits := map[string]string{"title": "Good Omens", "author": "Terry Pratchett", "narrator": "Ann", "genre": "Fantasy"}
				if how == "retagged by hand" {
					tagFile(t, ctx, part(3-gone), [][]string{{"ALBUM", "Good Omens"}, {"TITLE", "Good Omens"}, {"ALBUMARTIST", "Terry Pratchett"}, {"NARRATOR", "Ann"}, {"GENRE", "Fantasy"}})
					scanLib(t, ctx, lib)
				} else if err := lib.EditFields(ctx, pid, edits, waxbin.EditOptions{WriteBack: how == "written back", Lock: model.LockUnchanged}); err != nil {
					t.Fatal(err)
				}
				entries, err := lib.Trash(ctx, false, 0)
				if err != nil || len(entries) != 1 {
					t.Fatalf("trash = %d entries (err %v), want one", len(entries), err)
				}
				if err := lib.RestoreTrash(ctx, entries[0].PID); err != nil {
					t.Fatal(err)
				}
				books := func() string {
					return catalogScalar[string](t, ctx, db, `SELECT GROUP_CONCAT(pi.pid || ' ' || pi.title || ' by ' || b.author || ', parts ' ||
						(SELECT COUNT(*) FROM item_file f WHERE f.item_id = pi.id), ' | ') FROM playable_item pi JOIN book b ON b.item_id = pi.id`)
				}
				want := string(pid) + " Good Omens by Terry Pratchett, parts 2"
				if got := books(); got != want {
					t.Errorf("restored: %s, want %s", got, want)
				}
				if how != "retagged by hand" {
					if got := catalogScalar[string](t, ctx, db, "SELECT narrator || ', ' || genre FROM book"); got != "Ann, Fantasy" {
						t.Errorf("restored, the narrator and the genre are %q, want what the edit gave", got)
					}
				}
				for n := 1; n <= 2; n++ {
					owed, wantOwed := catalogScalar[string](t, ctx, db, `SELECT COALESCE(GROUP_CONCAT(tag_key, ' '), '') FROM (SELECT d.tag_key FROM file_diagnostic d
						JOIN file f ON f.id = d.file_id WHERE f.display_path = ? AND d.code = 'tag_write_owed' ORDER BY d.tag_key)`, part(n)), ""
					if how == "edited" || how == "written back" && n == gone {
						wantOwed = "author genre narrator title"
					}
					if owed != wantOwed {
						t.Errorf("part %d is owed %q, want %q", n, owed, wantOwed)
					}
				}
				if how == "written back" {
					if err := lib.EditFields(ctx, pid, edits, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
						t.Fatal(err)
					}
					if got := owedFields(t, ctx, db, pid); got != "" {
						t.Errorf("written back, the book is still owed %q", got)
					}
				}
				if how != "edited" {
					if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
						t.Fatal(err)
					}
					if got := books(); got != want {
						t.Errorf("read again: %s, want %s", got, want)
					}
				}
			})
		}
	}
}

// TestABetterEncodingRestoredAfterAnEditKeepsIt: the FLAC of a song also held as an MP3 is in the
// trash while the song is edited and the MP3 written. Restored, it is the song's first file again,
// and the edit stands over its tags.
func TestABetterEncodingRestoredAfterAnEditKeepsIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	samples := testaudio.RichSignal(22050, 2, testaudio.MusicalPartials, 52)
	const rec = "4e2b1b2a-0000-4000-8000-0000000000d2"
	for _, ext := range []string{"mp3", "flac"} {
		if err := os.MkdirAll(filepath.Join(root, ext), 0o755); err != nil {
			t.Fatal(err)
		}
		tagFile(t, ctx, stageRecording(t, filepath.Join(root, ext), ext, samples, rec), [][]string{{"GENRE", "Rock"}})
	}
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	pid := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM playable_item"))
	flac := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM file WHERE display_path LIKE '%.flac'"))
	plan, err := lib.PlanDeleteFiles(ctx, []model.PID{flac}, model.DeleteTrash)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ApplyDelete(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if err := lib.EditField(ctx, pid, "genre", "Jazz", waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
		t.Fatal(err)
	}
	entries, err := lib.Trash(ctx, false, 0)
	if err != nil || len(entries) != 1 {
		t.Fatalf("trash = %d entries (err %v), want one", len(entries), err)
	}
	if err := lib.RestoreTrash(ctx, entries[0].PID); err != nil {
		t.Fatal(err)
	}
	v, err := lib.Get(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Ext(v.DisplayPath) != ".flac" || v.Genre != "Jazz" {
		t.Errorf("restored: %s, genre %q, want the FLAC first and the edit's Jazz", v.DisplayPath, v.Genre)
	}
	if got := catalogScalar[string](t, ctx, db, `SELECT GROUP_CONCAT(d.tag_key || ' by ' || substr(f.display_path, -4)) FROM file_diagnostic d
		JOIN file f ON f.id = d.file_id WHERE d.code = 'tag_write_owed'`); got != "genre by flac" {
		t.Errorf("owed: %q, want the genre by the FLAC alone", got)
	}
}

// TestATrashedCopyLeavesItsBookToItsTags: a book has a second copy of its file, which goes to
// the trash before the book is retitled. Nothing assigns the file that stands to the book, so a
// title another program gives it afterwards is read.
func TestATrashedCopyLeavesItsBookToItsTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, how := range []string{"written back", "retagged by hand"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			db := filepath.Join(t.TempDir(), "catalog.db")
			src, dup := filepath.Join(root, "Omens", "omens.mp3"), filepath.Join(root, "Copy", "omens.mp3")
			for _, p := range []string{src, dup} {
				writeFile(t, p, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Good Omenz", Album: "Good Omenz", AlbumArtist: "Neil Gaiman", Genre: "Audiobook"}))
			}
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			pid := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM playable_item"))
			standing := catalogScalar[string](t, ctx, db, "SELECT f.display_path FROM item_file e JOIN file f ON f.id = e.file_id WHERE e.role = 'primary'")
			other := catalogScalar[string](t, ctx, db, "SELECT pid FROM file WHERE display_path <> ?", standing)
			plan, err := lib.PlanDeleteFiles(ctx, []model.PID{model.PID(other)}, model.DeleteTrash)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := lib.ApplyDelete(ctx, plan); err != nil {
				t.Fatal(err)
			}
			if how == "retagged by hand" {
				tagFile(t, ctx, standing, [][]string{{"ALBUM", "Good Omens"}, {"TITLE", "Good Omens"}})
				scanLib(t, ctx, lib)
			} else if err := lib.EditFields(ctx, pid, map[string]string{"title": "Good Omens"}, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
				t.Fatal(err)
			}
			if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM assigned_part"); n != 0 {
				t.Errorf("%d files are assigned to the book, want none", n)
			}
			if how == "retagged by hand" {
				tagFile(t, ctx, standing, [][]string{{"ALBUM", "Good Omens Again"}, {"TITLE", "Good Omens Again"}})
				scanLib(t, ctx, lib)
				if got := catalogScalar[string](t, ctx, db, "SELECT GROUP_CONCAT(title, ' | ') FROM playable_item"); got != "Good Omens Again" {
					t.Errorf("retitled by another program, the catalog holds %q", got)
				}
			}
		})
	}
}
