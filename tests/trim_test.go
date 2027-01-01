package tests

import (
	"bytes"
	"context"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/pidpath"
	"github.com/colespringer/waxbin/podcast"
	"github.com/colespringer/waxbin/port"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
	"github.com/colespringer/waxbin/waxerr"
)

// songSpec is a song of 1,000 frames, 26,122 ms, long enough to cut both ends off.
func songSpec() testaudio.MP3Spec {
	return testaudio.MP3Spec{Title: "Song", Artist: "Band", AlbumArtist: "Band", Album: "Record", Genre: "Rock", Track: 1,
		Audio: testaudio.FramesAt(128, 1000, 1)}
}

const songMS = 26122

type trimmedSong struct {
	lib            *waxbin.Library
	db, root, path string
	pid            model.PID
}

func newSong(t *testing.T, ctx context.Context) trimmedSong {
	t.Helper()
	s := trimmedSong{db: filepath.Join(t.TempDir(), "catalog.db"), root: t.TempDir()}
	s.path = filepath.Join(s.root, "song.mp3")
	writeFile(t, s.path, testaudio.BuildMP3FromSpec(songSpec()))
	s.lib = openManaged(t, ctx, s.db, s.root)
	scanLib(t, ctx, s.lib)
	s.pid = itemPIDByTitle(t, ctx, s.lib, "Song")
	return s
}

// changesSince counts the changes logged past seq, those of jobs aside, by kind and pid.
func changesSince(t *testing.T, ctx context.Context, lib *waxbin.Library, seq int64) map[string]int {
	t.Helper()
	rows, err := lib.Changes(ctx, seq)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, c := range rows {
		if c.EntityType != "job" {
			got[c.EntityType+" "+string(c.EntityPID)]++
		}
	}
	return got
}

func trim(t *testing.T, ctx context.Context, lib *waxbin.Library, pid model.PID, start, end int64) {
	t.Helper()
	if err := lib.SetTrim(ctx, pid, start, end); err != nil {
		t.Fatalf("SetTrim(%d, %d): %v", start, end, err)
	}
}

// plays checks how long the item plays, and which stretch of its file.
func plays(t *testing.T, ctx context.Context, lib *waxbin.Library, pid model.PID, when string, trimmed bool, start, end, duration int64) {
	t.Helper()
	v, err := lib.Get(ctx, pid)
	if err != nil {
		t.Fatalf("%s: %v", when, err)
	}
	if v.Trimmed != trimmed || v.StartMS != start || v.EndMS != end || v.DurationMS != duration || v.Virtual {
		t.Errorf("%s: trimmed %v, %d to %d, %d ms (virtual %v), want %v, %d to %d, %d ms", when, v.Trimmed, v.StartMS, v.EndMS,
			v.DurationMS, v.Virtual, trimmed, start, end, duration)
	}
}

// TestSetTrimRefusals: each thing that cannot be trimmed is refused with a reason of its own, and
// nothing is written.
func TestSetTrimRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	writeFile(t, filepath.Join(root, "song", "song.mp3"), testaudio.BuildMP3FromSpec(songSpec()))
	gone := songSpec()
	gone.Title, gone.Audio = "Gone", testaudio.FramesAt(128, 1000, 40)
	writeFile(t, filepath.Join(root, "gone", "gone.mp3"), testaudio.BuildMP3FromSpec(gone))
	for i, title := range []string{"No Length", "No Rate"} {
		s := songSpec()
		s.Title, s.Audio = title, testaudio.FramesAt(128, 1000, byte(60+i*20))
		writeFile(t, filepath.Join(root, title, "x.mp3"), testaudio.BuildMP3FromSpec(s))
	}
	writeFile(t, filepath.Join(root, "book", "book.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Persuasion", Artist: "Jane Austen",
		Album: "Persuasion", TXXX: []testaudio.TXXXFrame{{Desc: "MEDIATYPE", Value: "2"}}, Audio: testaudio.FramesAt(128, 1000, 90)}))
	writeCueRip(t, filepath.Join(root, "rip"), 9, "One", "Two")
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	show, err := lib.Podcasts().AddManual(ctx, "Show", podcast.ManualOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ep, err := lib.Podcasts().AddEpisode(ctx, show.PID, model.FeedEpisode{Title: "Ep", GUID: "g"}, true)
	if err != nil {
		t.Fatal(err)
	}
	rawExec(t, db, "UPDATE file SET duration_ms = NULL WHERE display_path LIKE '%No Length%'")
	rawExec(t, db, "UPDATE file SET sample_rate = NULL WHERE display_path LIKE '%No Rate%'")
	v, err := lib.Get(ctx, itemPIDByTitle(t, ctx, lib, "Gone"))
	if err != nil {
		t.Fatal(err)
	}
	deleteFiles(t, lib, v.FilePID)
	song := itemPIDByTitle(t, ctx, lib, "Song")
	seq, err := lib.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name       string
		pid        model.PID
		start, end int64
		want       waxerr.Reason
	}{
		{"a book", itemPIDByTitle(t, ctx, lib, "Persuasion"), 1000, 0, model.ReasonTrimBook},
		{"an episode", ep.EpisodePID, 1000, 0, model.ReasonTrimEpisode},
		{"a cue track", itemPIDByTitle(t, ctx, lib, "Two"), 1000, 0, model.ReasonTrimCueTrack},
		{"a trashed song", v.PID, 1000, 0, model.ReasonTrimNoFile},
		{"an unknown length", itemPIDByTitle(t, ctx, lib, "No Length"), 1000, 0, model.ReasonTrimUnmeasured},
		{"an unknown rate", itemPIDByTitle(t, ctx, lib, "No Rate"), 1000, 0, model.ReasonTrimUnmeasured},
		{"an end before the start", song, 5000, 4000, model.ReasonTrimEmpty},
		{"an end at the start", song, 5000, 5000, model.ReasonTrimEmpty},
		{"a start at the file's end", song, songMS, 0, model.ReasonTrimEmpty},
		{"a start past the file", song, songMS + 1, 0, model.ReasonTrimOutside},
		{"an end past the file", song, 1000, songMS + 1, model.ReasonTrimOutside},
		{"a negative start", song, -1, 5000, model.ReasonTrimOutside},
	} {
		if err := lib.SetTrim(ctx, c.pid, c.start, c.end); !waxerr.Is(err, waxerr.CodeInvalid) || waxerr.ReasonOf(err) != c.want {
			t.Errorf("%s: %v (reason %q), want CodeInvalid for %q", c.name, err, waxerr.ReasonOf(err), c.want)
		}
	}
	if err := lib.SetTrim(ctx, "01J0NONEXISTENT0000000000", 1, 2); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("an unknown item: %v, want CodeNotFound", err)
	}
	if now, err := lib.LatestChangeSeq(ctx); err != nil || now != seq {
		t.Errorf("the refusals moved the change log from %d to %d (err %v)", seq, now, err)
	}
}

// TestATrimmedSongPlaysItsTrim: a song with talking before it and credits after plays from its
// start to its end everywhere its length is read, its file is not touched, and taking the trim
// off puts all of it back.
func TestATrimmedSongPlaysItsTrim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSong(t, ctx)
	before, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.lib.Get(ctx, s.pid)
	if err != nil || v.DurationMS != songMS || v.FileDurationMS != songMS {
		t.Fatalf("song = %+v (err %v), want %d ms", v, err, songMS)
	}
	lengths := func(when string, want int64) {
		t.Helper()
		for op, n := range map[query.Op]int{query.OpIs: 1, query.OpIsNot: 0} {
			if got, err := s.lib.Count(ctx, query.New(query.EntityItems).Where("duration_ms", op, want).Build(), ""); err != nil || got != n {
				t.Errorf("%s: %d items with duration_ms %s %d (err %v), want %d", when, got, op, want, err, n)
			}
		}
		if st, err := s.lib.Stats(ctx, "", 5); err != nil || st.TotalDuration != want {
			t.Errorf("%s: stats total = %+v (err %v), want %d", when, st, err, want)
		}
		v, err := s.lib.Get(ctx, s.pid)
		if err != nil {
			t.Fatal(err)
		}
		for kind, pid := range map[read.EntityKind]model.PID{read.EntityAlbum: v.AlbumPID, read.EntityArtist: v.ArtistPID, read.EntityReleaseGroup: v.ReleaseGroupPID} {
			if info, err := s.lib.EntityByPID(ctx, kind, pid); err != nil || info.TotalDurationMS != want {
				t.Errorf("%s: %s = %+v (err %v), want %d ms", when, kind, info, err, want)
			}
		}
		verifyClean(t, ctx, s.lib)
	}

	trim(t, ctx, s.lib, s.pid, 2000, 20000)
	plays(t, ctx, s.lib, s.pid, "both ends", true, 2000, 20000, 18000)
	if v, _ := s.lib.Get(ctx, s.pid); v.FileDurationMS != songMS {
		t.Errorf("file length = %d, want the whole file's %d", v.FileDurationMS, songMS)
	}
	lengths("both ends", 18000)
	trim(t, ctx, s.lib, s.pid, 2000, 0)
	plays(t, ctx, s.lib, s.pid, "to the file's end", true, 2000, 0, songMS-2000)
	lengths("to the file's end", songMS-2000)
	trim(t, ctx, s.lib, s.pid, 2000, songMS)
	plays(t, ctx, s.lib, s.pid, "an end that is the file's", true, 2000, 0, songMS-2000)
	trim(t, ctx, s.lib, s.pid, 0, 20000)
	plays(t, ctx, s.lib, s.pid, "from the file's start", true, 0, 20000, 20000)

	seq, _ := s.lib.LatestChangeSeq(ctx)
	trim(t, ctx, s.lib, s.pid, 0, 20000)
	if now, err := s.lib.LatestChangeSeq(ctx); err != nil || now != seq {
		t.Errorf("the same trim again moved the change log from %d to %d (err %v)", seq, now, err)
	}
	trim(t, ctx, s.lib, s.pid, 0, songMS)
	plays(t, ctx, s.lib, s.pid, "the whole file", false, 0, 0, songMS)
	trim(t, ctx, s.lib, s.pid, 2000, 20000)
	trim(t, ctx, s.lib, s.pid, 0, 0)
	plays(t, ctx, s.lib, s.pid, "taken off", false, 0, 0, songMS)
	lengths("taken off", songMS)
	if after, err := os.ReadFile(s.path); err != nil || !bytes.Equal(before, after) {
		t.Errorf("the file was written to (err %v)", err)
	}
}

// TestATrimmedSongIsMatchedByItsFile: a playlist shared or saved as M3U names a trimmed song by its
// file's length, which is what the song is found by again here and in a catalog that never cut it.
func TestATrimmedSongIsMatchedByItsFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSong(t, ctx)
	other := newSong(t, ctx)
	whole := exportRefs(t, ctx, s.lib, s.pid)[0]
	trim(t, ctx, s.lib, s.pid, 9000, 14000)
	ref := exportRefs(t, ctx, s.lib, s.pid)[0]
	if ref.DurationMS != songMS || !reflect.DeepEqual(ref, whole) {
		t.Errorf("ref = %+v, want it as before the trim, %+v", ref, whole)
	}
	described := model.PortableRef{Kind: model.KindTrack, Artist: "Band", Title: "Song", Album: "Record", DurationMS: songMS}
	for _, c := range []struct {
		name string
		lib  *waxbin.Library
		pid  model.PID
	}{{"the catalog it is trimmed in", s.lib, s.pid}, {"another", other.lib, other.pid}} {
		if v, rung, err := c.lib.ResolveRef(ctx, described); err != nil || v.PID != c.pid {
			t.Errorf("%s: by its description = %+v by %s (err %v), want %s", c.name, v, rung, err, c.pid)
		}
	}

	// A second song of the name on another record, as long as the trim, so the line's length decides.
	short := songSpec()
	short.Album, short.Audio = "Single", testaudio.FramesAt(128, 191, 70)
	writeFile(t, filepath.Join(s.root, "single", "song.mp3"), testaudio.BuildMP3FromSpec(short))
	scanLib(t, ctx, s.lib)
	var m3u bytes.Buffer
	if _, err := s.lib.Playlists().ExportM3U8For(ctx, []model.PID{s.pid}, &m3u); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m3u.String(), "#EXTINF:26,Band - Song") {
		t.Errorf("m3u = %q, want the file's 26 seconds", m3u.String())
	}
	moved := strings.ReplaceAll(m3u.String(), s.path, "song.mp3")
	matches, err := s.lib.Playlists().ResolveM3U8(ctx, strings.NewReader(moved))
	if err != nil || len(matches) != 1 || matches[0].Item == nil || matches[0].Item.PID != s.pid {
		t.Errorf("read back = %+v (err %v), want %s", matches, err, s.pid)
	}
}

// TestATrimStaysWithItsAudio: what happens to the file of a trimmed song, one after another.
func TestATrimStaysWithItsAudio(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSong(t, ctx)
	trim(t, ctx, s.lib, s.pid, 2000, 20000)
	kept := func(when string) {
		t.Helper()
		plays(t, ctx, s.lib, s.pid, when, true, 2000, 20000, 18000)
		verifyClean(t, ctx, s.lib)
	}
	rescanAll(t, ctx, s.lib)
	kept("a forced scan")

	tagFile(t, ctx, s.path, [][]string{{"TITLE", "Song (Live)"}, {"ALBUM", "Live"}})
	scanLib(t, ctx, s.lib)
	if got := titleOf(t, s.lib, s.pid); got != "Song (Live)" {
		t.Fatalf("title = %q, want the retag read", got)
	}
	kept("a retag from outside")

	moved := filepath.Join(s.root, "elsewhere", "renamed.mp3")
	if err := os.MkdirAll(filepath.Dir(moved), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(s.path, moved); err != nil {
		t.Fatal(err)
	}
	scanLib(t, ctx, s.lib)
	kept("a move from outside")

	plan, err := s.lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{ProfileName: "waxbin-native"})
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := s.lib.ApplyOrganize(ctx, plan); err != nil || rep.Moved != 1 {
		t.Fatalf("organize = %+v (err %v), want one move", rep, err)
	}
	kept("an organize")

	v, err := s.lib.Get(ctx, s.pid)
	if err != nil {
		t.Fatal(err)
	}
	deleteFiles(t, s.lib, v.FilePID)
	entries, err := s.lib.Trash(ctx, false, 0)
	if err != nil || len(entries) != 1 {
		t.Fatalf("trash = %+v (err %v)", entries, err)
	}
	if err := s.lib.RestoreTrash(ctx, entries[0].PID); err != nil {
		t.Fatal(err)
	}
	kept("the trash and back")

	// The same path with other audio in it is another recording, whoever its tags say it is.
	if v, err = s.lib.Get(ctx, s.pid); err != nil {
		t.Fatal(err)
	}
	other := songSpec()
	other.Audio = testaudio.FramesAt(128, 1000, 120)
	writeFile(t, string(v.Path), testaudio.BuildMP3FromSpec(other))
	scanLib(t, ctx, s.lib)
	items, err := s.lib.Query(ctx, query.New(query.EntityItems).Where("state", query.OpIs, "present").Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %+v (err %v), want one", items, err)
	}
	plays(t, ctx, s.lib, items[0].PID, "other audio in the file", false, 0, 0, songMS)
	verifyClean(t, ctx, s.lib)
}

// TestATrimGoesWithTheAudioItWasSetOn: a song known by its recording id keeps its item while its
// files change under it. The trim follows an identical copy, sits out another encoding and is
// back with the first, and goes for good when the file it was set on is replaced.
func TestATrimGoesWithTheAudioItWasSetOn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	put := func(name string, kbps int, seed byte) string {
		t.Helper()
		sp := songSpec()
		sp.Audio, sp.TXXX = testaudio.FramesAt(kbps, 1000, seed), []testaudio.TXXXFrame{{Desc: "MusicBrainz Track Id", Value: uploadRecording}}
		path := filepath.Join(root, name, "song.mp3")
		writeFile(t, path, testaudio.BuildMP3FromSpec(sp))
		tagFile(t, ctx, path, [][]string{{"MUSICBRAINZ_TRACKID", uploadRecording}})
		scanLib(t, ctx, lib)
		return path
	}
	drop := func(path string) {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		scanLib(t, ctx, lib)
	}
	first := put("a", 192, 1)
	pid := itemPIDByTitle(t, ctx, lib, "Song")
	trim(t, ctx, lib, pid, 2000, 20000)
	copied := put("b", 192, 1)
	drop(first)
	plays(t, ctx, lib, pid, "an identical copy in its place", true, 2000, 20000, 18000)

	better := put("c", 320, 1)
	plays(t, ctx, lib, pid, "a better encoding", false, 0, 0, songMS)
	verifyClean(t, ctx, lib)
	drop(better)
	plays(t, ctx, lib, pid, "the first encoding again", true, 2000, 20000, 18000)
	verifyClean(t, ctx, lib)

	// Replaced in place while the item stands: the trim is not there for the old audio to find.
	put("b", 192, 77)
	plays(t, ctx, lib, pid, "other audio under its recording id", false, 0, 0, songMS)
	drop(copied)
	put("b", 192, 1)
	plays(t, ctx, lib, pid, "the old audio brought back", false, 0, 0, songMS)
	verifyClean(t, ctx, lib)
}

// TestATrimOutlivesAFold: a tagger gives two songs of the library one recording id, and the item of
// the one that plays keeps the trim set on it, though the other's item stands.
func TestATrimOutlivesAFold(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	low, high := songSpec(), songSpec()
	low.Title, low.Audio = "Known", testaudio.FramesAt(128, 1000, 5)
	high.Title, high.Audio = "Video", testaudio.FramesAt(320, 1000, 5)
	known, video := filepath.Join(root, "known", "a.mp3"), filepath.Join(root, "video", "a.mp3")
	writeFile(t, known, testaudio.BuildMP3FromSpec(low))
	writeFile(t, video, testaudio.BuildMP3FromSpec(high))
	tagFile(t, ctx, known, [][]string{{"MUSICBRAINZ_TRACKID", uploadRecording}})
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "Known")
	trim(t, ctx, lib, itemPIDByTitle(t, ctx, lib, "Video"), 2000, 20000)
	tagFile(t, ctx, video, [][]string{{"MUSICBRAINZ_TRACKID", uploadRecording}})
	scanLib(t, ctx, lib)
	if refs := copyRoles(t, lib, pid); len(refs) != 2 || string(refs[0].Path) != video || refs[0].Role != "primary" {
		t.Fatalf("files = %+v, want the video's the primary of %s", refs, pid)
	}
	plays(t, ctx, lib, pid, "folded", true, 2000, 20000, 18000)
	verifyClean(t, ctx, lib)
}

// TestATrackMadeABookLosesItsTrim: and has none when it is made a track again.
func TestATrackMadeABookLosesItsTrim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSong(t, ctx)
	trim(t, ctx, s.lib, s.pid, 2000, 20000)
	for _, kind := range []model.Kind{model.KindBook, model.KindTrack} {
		if _, err := s.lib.SetItemKind(ctx, []model.PID{s.pid}, kind, waxbin.KindOptions{Force: model.ForceAll}); err != nil {
			t.Fatal(err)
		}
		plays(t, ctx, s.lib, s.pid, "made a "+string(kind), false, 0, 0, songMS)
		verifyClean(t, ctx, s.lib)
	}
}

// TestATakenBackSongForgetsItsTrim: approved again, it plays whole, as the import that put it in
// the library left it.
func TestATakenBackSongForgetsItsTrim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	f := stageSpec(t, "video.mp3", songSpec())
	_, out := importOne(t, ctx, lib, f)
	trim(t, ctx, lib, out.ItemPID, 2000, 20000)
	takeBackOne(t, ctx, lib, out)
	_, again := importOne(t, ctx, lib, f)
	if again.ItemPID != out.ItemPID {
		t.Fatalf("imported again as %s, want %s", again.ItemPID, out.ItemPID)
	}
	plays(t, ctx, lib, out.ItemPID, "approved again", false, 0, 0, songMS)
}

// TestAnUpgradeTakenBackLeavesTheSongItsTrim: and the album somebody had put it on. A better encoding
// was approved by mistake and the file it replaced deleted: with the one taken back and the other
// out of the trash, the song is what it was before.
func TestAnUpgradeTakenBackLeavesTheSongItsTrim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	recording := func(kbps int, album string) testaudio.MP3Spec {
		sp := songSpec()
		sp.Album, sp.Audio = album, testaudio.FramesAt(kbps, 1000, 1)
		sp.TXXX = []testaudio.TXXXFrame{{Desc: "MUSICBRAINZ_TRACKID", Value: uploadRecording}}
		return sp
	}
	other := songSpec()
	other.Title, other.Album, other.Track, other.Audio = "Another", "Best Of", 2, testaudio.FramesAt(128, 1000, 90)
	_, best := importOne(t, ctx, lib, stageSpec(t, "best.mp3", other))
	_, held := importOne(t, ctx, lib, stageSpec(t, "a.mp3", recording(128, "Record")))
	album, err := lib.Get(ctx, best.ItemPID)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.EditFields(ctx, held.ItemPID, nil, waxbin.EditOptions{Album: model.AlbumTarget{On: album.AlbumPID}}); err != nil {
		t.Fatal(err)
	}
	trim(t, ctx, lib, held.ItemPID, 2000, 20000)
	_, better := importOne(t, ctx, lib, stageSpec(t, "b.mp3", recording(320, "Record (Deluxe)")))
	if better.ItemPID != held.ItemPID {
		t.Fatalf("the better encoding is %s, want it on %s", better.ItemPID, held.ItemPID)
	}
	// Its approval names the album too, which the song is on.
	if err := lib.EditFields(ctx, better.ItemPID, nil, waxbin.EditOptions{Album: model.AlbumTarget{On: album.AlbumPID}}); err != nil {
		t.Fatal(err)
	}
	deleteFiles(t, lib, held.FilePID)
	takeBackOne(t, ctx, lib, better)
	entries, err := lib.Trash(ctx, false, 0)
	if err != nil || len(entries) != 1 {
		t.Fatalf("trash = %+v (err %v), want the first file", entries, err)
	}
	if err := lib.RestoreTrash(ctx, entries[0].PID); err != nil {
		t.Fatal(err)
	}
	plays(t, ctx, lib, held.ItemPID, "the upgrade undone", true, 2000, 20000, 18000)
	if v, err := lib.Get(ctx, held.ItemPID); err != nil || v.AlbumPID != album.AlbumPID {
		t.Errorf("album = %+v (err %v), want %s, which somebody put it on", v, err, album.AlbumPID)
	}
	verifyClean(t, ctx, lib)
}

// TestPlacesFollowTheTrimsClock: resume positions and bookmarks are read and set on the clock the
// song plays by, are announced when that clock moves them, and are all back where they were
// once the trim is off.
func TestPlacesFollowTheTrimsClock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSong(t, ctx)
	play := s.lib.Playback()
	users := map[string]int64{"before the start": 1500, "inside": 9000, "past the end": 24000, "never started": 0}
	pids, marks := map[string]model.PID{}, map[string]model.PID{}
	for name, pos := range users {
		u, err := s.lib.CreateUser(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		pids[name] = u.PID
		if pos == 0 {
			err = play.MarkPlayed(ctx, u.PID, s.pid, false, nil)
		} else if err = play.Checkpoint(ctx, u.PID, s.pid, pos, nil); err == nil {
			marks[name], err = play.AddBookmark(ctx, u.PID, s.pid, pos, name)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	reads := func(when string, want map[string]int64) {
		t.Helper()
		states, err := s.lib.PlayStatesForItems(ctx, []model.PID{s.pid})
		if err != nil {
			t.Fatal(err)
		}
		bulk := map[model.PID]int64{}
		for _, st := range states[s.pid] {
			bulk[st.UserPID] = st.PositionMS
		}
		for name, pos := range want {
			u := pids[name]
			st, err := play.State(ctx, u, s.pid)
			if err != nil || st.PositionMS != pos || bulk[u] != pos {
				t.Errorf("%s: %s = %+v, in bulk %d (err %v), want %d", when, name, st, bulk[u], err, pos)
			}
			started := 0
			if pos > 0 {
				started = 1
			}
			if n, err := s.lib.Count(ctx, query.New(query.EntityItems).Where("position_ms", query.OpGt, 0).Build(), u); err != nil || n != started {
				t.Errorf("%s: %s has %d items with position_ms over 0 (err %v), want %d", when, name, n, err, started)
			}
			if page, err := s.lib.Browse(ctx, read.ListInProgress, read.BrowseOptions{UserPID: u}); err != nil || len(page.Items) != started {
				t.Errorf("%s: %s has %+v in progress (err %v), want %d", when, name, page, err, started)
			}
			if name == "never started" {
				continue
			}
			if b, err := play.Bookmarks(ctx, u, s.pid); err != nil || len(b) != 1 || b[0].PositionMS != pos {
				t.Errorf("%s: %s bookmarks = %+v (err %v), want one at %d", when, name, b, err, pos)
			}
		}
	}
	changed := func(when string, do func(), want ...model.PID) {
		t.Helper()
		seq, err := s.lib.LatestChangeSeq(ctx)
		if err != nil {
			t.Fatal(err)
		}
		do()
		got := changesSince(t, ctx, s.lib, seq)
		maps.DeleteFunc(got, func(k string, _ int) bool {
			return !strings.HasPrefix(k, "item ") && !strings.HasPrefix(k, "play_state ") && !strings.HasPrefix(k, "bookmark ")
		})
		exp := map[string]int{"item " + string(s.pid): 1}
		for _, p := range want {
			if p == s.pid {
				exp["play_state "+string(p)] = 1
			} else {
				exp["bookmark "+string(p)] = 1
			}
		}
		if !reflect.DeepEqual(got, exp) {
			t.Errorf("%s: changes = %v, want %v", when, got, exp)
		}
	}
	reads("untrimmed", users)
	changed("the end alone", func() { trim(t, ctx, s.lib, s.pid, 0, 25000) })
	reads("the end alone", users)
	changed("an end before a place", func() { trim(t, ctx, s.lib, s.pid, 0, 20000) }, s.pid, marks["past the end"])
	changed("a trim", func() { trim(t, ctx, s.lib, s.pid, 2000, 20000) }, s.pid, marks["before the start"], marks["inside"], marks["past the end"])
	reads("trimmed", map[string]int64{"before the start": 0, "inside": 7000, "past the end": 18000, "never started": 0})

	// Set on the trimmed clock.
	if err := play.Checkpoint(ctx, pids["inside"], s.pid, 8000, nil); err != nil {
		t.Fatal(err)
	}
	if err := play.Checkpoint(ctx, pids["past the end"], s.pid, 0, nil); err != nil {
		t.Fatal(err)
	}
	early, err := play.AddBookmark(ctx, pids["never started"], s.pid, 0, "the first note")
	if err != nil {
		t.Fatal(err)
	}
	if b, err := play.Bookmarks(ctx, pids["never started"], s.pid); err != nil || len(b) != 1 || b[0].PositionMS != 0 {
		t.Errorf("a bookmark at the first note = %+v (err %v), want 0", b, err)
	}
	if st, err := play.State(ctx, pids["inside"], s.pid); err != nil || st.PositionMS != 8000 {
		t.Errorf("a place set while trimmed = %+v (err %v), want 8000", st, err)
	}
	changed("taken off", func() { trim(t, ctx, s.lib, s.pid, 0, 0) }, s.pid, marks["before the start"], marks["inside"], marks["past the end"], early)
	for name, pos := range map[string]int64{"before the start": 1500, "inside": 10000, "past the end": 0, "never started": 0} {
		if st, err := play.State(ctx, pids[name], s.pid); err != nil || st.PositionMS != pos {
			t.Errorf("taken off: %s = %+v (err %v), want %d", name, st, err, pos)
		}
	}
	if b, err := play.Bookmarks(ctx, pids["never started"], s.pid); err != nil || len(b) != 1 || b[0].PositionMS != 2000 {
		t.Errorf("the first note once the trim is off = %+v (err %v), want 2000", b, err)
	}
}

// TestATrimWritesTheBufferedPlaceFirst: a place reported before the trim and not written yet is on
// the file's clock.
func TestATrimWritesTheBufferedPlaceFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSong(t, ctx)
	s.lib.Playback().Progress("", s.pid, 9000)
	trim(t, ctx, s.lib, s.pid, 2000, 20000)
	if st, err := s.lib.Playback().State(ctx, "", s.pid); err != nil || st.PositionMS != 7000 {
		t.Errorf("place = %+v (err %v), want 7000 of the trim", st, err)
	}
	if err := s.lib.Playback().Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if st, err := s.lib.Playback().State(ctx, "", s.pid); err != nil || st.PositionMS != 7000 {
		t.Errorf("place once flushed = %+v (err %v), want 7000 of the trim", st, err)
	}
}

func syncedLines(t *testing.T, ctx context.Context, lib *waxbin.Library, pid model.PID) []model.SyncedLine {
	t.Helper()
	ly, err := lib.Lyrics(ctx, pid)
	if err != nil {
		t.Fatalf("lyrics: %v", err)
	}
	return ly.Synced
}

// TestLyricsFollowTheTrimsClock: timed lines from a sidecar and ones somebody typed move with the
// start, a scan in between finds nothing to change, and none is lost to the trim.
func TestLyricsFollowTheTrimsClock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSong(t, ctx)
	writeFile(t, filepath.Join(s.root, "song.lrc"), []byte("[00:00.50]Hello there\n[00:01.50]Oh\n[00:05.00]First\n[00:19.00]Last\n[00:22.00]Credits\n"))
	scanLib(t, ctx, s.lib)
	whole := []model.SyncedLine{{TimeMS: 500, Text: "Hello there"}, {TimeMS: 1500, Text: "Oh"}, {TimeMS: 5000, Text: "First"},
		{TimeMS: 19000, Text: "Last"}, {TimeMS: 22000, Text: "Credits"}}
	if got := syncedLines(t, ctx, s.lib, s.pid); !reflect.DeepEqual(got, whole) {
		t.Fatalf("lines = %+v, want %+v", got, whole)
	}
	trim(t, ctx, s.lib, s.pid, 2000, 20000)
	cut := []model.SyncedLine{{TimeMS: 0, Text: "Oh"}, {TimeMS: 3000, Text: "First"}, {TimeMS: 17000, Text: "Last"}}
	if got := syncedLines(t, ctx, s.lib, s.pid); !reflect.DeepEqual(got, cut) {
		t.Errorf("trimmed lines = %+v, want %+v", got, cut)
	}
	seq, _ := s.lib.LatestChangeSeq(ctx)
	if _, err := s.lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatal(err)
	}
	if got := changesSince(t, ctx, s.lib, seq); len(got) != 0 {
		t.Errorf("a scan of a trimmed song logged %v, want nothing", got)
	}
	trim(t, ctx, s.lib, s.pid, 5000, 0)
	if got, want := syncedLines(t, ctx, s.lib, s.pid), []model.SyncedLine{{TimeMS: 0, Text: "First"}, {TimeMS: 14000, Text: "Last"}, {TimeMS: 17000, Text: "Credits"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("a start on a line = %+v, want %+v", got, want)
	}
	trim(t, ctx, s.lib, s.pid, 0, 0)
	if got := syncedLines(t, ctx, s.lib, s.pid); !reflect.DeepEqual(got, whole) {
		t.Errorf("lines with the trim off = %+v, want %+v", got, whole)
	}

	trim(t, ctx, s.lib, s.pid, 2000, 20000)
	typed := []model.SyncedLine{{TimeMS: 0, Text: "One"}, {TimeMS: 4000, Text: "Two"}}
	if err := s.lib.SetLyrics(ctx, s.pid, &model.Lyrics{Synced: typed}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if got := syncedLines(t, ctx, s.lib, s.pid); !reflect.DeepEqual(got, typed) {
		t.Errorf("typed lines = %+v, want them as sent, %+v", got, typed)
	}
	if typed[1].TimeMS != 4000 {
		t.Error("the caller's lines were moved")
	}
	trim(t, ctx, s.lib, s.pid, 0, 0)
	if got, want := syncedLines(t, ctx, s.lib, s.pid), []model.SyncedLine{{TimeMS: 2000, Text: "One"}, {TimeMS: 6000, Text: "Two"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("typed lines with the trim off = %+v, want %+v", got, want)
	}
}

// openWithLyrics opens a library whose lyrics come from answer, and returns the seconds it was
// asked by, one for each lookup.
func openWithLyrics(t *testing.T, ctx context.Context, db, root string, answer func(enrich.Request) *model.Lyrics) (*waxbin.Library, *[]int) {
	t.Helper()
	asked := &[]int{}
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: db,
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		EnrichmentProviders: []enrich.Provider{&enrich.Mock{ProviderName: "words", Caps: enrich.CapLyrics,
			EnrichFunc: func(_ context.Context, req enrich.Request) (*enrich.Candidate, error) {
				*asked = append(*asked, req.DurationSec)
				if ly := answer(req); ly != nil {
					return &enrich.Candidate{Lyrics: ly}, nil
				}
				return nil, nil
			}}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	return lib, asked
}

func enrichLib(t *testing.T, ctx context.Context, lib *waxbin.Library) {
	t.Helper()
	if _, err := lib.Enrich(ctx, waxbin.EnrichOptions{}); err != nil {
		t.Fatal(err)
	}
}

// TestATrimAsksForLyricsAgain: a provider's lines were matched by the length the song had. They move
// with the start, and the next pass asks by the new length, once, and an answer takes their
// place. A lookup that found nothing for the whole file is asked again too.
func TestATrimAsksForLyricsAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3FromSpec(songSpec()))
	lib, asked := openWithLyrics(t, ctx, db, root, func(req enrich.Request) *model.Lyrics {
		switch req.DurationSec {
		case 26:
			return &model.Lyrics{Synced: []model.SyncedLine{{TimeMS: 5000, Text: "of the video"}}}
		case 18:
			return &model.Lyrics{Synced: []model.SyncedLine{{TimeMS: 3000, Text: "of the song"}}}
		}
		return nil
	})
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "Song")
	enrichLib(t, ctx, lib)
	expect := func(when string, asks []int, ms int64, text string) {
		t.Helper()
		if got := syncedLines(t, ctx, lib, pid); !reflect.DeepEqual(got, []model.SyncedLine{{TimeMS: ms, Text: text}}) {
			t.Errorf("%s: lines = %+v, want %q at %d", when, got, text, ms)
		}
		if !reflect.DeepEqual(*asked, asks) {
			t.Errorf("%s: asked by %v seconds, want %v", when, *asked, asks)
		}
	}
	expect("the whole file", []int{26}, 5000, "of the video")
	trim(t, ctx, lib, pid, 2000, 20000)
	expect("trimmed, before a pass", []int{26}, 3000, "of the video")
	enrichLib(t, ctx, lib)
	enrichLib(t, ctx, lib)
	expect("after two passes", []int{26, 18}, 3000, "of the song")
	trim(t, ctx, lib, pid, 2000, 12000)
	enrichLib(t, ctx, lib)
	enrichLib(t, ctx, lib)
	expect("a length nothing is known by", []int{26, 18, 10}, 3000, "of the song")
	trim(t, ctx, lib, pid, 0, 0)
	enrichLib(t, ctx, lib)
	expect("taken off", []int{26, 18, 10, 26}, 5000, "of the video")

	// A host that has looked for itself and sends the lines it read answers for them.
	trim(t, ctx, lib, pid, 2000, 20000)
	ly, err := lib.Lyrics(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.SetLyrics(ctx, pid, ly, model.LockWrite{}, model.ForceNone); err != nil {
		t.Fatal(err)
	}
	enrichLib(t, ctx, lib)
	expect("sent again by the host", []int{26, 18, 10, 26}, 3000, "of the video")

	// Words a host fetched and left unlocked have no lookup behind them, and are not asked for again.
	if err := lib.SetLyrics(ctx, pid, &model.Lyrics{Source: model.SourceEnrichment, Provider: "host", Unsynced: "the host's"}, model.LockWrite{}, model.ForceNone); err != nil {
		t.Fatal(err)
	}
	rawExec(t, db, "DELETE FROM entity_enrichment WHERE entity_type = 'lyrics'")
	enrichLib(t, ctx, lib)
	if ly, err := lib.Lyrics(ctx, pid); err != nil || ly.Unsynced != "the host's" || len(*asked) != 4 {
		t.Errorf("a host's words = %+v (err %v) after asks %v, want them left alone", ly, err, *asked)
	}
}

// wordsByLength answers a lookup by the song's whole length with a line at 5000 and by any other with
// one at 3000.
func wordsByLength(req enrich.Request) *model.Lyrics {
	if req.DurationSec == songMS/1000 {
		return &model.Lyrics{Synced: []model.SyncedLine{{TimeMS: 5000, Text: "whole"}}}
	}
	return &model.Lyrics{Synced: []model.SyncedLine{{TimeMS: 3000, Text: "cut"}}}
}

// writeRecording writes a song with a recording id, which its item is known by whatever its audio.
func writeRecording(t *testing.T, ctx context.Context, path string, kbps int, seed byte) {
	t.Helper()
	sp := songSpec()
	sp.Audio = testaudio.FramesAt(kbps, 1000, seed)
	writeFile(t, path, testaudio.BuildMP3FromSpec(sp))
	tagFile(t, ctx, path, [][]string{{"MUSICBRAINZ_TRACKID", uploadRecording}})
}

// TestAScanThatEndsATrimSaysSo: a better encoding of a trimmed song plays whole, and with it gone the
// trim is back. Each time the places that read otherwise are announced, as they are where somebody
// sets the trim, and the next pass asks for the lyrics of the length there is now.
func TestAScanThatEndsATrimSaysSo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	lib, asked := openWithLyrics(t, ctx, db, root, wordsByLength)
	first, better := filepath.Join(root, "a", "song.mp3"), filepath.Join(root, "b", "song.mp3")
	writeRecording(t, ctx, first, 128, 1)
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "Song")
	trim(t, ctx, lib, pid, 10000, 20000)
	if err := lib.Playback().Checkpoint(ctx, "", pid, 5000, nil); err != nil {
		t.Fatal(err)
	}
	mark, err := lib.Playback().AddBookmark(ctx, "", pid, 5000, "here")
	if err != nil {
		t.Fatal(err)
	}
	enrichLib(t, ctx, lib)
	step := func(when string, do func(), announced int, place int64, asks []int, line int64) {
		t.Helper()
		seq, err := lib.LatestChangeSeq(ctx)
		if err != nil {
			t.Fatal(err)
		}
		do()
		scanLib(t, ctx, lib)
		if got := changesSince(t, ctx, lib, seq); got["play_state "+string(pid)] != announced || got["bookmark "+string(mark)] != announced {
			t.Errorf("%s: changes = %v, want %d of the play state and the bookmark", when, got, announced)
		}
		if st, err := lib.Playback().State(ctx, "", pid); err != nil || st.PositionMS != place {
			t.Errorf("%s: place = %+v (err %v), want %d", when, st, err, place)
		}
		enrichLib(t, ctx, lib)
		enrichLib(t, ctx, lib)
		if got := syncedLines(t, ctx, lib, pid); len(got) != 1 || got[0].TimeMS != line || !reflect.DeepEqual(*asked, asks) {
			t.Errorf("%s: lines = %+v after asks by %v, want one at %d after %v", when, got, *asked, line, asks)
		}
		verifyClean(t, ctx, lib)
	}
	step("nothing new", func() {}, 0, 5000, []int{10}, 3000)
	step("a better encoding", func() { writeRecording(t, ctx, better, 320, 1) }, 1, 15000, []int{10, 26}, 5000)
	step("the better one gone", func() {
		if err := os.Remove(better); err != nil {
			t.Fatal(err)
		}
	}, 1, 5000, []int{10, 26, 10}, 3000)
	step("the trash and back", func() {
		v, err := lib.Get(ctx, pid)
		if err != nil {
			t.Fatal(err)
		}
		deleteFiles(t, lib, v.FilePID)
		entries, err := lib.Trash(ctx, false, 0)
		if err != nil || len(entries) != 1 {
			t.Fatalf("trash = %+v (err %v)", entries, err)
		}
		if err := lib.RestoreTrash(ctx, entries[0].PID); err != nil {
			t.Fatal(err)
		}
	}, 0, 5000, []int{10, 26, 10}, 3000)
	step("other audio in the file", func() { writeRecording(t, ctx, first, 128, 77) }, 1, 15000, []int{10, 26, 10, 26}, 5000)
}

// TestAScanThatEndsATrimAsksAgainWhereNothingWasFound: the miss was by the length of the trim.
func TestAScanThatEndsATrimAsksAgainWhereNothingWasFound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	lib, asked := openWithLyrics(t, ctx, db, root, func(req enrich.Request) *model.Lyrics {
		if req.DurationSec == 10 {
			return nil
		}
		return wordsByLength(req)
	})
	writeRecording(t, ctx, filepath.Join(root, "a", "song.mp3"), 128, 1)
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "Song")
	trim(t, ctx, lib, pid, 10000, 20000)
	enrichLib(t, ctx, lib)
	enrichLib(t, ctx, lib)
	writeRecording(t, ctx, filepath.Join(root, "b", "song.mp3"), 320, 1)
	scanLib(t, ctx, lib)
	enrichLib(t, ctx, lib)
	if got := syncedLines(t, ctx, lib, pid); len(got) != 1 || got[0].TimeMS != 5000 || !reflect.DeepEqual(*asked, []int{10, 26}) {
		t.Errorf("lines = %+v after asks by %v, want the whole song's after 10 and 26", got, *asked)
	}
}

// TestAFoldThatBringsATrimAsksForLyricsAgain: the song that takes the trim on had its own looked up
// for its whole file.
func TestAFoldThatBringsATrimAsksForLyricsAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	lib, asked := openWithLyrics(t, ctx, db, root, wordsByLength)
	low, high := songSpec(), songSpec()
	low.Title, low.Audio = "Known", testaudio.FramesAt(128, 1000, 5)
	high.Title, high.Audio = "Video", testaudio.FramesAt(320, 1000, 5)
	known, video := filepath.Join(root, "known", "a.mp3"), filepath.Join(root, "video", "a.mp3")
	writeFile(t, known, testaudio.BuildMP3FromSpec(low))
	writeFile(t, video, testaudio.BuildMP3FromSpec(high))
	tagFile(t, ctx, known, [][]string{{"MUSICBRAINZ_TRACKID", uploadRecording}})
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "Known")
	enrichLib(t, ctx, lib)
	trim(t, ctx, lib, itemPIDByTitle(t, ctx, lib, "Video"), 2000, 20000)
	*asked = nil
	tagFile(t, ctx, video, [][]string{{"MUSICBRAINZ_TRACKID", uploadRecording}})
	scanLib(t, ctx, lib)
	enrichLib(t, ctx, lib)
	if got := syncedLines(t, ctx, lib, pid); len(got) != 1 || got[0].TimeMS != 3000 || !reflect.DeepEqual(*asked, []int{18}) {
		t.Errorf("lines = %+v after asks by %v, want the trim's after 18", got, *asked)
	}
}

// TestAnAnswerToTheOldLengthIsNotKept: a song is trimmed while a pass waits for its lyrics. What comes
// back is of the length before, and the next pass asks by the one there is.
func TestAnAnswerToTheOldLengthIsNotKept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3FromSpec(songSpec()))
	var lib *waxbin.Library
	var pid model.PID
	trimmed := false
	lib, asked := openWithLyrics(t, ctx, db, root, func(req enrich.Request) *model.Lyrics {
		if !trimmed {
			trimmed = true
			trim(t, ctx, lib, pid, 2000, 20000)
		}
		return wordsByLength(req)
	})
	scanLib(t, ctx, lib)
	pid = itemPIDByTitle(t, ctx, lib, "Song")
	enrichLib(t, ctx, lib)
	enrichLib(t, ctx, lib)
	enrichLib(t, ctx, lib)
	if got := syncedLines(t, ctx, lib, pid); len(got) != 1 || got[0].TimeMS != 3000 || !reflect.DeepEqual(*asked, []int{26, 18}) {
		t.Errorf("lines = %+v after asks by %v, want the trim's after 26 and 18", got, *asked)
	}
}

// TestLockedLyricsAreNotLookedUp: an instrumental whose wrong lyrics somebody cleared and locked is
// asked about by no pass, and a locked set a trim left behind the times is not either.
func TestLockedLyricsAreNotLookedUp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3FromSpec(songSpec()))
	lib, asked := openWithLyrics(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root, func(enrich.Request) *model.Lyrics {
		return &model.Lyrics{Unsynced: "wrong"}
	})
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "Song")
	if err := lib.SetLyrics(ctx, pid, nil, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	seq, _ := lib.LatestChangeSeq(ctx)
	enrichLib(t, ctx, lib)
	if got := changesSince(t, ctx, lib, seq); len(got) != 0 || len(*asked) != 0 {
		t.Errorf("a pass asked %d times and logged %v, want neither", len(*asked), got)
	}
	if err := lib.SetLyrics(ctx, pid, &model.Lyrics{Source: model.SourceEnrichment, Provider: "words", Unsynced: "right"}, model.LockOn.By(nil), model.ForceAll); err != nil {
		t.Fatal(err)
	}
	trim(t, ctx, lib, pid, 2000, 20000)
	enrichLib(t, ctx, lib)
	if ly, err := lib.Lyrics(ctx, pid); err != nil || ly.Unsynced != "right" || len(*asked) != 0 {
		t.Errorf("locked words = %+v (err %v) after %d asks, want them left alone", ly, err, len(*asked))
	}
	if err := lib.Unlock(ctx, pid, "lyrics"); err != nil {
		t.Fatal(err)
	}
	enrichLib(t, ctx, lib)
	if ly, err := lib.Lyrics(ctx, pid); err != nil || ly.Unsynced != "wrong" || len(*asked) != 1 {
		t.Errorf("unlocked words = %+v (err %v) after %d asks, want them asked for by the new length", ly, err, len(*asked))
	}
}

// TestATrimmedSongIsServedFromItsStart: the location a transcoder opens carries the trim to the
// sample, and a trim set later replaces the cached one.
func TestATrimmedSongIsServedFromItsStart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSong(t, ctx)
	cache, err := pidpath.New(ctx, s.lib, pidpath.Options{PollInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	span := func(when string, trimmed bool, from, to int64) {
		t.Helper()
		if err := cache.Poll(ctx); err != nil {
			t.Fatal(err)
		}
		loc, err := cache.Locate(ctx, s.pid)
		if err != nil {
			t.Fatal(err)
		}
		f, e, err := loc.Span()
		if err != nil || f != from || e != to || loc.Trimmed != trimmed || loc.Virtual || loc.Path != s.path {
			t.Errorf("%s: %+v spans %d to %d (err %v), want %d to %d", when, loc, f, e, err, from, to)
		}
	}
	span("untrimmed", false, 0, 0)
	trim(t, ctx, s.lib, s.pid, 2340, 12340)
	span("trimmed", true, 103194, 544194) // 44,100 samples a second
	trim(t, ctx, s.lib, s.pid, 2340, 0)
	span("to the file's end", true, 103194, 0)
	trim(t, ctx, s.lib, s.pid, 0, 0)
	span("taken off", false, 0, 0)
}

// TestAnExportCarriesTheTrim: with the places beside it as stored, on the file's clock.
func TestAnExportCarriesTheTrim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSong(t, ctx)
	trim(t, ctx, s.lib, s.pid, 2000, 20000)
	if err := s.lib.Playback().Checkpoint(ctx, "", s.pid, 7000, nil); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := s.lib.Export(ctx, &buf); err != nil {
		t.Fatal(err)
	}
	snap, err := port.ReadSnapshot(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Items) != 1 || snap.Items[0].TrimStartMS != 2000 || snap.Items[0].TrimEndMS != 20000 {
		t.Errorf("items = %+v, want the trim", snap.Items)
	}
	if len(snap.PlayState) != 1 || snap.PlayState[0].PositionMS != 9000 {
		t.Errorf("play states = %+v, want the place on the file's clock, 9000", snap.PlayState)
	}
}

// TestAReadOnlyLibrarysTrackTakesATrim: nothing is written to its files.
func TestAReadOnlyLibrarysTrackTakesATrim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSong(t, ctx)
	setReadOnly(t, ctx, s.lib, libraryPIDFor(t, ctx, s.lib, s.root), true)
	trim(t, ctx, s.lib, s.pid, 2000, 20000)
	plays(t, ctx, s.lib, s.pid, "read-only", true, 2000, 20000, 18000)
}
