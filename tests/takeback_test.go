package tests

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/scan"
	"github.com/colespringer/waxbin/waxerr"
)

// takeBackOne asks for one imported file back at its staged path and returns what became of it.
func takeBackOne(t *testing.T, ctx context.Context, lib *waxbin.Library, f inbox.FileOutcome) inbox.TakenBack {
	t.Helper()
	rep, err := lib.TakeBack(ctx, []inbox.TakeBackFile{{FilePID: f.FilePID, Dst: f.Src, Essence: f.EssenceHash}})
	if err != nil || len(rep.Files) != 1 {
		t.Fatalf("TakeBack = %+v (err %v), want one file answered for", rep, err)
	}
	return rep.Files[0]
}

// takeBackAll asks for imported files back in the order given, each at its staged path, in one call.
func takeBackAll(t *testing.T, ctx context.Context, lib *waxbin.Library, files ...inbox.FileOutcome) *inbox.TakeBackReport {
	t.Helper()
	var ask []inbox.TakeBackFile
	for _, f := range files {
		ask = append(ask, inbox.TakeBackFile{FilePID: f.FilePID, Dst: f.Src, Essence: f.EssenceHash})
	}
	rep, err := lib.TakeBack(ctx, ask)
	if err != nil {
		t.Fatalf("TakeBack: %v", err)
	}
	for _, f := range rep.Files {
		if f.Code != "" {
			t.Errorf("%s was not taken back: %s (%s)", f.Src, f.Code, f.Reason)
		}
	}
	return rep
}

// importParts imports a book handed over in n parts, from url, and returns what each did.
func importParts(t *testing.T, ctx context.Context, lib *waxbin.Library, n int, url string) []inbox.FileOutcome {
	t.Helper()
	var files []waxbin.AcquiredFile
	for i := 1; i <= n; i++ {
		f := stageSpec(t, "part.mp3", titled("Chapter", byte(60+i)))
		f.Part = i
		files = append(files, f)
	}
	res, err := lib.ImportAcquiredUnit(ctx, files, model.KindBook, waxbin.AcquiredMeta{SourceType: model.SourceYouTube, SourceURL: url,
		Book: &waxbin.AcquiredBook{Title: "Dune", Author: "Frank Herbert", Parts: n}})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := lib.ApplyImport(ctx, res.Plan)
	if err != nil || rep.Imported != n {
		t.Fatalf("import = %+v (err %v), want %d parts in", rep, err, n)
	}
	return rep.Files
}

// importFrom imports a song acquired from url and returns what that did.
func importFrom(t *testing.T, ctx context.Context, lib *waxbin.Library, spec testaudio.MP3Spec, url string, dup model.DupPolicy) inbox.FileOutcome {
	t.Helper()
	res, err := lib.ImportAcquired(ctx, stageSpec(t, "v.mp3", spec), model.KindTrack, waxbin.AcquiredMeta{SourceType: model.SourceYouTube, SourceURL: url, DupPolicy: dup})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := lib.ApplyImport(ctx, res.Plan)
	if err != nil || rep.Imported != 1 {
		t.Fatalf("import = %+v (err %v), want one file in", rep, err)
	}
	return rep.Files[0]
}

// commentOn edits an item and locks the edit, as an approval or a listener does.
func commentOn(t *testing.T, ctx context.Context, lib *waxbin.Library, item model.PID, field, value string) {
	t.Helper()
	if err := lib.EditField(ctx, item, field, value, waxbin.EditOptions{Lock: model.LockOn}); err != nil {
		t.Fatal(err)
	}
}

// givenTo lists what an item holds that somebody gave it: the fields edited, looked up or locked,
// where it was acquired from, and its lyrics.
func givenTo(t *testing.T, ctx context.Context, lib *waxbin.Library, item model.PID) []string {
	t.Helper()
	prov, err := lib.Provenance(ctx, item)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, p := range prov {
		out = append(out, p.Field)
	}
	if a, err := lib.Acquisition(ctx, item); err == nil {
		out = append(out, "from "+a.SourceURL)
	} else if !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Fatal(err)
	}
	if ly, err := lib.Lyrics(ctx, item); err == nil && ly.HasContent() {
		out = append(out, "lyrics")
	}
	return out
}

// TestFilesOfOneItemAreTakenBackInAnyOrder: the first part of a book goes and the second becomes its
// primary, and the better of a song's two encodings, or the first of its two copies, goes and the
// other takes its place. Asked for in the same call, those go as well, and nothing of the import is
// left in the library, nor on the item what it was given before the last of its files came in. The
// other way round comes to the same.
func TestFilesOfOneItemAreTakenBackInAnyOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id := []testaudio.TXXXFrame{{Desc: "MUSICBRAINZ_TRACKID", Value: "11111111-1111-4111-8111-111111111111"}}
	for name, imported := range map[string]func(t *testing.T, lib *waxbin.Library) []inbox.FileOutcome{
		"parts": func(t *testing.T, lib *waxbin.Library) []inbox.FileOutcome {
			return importParts(t, ctx, lib, 3, "https://example.test/book")
		},
		"encodings": func(t *testing.T, lib *waxbin.Library) []inbox.FileOutcome {
			better := importFrom(t, ctx, lib, testaudio.MP3Spec{Title: "Song", Artist: "A", Album: "R", TXXX: id, Audio: testaudio.FramesAt(320, 60, 1)}, "https://example.test/a", "")
			commentOn(t, ctx, lib, better.ItemPID, "comment", "approved")
			other := importFrom(t, ctx, lib, testaudio.MP3Spec{Title: "Song", Artist: "A", Album: "S", TXXX: id, Audio: testaudio.FramesAt(128, 60, 2)}, "https://example.test/b", "")
			return []inbox.FileOutcome{better, other}
		},
		"copies": func(t *testing.T, lib *waxbin.Library) []inbox.FileOutcome {
			first := importFrom(t, ctx, lib, testaudio.MP3Spec{Title: "Song", Artist: "A", Album: "R", Audio: testaudio.AudioWithSeed(1)}, "https://example.test/a", "")
			commentOn(t, ctx, lib, first.ItemPID, "comment", "approved")
			second := importFrom(t, ctx, lib, testaudio.MP3Spec{Title: "Song", Artist: "A", Album: "S", Audio: testaudio.AudioWithSeed(1)}, "https://example.test/b", model.DupAllow)
			return []inbox.FileOutcome{first, second}
		},
	} {
		for _, order := range []string{"first first", "last first"} {
			t.Run(name+" "+order, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
				files := imported(t, lib)
				for _, f := range files[1:] {
					if f.ItemPID != files[0].ItemPID {
						t.Fatalf("imported as %+v, want the files of one item", files)
					}
				}
				if order == "last first" {
					slices.Reverse(files)
				}
				rep := takeBackAll(t, ctx, lib, files...)
				if rep.Taken != len(files) || !rep.Files[len(files)-1].Archived {
					t.Errorf("taken back = %+v, want all %d and the item archived by the last", rep.Files, len(files))
				}
				if s, r := stateOf(t, ctx, lib, files[0].ItemPID), reasonOf(t, ctx, lib, files[0].ItemPID); s != model.StateArchived || r != model.ArchiveTakenBack {
					t.Errorf("item = %s (%s), want it archived as taken back", s, r)
				}
				for _, f := range files {
					if !fileExists(f.Src) {
						t.Errorf("%s is not where it was staged", f.Src)
					}
				}
				if left, err := os.ReadDir(root); err != nil || len(left) != 0 {
					t.Errorf("left in the library: %v (err %v), want its root alone", left, err)
				}
				if left := givenTo(t, ctx, lib, files[0].ItemPID); len(left) != 0 {
					t.Errorf("left on the item: %q, want nothing of the import", left)
				}
				verifyClean(t, ctx, lib)
			})
		}
	}
}

// TestATakeBackForgetsAnImportOneOfItsFilesHasLeft: the first part of a download turns out to be bad and
// is deleted, for good or to the trash, and then the rest is taken back. What the import gave the
// book when that part came in goes too, so the download approved again has the origin it is approved
// with. A part put back from the trash before that is one of the import's like the others.
func TestATakeBackForgetsAnImportOneOfItsFilesHasLeft(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, mode := range map[string]model.DeleteMode{"deleted": model.DeletePermanent, "trashed": model.DeleteTrash, "restored": model.DeleteTrash} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
			parts := importParts(t, ctx, lib, 3, "https://example.test/wrong")
			book := parts[0].ItemPID
			plan, err := lib.PlanDeleteFiles(ctx, []model.PID{parts[0].FilePID}, mode)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := lib.ApplyDelete(ctx, plan); err != nil {
				t.Fatal(err)
			}
			back := parts[1:]
			if name == "restored" {
				restoreTrashed(t, ctx, lib)
				files, err := lib.ItemFiles(ctx, book)
				if err != nil || len(files) != 3 {
					t.Fatalf("parts = %+v (err %v), want three again", files, err)
				}
				i := slices.IndexFunc(files, func(f model.ItemFileRef) bool { return f.DisplayPath == parts[0].Path })
				parts[0].FilePID = files[i].FilePID
				back = append(back, parts[0])
			}
			takeBackAll(t, ctx, lib, back...)
			if left := givenTo(t, ctx, lib, book); len(left) != 0 {
				t.Errorf("left on the book: %q, want nothing of the import", left)
			}
			again := importParts(t, ctx, lib, 3, "https://example.test/right")
			if a, err := lib.Acquisition(ctx, again[0].ItemPID); err != nil || again[0].ItemPID != book || a.SourceURL != "https://example.test/right" {
				t.Errorf("approved again: origin %+v of %s (err %v), want the new one on %s", a, again[0].ItemPID, err, book)
			}
			verifyClean(t, ctx, lib)
		})
	}
}

// restoreTrashed puts back the one file in the trash.
func restoreTrashed(t *testing.T, ctx context.Context, lib *waxbin.Library) {
	t.Helper()
	entries, err := lib.Trash(ctx, false, 0)
	if err != nil || len(entries) != 1 {
		t.Fatalf("trash = %+v (err %v), want one entry", entries, err)
	}
	if err := lib.RestoreTrash(ctx, entries[0].PID); err != nil {
		t.Fatal(err)
	}
}

// TestASongBackFromTheTrashIsStillItsImports: a download approved wrongly is deleted by mistake, put
// back by a restore or dragged out of the trash folder by hand, and then taken back. It came in with
// its import whatever became of it since, so the song forgets the approval.
func TestASongBackFromTheTrashIsStillItsImports(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, by := range []string{"a restore", "hand"} {
		t.Run(by, func(t *testing.T) {
			t.Parallel()
			lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
			f := importFrom(t, ctx, lib, testaudio.MP3Spec{Title: "Song", Artist: "A", Album: "R", Audio: testaudio.AudioWithSeed(1)}, "https://example.test/a", "")
			commentOn(t, ctx, lib, f.ItemPID, "album", "Wrong Album")
			trashOne(t, ctx, lib, f.ItemPID, model.DeleteTrash)
			if by == "hand" {
				entries, err := lib.Trash(ctx, false, 0)
				if err != nil || len(entries) != 1 {
					t.Fatalf("trash = %+v (err %v), want the song", entries, err)
				}
				writeFile(t, filepath.Join(filepath.Dir(f.Path), ".keep"), nil)
				if err := os.Rename(string(entries[0].TrashPath), f.Path); err != nil {
					t.Fatal(err)
				}
				scanLib(t, ctx, lib)
			} else {
				restoreTrashed(t, ctx, lib)
			}
			f.FilePID = fileAt(t, lib, f.Path)
			if got := takeBackOne(t, ctx, lib, f); got.Code != "" || !got.Archived {
				t.Fatalf("taken back = %+v", got)
			}
			if left := givenTo(t, ctx, lib, f.ItemPID); len(left) != 0 {
				t.Errorf("left on the song: %q, want nothing of the import", left)
			}
			verifyClean(t, ctx, lib)
		})
	}
}

// TestATakeBackForgetsOnlyWhatCameWithTheImport: a song somebody edited years ago loses its file,
// and a download of the same audio takes its place, under a new name or the very one. Approved and
// taken back, it loses what the approval gave it and keeps the old edit.
func TestATakeBackForgetsOnlyWhatCameWithTheImport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, at := range map[string]string{"at a new path": filepath.Join("Old Rips", "song.mp3"), "at the very path": filepath.Join("A", "R", "Song.mp3")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
			// A scan that finds nothing at all under a root marks nothing missing.
			writeFile(t, filepath.Join(root, "B", "other.mp3"), testaudio.BuildMP3WithAudio("Other", "B", "Q", 1, testaudio.AudioWithSeed(2)))
			spec := testaudio.MP3Spec{Title: "Song", Artist: "A", Album: "R", Audio: testaudio.AudioWithSeed(1)}
			writeFile(t, filepath.Join(root, at), testaudio.BuildMP3FromSpec(spec))
			scanLib(t, ctx, lib)
			song := itemPIDByTitle(t, ctx, lib, "Song")
			commentOn(t, ctx, lib, song, "comment", "mine")
			if err := os.Remove(filepath.Join(root, at)); err != nil {
				t.Fatal(err)
			}
			scanLib(t, ctx, lib)
			if s := stateOf(t, ctx, lib, song); s != model.StateMissing {
				t.Fatalf("the song without its file is %s, want it missing", s)
			}
			f := importFrom(t, ctx, lib, spec, "https://example.test/a", "")
			if f.ItemPID != song || f.Path != filepath.Join(root, "A", "R", "Song.mp3") {
				t.Fatalf("imported as %+v, want %s brought back", f, song)
			}
			commentOn(t, ctx, lib, song, "album", "Wrong Album")
			if got := takeBackOne(t, ctx, lib, f); got.Code != "" || !got.Archived {
				t.Fatalf("taken back = %+v", got)
			}
			if left := givenTo(t, ctx, lib, song); !slices.Equal(left, []string{"comment"}) {
				t.Errorf("left on the song: %q, want the old edit alone", left)
			}
			verifyClean(t, ctx, lib)
		})
	}
}

// TestATakeBackLeavesWhatADeletedFileHad: a download is taken back, and the song comes in again as a
// better one that somebody keeps, edits and deletes in the end. That file imported once more and
// taken back leaves the song as the delete did, with its edit and its origin: what the first
// download's import says of time is over with it.
func TestATakeBackLeavesWhatADeletedFileHad(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	id := []testaudio.TXXXFrame{{Desc: "MUSICBRAINZ_TRACKID", Value: "11111111-1111-4111-8111-111111111111"}}
	poor := testaudio.MP3Spec{Title: "Song", Artist: "A", Album: "R", TXXX: id, Audio: testaudio.FramesAt(128, 60, 1)}
	good := testaudio.MP3Spec{Title: "Song", Artist: "A", Album: "R", TXXX: id, Audio: testaudio.FramesAt(320, 60, 2)}
	first := importFrom(t, ctx, lib, poor, "https://example.test/poor", "")
	if got := takeBackOne(t, ctx, lib, first); got.Code != "" {
		t.Fatalf("taken back = %+v", got)
	}
	kept := importFrom(t, ctx, lib, good, "https://example.test/good", "")
	if kept.ItemPID != first.ItemPID {
		t.Fatalf("the better one is item %s, want %s", kept.ItemPID, first.ItemPID)
	}
	commentOn(t, ctx, lib, kept.ItemPID, "comment", "mine")
	trashOne(t, ctx, lib, kept.ItemPID, model.DeletePermanent)
	again := importFrom(t, ctx, lib, good, "https://example.test/again", "")
	commentOn(t, ctx, lib, again.ItemPID, "album", "Wrong Album")
	if got := takeBackOne(t, ctx, lib, again); got.Code != "" || again.ItemPID != first.ItemPID {
		t.Fatalf("taken back = %+v of item %s", got, again.ItemPID)
	}
	if left := givenTo(t, ctx, lib, first.ItemPID); !slices.Equal(left, []string{"comment", "from https://example.test/good"}) {
		t.Errorf("left on the song: %q, want what it had when it was deleted", left)
	}
	verifyClean(t, ctx, lib)
}

// TestADownloadApprovedToTheWrongReleaseIsTakenBack: an approval undone puts the download back in
// the queue as it was, its lyrics with it, and the folder it had to itself is gone from the
// library. The song reads as a deleted one does, and approved again, to another release and
// tagged as another recording, it is the song it was, with its plays, star and playlist place.
func TestADownloadApprovedToTheWrongReleaseIsTakenBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	f := stageSpec(t, "video.mp3", testaudio.MP3Spec{Title: "Video", Artist: "Queen Official", TXXX: []testaudio.TXXXFrame{{Desc: "MUSICBRAINZ_TRACKID", Value: "11111111-1111-4111-8111-111111111111"}}})
	delivered, err := os.ReadFile(f.Path)
	if err != nil {
		t.Fatal(err)
	}
	lyrics := filepath.Join(filepath.Dir(f.Path), "video.lrc")
	writeFile(t, lyrics, []byte("[00:00.00]Is this the real life"))
	f.Place = &waxbin.AcquiredPlace{Artists: []string{"Queen"}, Album: "Live Killers", Title: "Bohemian Rhapsody", TrackNo: 4}
	_, out := importOne(t, ctx, lib, f)
	writeFile(t, filepath.Join(filepath.Dir(out.Path), "cover.jpg"), []byte("jpeg"))
	user, err := lib.DefaultUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.Playback().MarkPlayed(ctx, user.PID, out.ItemPID, true, nil); err != nil {
		t.Fatal(err)
	}
	list, err := lib.Playlists().CreateStatic(ctx, "Mine", "", user.PID, model.VisibilityPrivate)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.Playlists().Add(ctx, list, out.ItemPID); err != nil {
		t.Fatal(err)
	}

	got := takeBackOne(t, ctx, lib, out)
	if got.Code != "" || !got.Archived || got.ItemPID != out.ItemPID || got.Src != out.Path || got.Dst != f.Path || got.Sidecars != 1 {
		t.Fatalf("taken back = %+v, want the file and its lyrics", got)
	}
	if b, err := os.ReadFile(f.Path); err != nil || string(b) != string(delivered) {
		t.Errorf("the file in the queue is not as delivered (err %v)", err)
	}
	if !fileExists(lyrics) || !fileExists(filepath.Join(filepath.Dir(f.Path), "cover.jpg")) {
		t.Error("the lyrics and the cover of the emptied folder did not come along")
	}
	if left, err := os.ReadDir(root); err != nil || len(left) != 0 {
		t.Errorf("left in the library: %v (err %v), want its root alone", left, err)
	}
	if s, r := stateOf(t, ctx, lib, out.ItemPID), reasonOf(t, ctx, lib, out.ItemPID); s != model.StateArchived || r != model.ArchiveTakenBack {
		t.Errorf("item = %s (%s), want it archived as taken back", s, r)
	}
	if n, err := lib.Count(ctx, query.New(query.EntityItems).Where("state", query.OpIs, "present").Build(), ""); err != nil || n != 0 {
		t.Errorf("%d items counted (err %v), want none", n, err)
	}
	if trash, err := lib.Trash(ctx, true, 0); err != nil || len(trash) != 0 {
		t.Errorf("trash = %v (err %v), want none", trash, err)
	}
	if j := latestJob(t, ctx, lib); j.Kind != "take-back" || j.State != model.JobDone || j.TargetType != "item" || j.TargetPID != out.ItemPID || j.Result == "" {
		t.Errorf("job = %+v, want a done take-back of the item with its result", j)
	}
	verifyClean(t, ctx, lib)

	// The host's next approval of the same download, which a tagger has put another recording on.
	writeFile(t, f.Path, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Bohemian Rhapsody", Artist: "Queen",
		TXXX: []testaudio.TXXXFrame{{Desc: "MUSICBRAINZ_TRACKID", Value: "22222222-2222-4222-8222-222222222222"}}}))
	f.Place = &waxbin.AcquiredPlace{Album: "A Night at the Opera"}
	_, again := importOne(t, ctx, lib, f)
	if again.ItemPID != out.ItemPID || again.Verdict != scan.VerdictRevived {
		t.Fatalf("imported again = %+v, want item %s brought back", again, out.ItemPID)
	}
	if states, err := lib.PlayStatesForItems(ctx, []model.PID{out.ItemPID}); err != nil || len(states[out.ItemPID]) != 1 || states[out.ItemPID][0].PlayCount != 1 {
		t.Errorf("plays = %+v (err %v), want the one it had", states, err)
	}
	if entries, err := lib.Playlists().Items(ctx, list, ""); err != nil || len(entries) != 1 || entries[0].PID != out.ItemPID {
		t.Errorf("playlist = %+v (err %v), want the song in its place", entries, err)
	}
	verifyClean(t, ctx, lib)
}

// TestTakeBackLeavesAnItemOnTheFileItHad: a better encoding that joined a song the library held
// goes back alone, and the song plays the file it had, under that file's tags. A copy goes the same way.
func TestTakeBackLeavesAnItemOnTheFileItHad(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	id := []testaudio.TXXXFrame{{Desc: "MUSICBRAINZ_TRACKID", Value: "11111111-1111-4111-8111-111111111111"}}
	_, held := importOne(t, ctx, lib, stageSpec(t, "a.mp3", testaudio.MP3Spec{Title: "Held", Artist: "A", Album: "R", TXXX: id, Audio: testaudio.FramesAt(128, 60, 1)}))
	_, better := importOne(t, ctx, lib, stageSpec(t, "b.mp3", testaudio.MP3Spec{Title: "Better", Artist: "A", Album: "S", TXXX: id, Audio: testaudio.FramesAt(320, 60, 2)}))
	if better.ItemPID != held.ItemPID || titleOf(t, lib, held.ItemPID) != "Better" {
		t.Fatalf("the better encoding made item %s, want it to take %s over", better.ItemPID, held.ItemPID)
	}
	got := takeBackOne(t, ctx, lib, better)
	if got.Code != "" || got.Archived {
		t.Fatalf("taken back = %+v, want the item left standing", got)
	}
	v, err := lib.Get(ctx, held.ItemPID)
	if err != nil || v.State != model.StatePresent || v.Title != "Held" || v.FilePID != held.FilePID {
		t.Errorf("item = %+v (err %v), want it on the file it had, under its tags", v, err)
	}
	verifyClean(t, ctx, lib)
}

// TestTakeBackOfABooksPart: a part goes back and its book keeps the others. Its assignment to the
// book goes too, so the same part imported by its tags alone is filed by those.
func TestTakeBackOfABooksPart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	var files []waxbin.AcquiredFile
	for i := 1; i <= 2; i++ {
		f := stageSpec(t, "part.mp3", testaudio.MP3Spec{Title: "Elsewhere", Artist: "Nobody", Album: "Another Book", Audio: testaudio.AudioWithSeed(byte(60 + i))})
		f.Part = i
		files = append(files, f)
	}
	res, err := lib.ImportAcquiredUnit(ctx, files, model.KindBook, waxbin.AcquiredMeta{Book: &waxbin.AcquiredBook{Title: "Dune", Author: "Frank Herbert", Parts: 2}})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := lib.ApplyImport(ctx, res.Plan)
	if err != nil || rep.Imported != 2 {
		t.Fatalf("import = %+v (err %v)", rep, err)
	}
	last := rep.Files[1]
	if got := takeBackOne(t, ctx, lib, last); got.Code != "" || got.Archived {
		t.Fatalf("taken back = %+v, want the book left on its other part", got)
	}
	if parts, err := lib.ItemFiles(ctx, last.ItemPID); err != nil || len(parts) != 1 || parts[0].Position != 1 {
		t.Errorf("parts = %+v (err %v), want the first alone", parts, err)
	}
	plain, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: last.Src}, model.KindBook, waxbin.AcquiredMeta{})
	if err != nil {
		t.Fatal(err)
	}
	again, err := lib.ApplyImport(ctx, plain.Plan)
	if err != nil || again.Imported != 1 || again.Files[0].ItemPID == last.ItemPID {
		t.Errorf("imported by its tags = %+v (err %v), want a book of its own", again, err)
	}
	verifyClean(t, ctx, lib)
}

// TestWhatIsNotTakenBack: each file that cannot go says why and stays where it is, and does not
// keep another from going.
func TestWhatIsNotTakenBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	managed, locked, inPlace, host := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), Roots: []config.Root{
		{Path: managed, Mode: model.ModeManaged, Profile: "waxbin-native"}, {Path: locked, Mode: model.ModeManaged, Profile: "waxbin-native"},
		{Path: inPlace, Mode: model.ModeInPlace}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	song := func(root, name string, seed byte) string {
		p := filepath.Join(root, name+".mp3")
		writeFile(t, p, testaudio.BuildMP3WithAudio(name, "A", "R", 0, testaudio.AudioWithSeed(seed)))
		return p
	}
	paths := map[string]string{}
	for i, name := range []string{"relative", "inside", "taken", "linked", "touched", "other audio", "gone", "goes"} {
		paths[name] = song(managed, name, byte(10+i))
	}
	paths["read-only"], paths["in place"] = song(locked, "read-only", 30), song(inPlace, "in place", 31)
	rip := filepath.Join(managed, "rip.wav")
	writeFile(t, rip, testaudio.EncodeWAV16(8000, testaudio.RichSignal(8000, 2, []float64{440}, 1)))
	writeFile(t, filepath.Join(managed, "rip.cue"), []byte("PERFORMER \"Rip\"\nTITLE \"Rip\"\nFILE \"rip.wav\" WAVE\n"+
		"  TRACK 01 AUDIO\n    TITLE \"One\"\n    INDEX 01 00:00:00\n  TRACK 02 AUDIO\n    TITLE \"Two\"\n    INDEX 01 00:01:00\n"))
	paths["rip"] = rip
	scanLib(t, ctx, lib)
	setReadOnly(t, ctx, lib, libraryPIDFor(t, ctx, lib, locked), true)
	link := filepath.Join(host, "link")
	if err := os.Symlink(managed, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	writeFile(t, filepath.Join(host, "taken.mp3"), []byte("the host's"))
	want := map[string]inbox.TakeBackCode{"relative": inbox.TakeBackBadDestination, "inside": inbox.TakeBackInLibrary, "taken": inbox.TakeBackExists,
		"linked": inbox.TakeBackInLibrary, "touched": inbox.TakeBackChanged, "other audio": inbox.TakeBackChanged, "gone": inbox.TakeBackGone,
		"read-only": inbox.TakeBackReadOnly, "in place": inbox.TakeBackNotImported, "rip": inbox.TakeBackRip, "goes": ""}
	var ask []inbox.TakeBackFile
	var names []string
	for name, p := range paths {
		f := inbox.TakeBackFile{FilePID: fileAt(t, lib, p), Dst: filepath.Join(host, name+".mp3")}
		switch name {
		case "relative":
			f.Dst = "relative.mp3"
		case "inside":
			f.Dst = filepath.Join(inPlace, "new", "inside.mp3")
		case "linked":
			f.Dst = filepath.Join(link, "new", "linked.mp3")
		case "other audio":
			f.Essence = "sha256/other:00"
		}
		ask, names = append(ask, f), append(names, name)
	}
	ask, names = append(ask, inbox.TakeBackFile{FilePID: "01NOSUCHFILE", Dst: filepath.Join(host, "unknown.mp3")}), append(names, "unknown")
	want["unknown"] = inbox.TakeBackUnknown
	writeFile(t, paths["touched"], testaudio.BuildMP3WithAudio("Touched by a tagger", "A", "R", 0, testaudio.AudioWithSeed(14)))
	if err := os.Remove(paths["gone"]); err != nil {
		t.Fatal(err)
	}
	rep, err := lib.TakeBack(ctx, ask)
	if err != nil || rep.Taken != 1 || rep.Refused != len(ask)-1 {
		t.Fatalf("report = %+v (err %v), want one taken", rep, err)
	}
	for i, got := range rep.Files {
		if got.Code != want[names[i]] || (got.Code == "") != (got.Reason == "") {
			t.Errorf("%s: code = %q (%s), want %q", names[i], got.Code, got.Reason, want[names[i]])
		}
		if p := paths[names[i]]; p != "" && names[i] != "gone" && fileExists(p) == (got.Code == "") {
			t.Errorf("%s: in the library %v, want it to stay only when refused", names[i], fileExists(p))
		}
	}
	if b, _ := os.ReadFile(filepath.Join(host, "taken.mp3")); string(b) != "the host's" {
		t.Errorf("the host's file = %q, want it untouched", b)
	}
	if _, err := lib.TakeBack(ctx, nil); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("nothing asked for: %v, want CodeInvalid", err)
	}
	if _, err := lib.TakeBack(ctx, []inbox.TakeBackFile{ask[0], ask[0]}); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("a file named twice: %v, want CodeInvalid", err)
	}
}

// TestATakeBackKeepsAFolderItsAlbumIsIn: with other songs left in the folder nothing of it goes but
// the one asked for.
func TestATakeBackKeepsAFolderItsAlbumIsIn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root, album := operaLibrary(t, ctx, idTagged)
	cover := filepath.Join(root, "Queen", "A Night at the Opera (1975)", "cover.jpg")
	writeFile(t, cover, []byte("jpeg"))
	f := stageSpec(t, "x.mp3", testaudio.MP3Spec{Title: "'39", Artist: "Queen", Audio: testaudio.AudioWithSeed(140)})
	f.Place = &waxbin.AcquiredPlace{AlbumPID: album, TrackNo: 5}
	_, out := importOne(t, ctx, lib, f)
	if got := takeBackOne(t, ctx, lib, out); got.Code != "" {
		t.Fatalf("taken back = %+v", got)
	}
	if !fileExists(cover) || fileExists(filepath.Join(filepath.Dir(f.Path), "cover.jpg")) {
		t.Error("the album's cover went along with one song of it")
	}
	if n, err := lib.Count(ctx, query.New(query.EntityItems).Where("state", query.OpIs, "present").Build(), ""); err != nil || n != 2 {
		t.Errorf("%d items (err %v), want the album's two", n, err)
	}
}

// TestAFolderImportedInTwoGoesIsEmptied: the first import of part of a folder copies its cover to
// the album, so the import of the rest finds that there and drops its own, and the staging
// folder goes. A cover that is another picture stays with its folder.
func TestAFolderImportedInTwoGoesIsEmptied(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, second := range []string{"jpeg", "another"} {
		root, staging := t.TempDir(), t.TempDir()
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
		folder := filepath.Join(staging, "Upload")
		song := func(n int) {
			writeFile(t, filepath.Join(folder, string(rune('0'+n))+".mp3"), testaudio.BuildMP3WithAudio("Song "+string(rune('0'+n)), "A", "R", n, testaudio.AudioWithSeed(byte(n))))
		}
		song(1)
		// A file no import takes keeps the folder, so the first leaves its cover there too.
		notes := filepath.Join(folder, "notes.doc")
		writeFile(t, notes, []byte("x"))
		writeFile(t, filepath.Join(folder, "cover.jpg"), []byte("jpeg"))
		importAll(t, ctx, lib, staging, 1)
		if !fileExists(filepath.Join(root, "A", "R", "cover.jpg")) || !fileExists(filepath.Join(folder, "cover.jpg")) {
			t.Fatal("the first import has to copy the cover")
		}
		song(2)
		if err := os.Remove(notes); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(folder, "cover.jpg"), []byte(second))
		importAll(t, ctx, lib, staging, 1)
		if kept := fileExists(folder); kept != (second != "jpeg") {
			t.Errorf("cover %q: staging folder kept %v", second, kept)
		}
		if b, _ := os.ReadFile(filepath.Join(root, "A", "R", "cover.jpg")); string(b) != "jpeg" {
			t.Errorf("the album's cover = %q, want the first", b)
		}
	}
}

// TestAPartTakenBackIsNoPartOfItsBook: a recording that names no book, filed by mistake as a part of
// one and taken back, is a book of its own when it is imported by its tags.
func TestAPartTakenBackIsNoPartOfItsBook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	one := stageSpec(t, "Dune.mp3", testaudio.MP3Spec{Title: "Dune", Artist: "Frank Herbert", Audio: testaudio.AudioWithSeed(61)})
	two := stageSpec(t, "Neuromancer.mp3", testaudio.MP3Spec{Title: "Neuromancer", Artist: "William Gibson", Audio: testaudio.AudioWithSeed(62)})
	one.Part, two.Part = 1, 2
	res, err := lib.ImportAcquiredUnit(ctx, []waxbin.AcquiredFile{one, two}, model.KindBook, waxbin.AcquiredMeta{Book: &waxbin.AcquiredBook{Title: "Dune", Author: "Frank Herbert", Parts: 2}})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := lib.ApplyImport(ctx, res.Plan)
	if err != nil || rep.Imported != 2 {
		t.Fatalf("import = %+v (err %v)", rep, err)
	}
	if got := takeBackOne(t, ctx, lib, rep.Files[1]); got.Code != "" {
		t.Fatalf("taken back = %+v", got)
	}
	plain, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: two.Path}, model.KindBook, waxbin.AcquiredMeta{})
	if err != nil {
		t.Fatal(err)
	}
	again, err := lib.ApplyImport(ctx, plain.Plan)
	if err != nil || again.Imported != 1 {
		t.Fatalf("import = %+v (err %v)", again, err)
	}
	if v, err := lib.Get(ctx, again.Files[0].ItemPID); err != nil || v.PID == rep.Files[1].ItemPID || v.Title != "Neuromancer" || v.Artist != "William Gibson" {
		t.Errorf("imported by its tags = %q by %q (err %v), want a book of its own", v.Title, v.Artist, err)
	}
	verifyClean(t, ctx, lib)
}

// TestThePlanNamesTheItemAnImportBringsBack: the preview of a file whose audio the catalog knows from
// one deleted or taken back says which item it is, under other tags too, and one whose tags lead
// to a song the library has says none.
func TestThePlanNamesTheItemAnImportBringsBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	id := func(s string) []testaudio.TXXXFrame {
		return []testaudio.TXXXFrame{{Desc: "MUSICBRAINZ_TRACKID", Value: s + "1111111-1111-4111-8111-111111111111"}}
	}
	_, out := importOne(t, ctx, lib, stageSpec(t, "a.mp3", testaudio.MP3Spec{Title: "A", Artist: "X", TXXX: id("1"), Audio: testaudio.AudioWithSeed(1)}))
	importOne(t, ctx, lib, stageSpec(t, "b.mp3", testaudio.MP3Spec{Title: "B", Artist: "X", TXXX: id("2"), Audio: testaudio.AudioWithSeed(2)}))
	if got := takeBackOne(t, ctx, lib, out); got.Code != "" {
		t.Fatalf("taken back = %+v", got)
	}
	for tag, want := range map[string]model.PID{"1": out.ItemPID, "3": out.ItemPID, "2": ""} {
		res, err := lib.ImportAcquired(ctx, stageSpec(t, "c.mp3", testaudio.MP3Spec{Title: "C", Artist: "X", TXXX: id(tag), Audio: testaudio.AudioWithSeed(1)}), model.KindTrack, waxbin.AcquiredMeta{})
		if err != nil || res.Restores != want {
			t.Errorf("recording %s: restores %q (err %v), want %q", tag, res.Restores, err, want)
		}
	}
	res, err := lib.ImportAcquired(ctx, stageSpec(t, "d.mp3", testaudio.MP3Spec{Title: "C", Artist: "X", TXXX: id("3"), Audio: testaudio.AudioWithSeed(1)}), model.KindTrack, waxbin.AcquiredMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Files[0].Restores != out.ItemPID || rep.Files[0].Verdict != scan.VerdictRevived {
		t.Errorf("import = %+v (err %v), want it to restore %s", rep.Files, err, out.ItemPID)
	}
}

// TestBothEncodingsTakenBackShareTheirLyrics: two encodings of a song keep one lyrics file. Imported,
// and taken back, together, the first leaves it a copy and the last takes it, so the folder
// they leave is empty and goes.
func TestBothEncodingsTakenBackShareTheirLyrics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, staging, host := t.TempDir(), t.TempDir(), t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	folder := filepath.Join(staging, "Upload")
	writeFile(t, filepath.Join(folder, "song.mp3"), testaudio.BuildMP3WithAudio("Song", "A", "R", 1, testaudio.AudioWithSeed(1)))
	writeFile(t, filepath.Join(folder, "song.m4a"), testaudio.Fixture(t, "sample.m4a"))
	tagFile(t, ctx, filepath.Join(folder, "song.m4a"), [][]string{{"TITLE", "Song"}, {"ARTIST", "A"}, {"ALBUM", "R"}, {"TRACKNUMBER", "1"}})
	writeFile(t, filepath.Join(folder, "song.lrc"), []byte("[00:00.00]la"))
	plan, err := lib.PlanImport(ctx, waxbin.ImportRequest{Source: staging})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := lib.ApplyImport(ctx, plan)
	if err != nil || rep.Imported != 2 {
		t.Fatalf("import = %+v (err %v), want both", rep, err)
	}
	if fileExists(folder) {
		left, _ := os.ReadDir(folder)
		t.Errorf("the staging folder is left with %v", left)
	}
	var ask []inbox.TakeBackFile
	for _, f := range rep.Files {
		ask = append(ask, inbox.TakeBackFile{FilePID: f.FilePID, Dst: filepath.Join(host, "song"+filepath.Ext(f.Path))})
	}
	back, err := lib.TakeBack(ctx, ask)
	if err != nil || back.Taken != 2 {
		t.Fatalf("taken back = %+v (err %v)", back, err)
	}
	if b, err := os.ReadFile(filepath.Join(host, "song.lrc")); err != nil || string(b) != "[00:00.00]la" {
		t.Errorf("lyrics = %q (err %v), want them back", b, err)
	}
	if left, err := os.ReadDir(root); err != nil || len(left) != 0 {
		t.Errorf("left in the library: %v (err %v)", left, err)
	}
}

// TestATakenBackSongForgetsItsApproval: what an approval gave a song goes when that is taken back, its
// locked names, looked-up lyrics and origin alike, so the next import reads as delivered. What
// somebody had given the song before that import stays, as do its plays.
func TestATakenBackSongForgetsItsApproval(t *testing.T) {
	t.Parallel()
	for _, before := range []bool{true, false} {
		t.Run(map[bool]string{true: "deleted once", false: "new"}[before], func(t *testing.T) {
			t.Parallel()
			takenBackSong(t, before)
		})
	}
}

// takenBackSong imports a song, approves it wrongly, takes it back and imports it again, with
// before as one the library had and deleted ahead of all that.
func takenBackSong(t *testing.T, before bool) {
	t.Helper()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	spec := testaudio.MP3Spec{Title: "Delivered", Artist: "Channel", Genre: "Rock", Audio: testaudio.AudioWithSeed(1)}
	importFrom := func(url string) inbox.FileOutcome {
		t.Helper()
		res, err := lib.ImportAcquired(ctx, stageSpec(t, "v.mp3", spec), model.KindTrack, waxbin.AcquiredMeta{SourceType: model.SourceYouTube, SourceURL: url})
		if err != nil {
			t.Fatal(err)
		}
		rep, err := lib.ApplyImport(ctx, res.Plan)
		if err != nil || rep.Imported != 1 {
			t.Fatalf("import = %+v (err %v)", rep, err)
		}
		return rep.Files[0]
	}
	locked := waxbin.EditOptions{Lock: model.LockOn}
	origin, kept := "https://example.test/right", 0
	if before {
		first := importFrom("https://example.test/first")
		if err := lib.EditField(ctx, first.ItemPID, "comment", "mine", locked); err != nil {
			t.Fatal(err)
		}
		if _, _, err := lib.SetCredits(ctx, first.ItemPID, model.RoleProducer, []string{"My Producer"}, waxbin.CreditEditOptions{Lock: model.LockOn}); err != nil {
			t.Fatal(err)
		}
		trashOne(t, ctx, lib, first.ItemPID, model.DeletePermanent)
		origin, kept = "https://example.test/first", 2
	}
	wrong := importFrom("https://example.test/wrong")
	if err := lib.EditFields(ctx, wrong.ItemPID, map[string]string{"title": "Wrong", "album": "Wrong Album", "track_no": "4"}, locked); err != nil {
		t.Fatal(err)
	}
	for _, role := range []model.ContributorRole{model.RoleArtist, model.RoleLyricist} {
		if _, _, err := lib.SetCredits(ctx, wrong.ItemPID, role, []string{"Somebody Else"}, waxbin.CreditEditOptions{Lock: model.LockOn}); err != nil {
			t.Fatal(err)
		}
	}
	if err := lib.SetLyrics(ctx, wrong.ItemPID, &model.Lyrics{Source: model.SourceEnrichment, Provider: "lrclib", Unsynced: "another song"}, model.LockWrite{Change: model.LockOn}, model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if got := takeBackOne(t, ctx, lib, wrong); got.Code != "" {
		t.Fatalf("taken back = %+v", got)
	}
	again := importFrom("https://example.test/right")
	v, err := lib.Get(ctx, again.ItemPID)
	if err != nil || again.ItemPID != wrong.ItemPID || v.Title != "Delivered" || v.Artist != "Channel" || v.Album != "" || v.TrackNo != 0 {
		t.Errorf("item = %q by %q on %q, track %d (err %v), want it as delivered", v.Title, v.Artist, v.Album, v.TrackNo, err)
	}
	if a, err := lib.Acquisition(ctx, again.ItemPID); err != nil || a.SourceURL != origin {
		t.Errorf("origin = %+v (err %v), want %s", a, err, origin)
	}
	if ly, err := lib.Lyrics(ctx, again.ItemPID); err == nil && ly.HasContent() {
		t.Errorf("lyrics = %+v, want those of the wrong song gone", ly)
	}
	credits := []string{"artist: Channel"}
	if before {
		credits = append(credits, "producer: My Producer")
	}
	if got := creditedAs(t, ctx, lib, again.ItemPID); !slices.Equal(got, credits) {
		t.Errorf("credits = %q, want %q", got, credits)
	}
	prov, err := lib.Provenance(ctx, again.ItemPID)
	if err != nil || len(prov) != kept || kept > 0 && (prov[0].Field != "comment" || !prov[0].Locked) {
		t.Errorf("provenance = %+v (err %v), want what was there before alone", prov, err)
	}
	verifyClean(t, ctx, lib)
}

// TestTrashedBooksComeBackByTheirTags: two recordings that shared an ALBUM by mistake were one book.
// Trashed, retagged and imported again they are two, and go on following their tags.
func TestTrashedBooksComeBackByTheirTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	spec := func(album string, n int) testaudio.MP3Spec {
		return testaudio.MP3Spec{Title: "Part " + string(rune('0'+n)), Artist: "Author", Album: album, Track: n, TXXX: []testaudio.TXXXFrame{{Desc: "NARRATOR", Value: "Reader"}}, Audio: testaudio.AudioWithSeed(byte(n))}
	}
	for n := 1; n <= 2; n++ {
		writeFile(t, filepath.Join(root, "Shared", string(rune('0'+n))+".mp3"), testaudio.BuildMP3FromSpec(spec("Shared", n)))
	}
	scanLib(t, ctx, lib)
	trashOne(t, ctx, lib, acquiredBook(t, ctx, lib, 2).PID, model.DeleteTrash)
	var items []model.PID
	var paths []string
	for n, album := range []string{"Book One", "Book Two"} {
		res, err := lib.ImportAcquired(ctx, stageSpec(t, "part.mp3", spec(album, n+1)), model.KindBook, waxbin.AcquiredMeta{})
		if err != nil {
			t.Fatal(err)
		}
		rep, err := lib.ApplyImport(ctx, res.Plan)
		if err != nil || rep.Imported != 1 {
			t.Fatalf("import = %+v (err %v)", rep, err)
		}
		items, paths = append(items, rep.Files[0].ItemPID), append(paths, rep.Files[0].Path)
	}
	check := func(when string, titles ...string) {
		t.Helper()
		for i, want := range titles {
			v, err := lib.Get(ctx, items[i])
			if err != nil || v.Title != want {
				t.Errorf("%s: book %d is %q (err %v), want %q", when, i+1, v.Title, err, want)
			}
		}
	}
	if items[0] == items[1] {
		t.Fatalf("both came back as %s, want two books", items[0])
	}
	check("imported", "Book One", "Book Two")
	writeFile(t, paths[0], testaudio.BuildMP3FromSpec(spec("Book One, Revised", 1)))
	rescanAll(t, ctx, lib)
	check("retagged", "Book One, Revised", "Book Two")
	verifyClean(t, ctx, lib)
}
