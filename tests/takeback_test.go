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
