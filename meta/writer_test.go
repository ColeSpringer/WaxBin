package meta

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
	wlerr "github.com/colespringer/waxlabel/waxerr"
)

// TestWriteCodeRefusesWhatTheFormatCannotHold: a write the format has no room for is
// refused for the file and edit, whatever is tried again, so it is CodeUnsupported like a
// picture too large: an APEv2 tag that several covers push past 16 MiB has read
// content-too-large since WaxLabel 1.10, where it read picture-too-large.
func TestWriteCodeRefusesWhatTheFormatCannotHold(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		err  error
		want waxerr.Code
	}{
		{wlerr.ErrPictureTooLarge, waxerr.CodeUnsupported},
		{wlerr.ErrContentTooLarge, waxerr.CodeUnsupported},
		{wlerr.ErrInvalidData, waxerr.CodeInvalid},
	} {
		if got := writeCode(fmt.Errorf("prepare: %w", c.err), waxerr.CodeInvalid); got != c.want {
			t.Errorf("writeCode(%v) = %s, want %s", c.err, got, c.want)
		}
	}
}

// TestTagKeyForField pins the canonical field-to-tag-key map that both the organize
// tag-write and the catalog field-edit write-back share, so the two never drift.
func TestTagKeyForField(t *testing.T) {
	t.Parallel()
	want := map[string]string{
		"title": "TITLE", "artist": "ARTIST", "album": "ALBUM", "album_artist": "ALBUMARTIST",
		"composer": "COMPOSER", "comment": "COMMENT", "genre": "GENRE", "year": "RECORDINGDATE", "date": "RECORDINGDATE",
		"track_no": "TRACKNUMBER", "disc_no": "DISCNUMBER",
		"track_total": "TRACKTOTAL", "disc_total": "DISCTOTAL",
	}
	for field, wantKey := range want {
		if got, ok := TagKeyForField(field); !ok || got != wantKey {
			t.Errorf("TagKeyForField(%q) = %q, %v; want %q, true", field, got, ok, wantKey)
		}
	}
	// A field with no on-disk tag correspondence (a book-only field, or a bogus name).
	for _, f := range []string{"author", "narrator", "series", "subtitle", "nope"} {
		if _, ok := TagKeyForField(f); ok {
			t.Errorf("TagKeyForField(%q): want no mapping", f)
		}
	}
}

// TestWriterRoundTripPreservesEssence writes a tag and confirms it reads back while
// the audio essence hash is unchanged (a tag edit must never alter audio).
func TestWriterRoundTripPreservesEssence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "song.mp3")
	if err := os.WriteFile(path, testaudio.BuildMP3("Song", "Artist", "Album", 1), 0o644); err != nil {
		t.Fatal(err)
	}

	r := NewReader()
	before, err := r.Read(ctx, path)
	if err != nil {
		t.Fatalf("read before: %v", err)
	}

	w := NewWriter()
	res, err := w.Apply(ctx, path, []TagEdit{
		{Key: "ALBUMARTIST", Values: []string{"Various Artists"}},
		{Key: "REPLAYGAIN_TRACK_GAIN", Values: []string{"-6.35 dB"}},
	})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !res.Changed || res.ContentHash == "" || res.Size == 0 {
		t.Fatalf("write result = %+v, want changed with size+hash", res)
	}

	after, err := r.Read(ctx, path)
	if err != nil {
		t.Fatalf("read after: %v", err)
	}
	if after.Tags.AlbumArtist != "Various Artists" {
		t.Errorf("albumArtist = %q, want Various Artists", after.Tags.AlbumArtist)
	}
	if before.EssenceHash == "" {
		t.Fatal("test fixture has no essence hash")
	}
	if after.EssenceHash != before.EssenceHash {
		t.Errorf("essence changed by tag write: before=%s after=%s", before.EssenceHash, after.EssenceHash)
	}

	// A second identical write is a no-op.
	res2, err := w.Apply(ctx, path, []TagEdit{{Key: "ALBUMARTIST", Values: []string{"Various Artists"}}})
	if err != nil {
		t.Fatalf("apply no-op: %v", err)
	}
	if res2.Changed {
		t.Error("identical re-write reported Changed=true")
	}
}

// TestApplyDropsOnlyTheNamedValues: a clear narrowed to values takes those, matched without
// case or surrounding space, and leaves a file that names another value as it was.
func TestApplyDropsOnlyTheNamedValues(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const ours, theirs = "11111111-2222-3333-4444-555555555555", "66666666-7777-8888-9999-000000000000"
	drop := []TagEdit{{Key: string(tag.MBReleaseGroupID), Drop: []string{ours}}}
	w, r := NewWriter(), NewReader()
	for _, c := range []struct {
		name, group, want string
		changed           bool
	}{
		{"ours.mp3", " " + strings.ToUpper(ours), "", true},
		{"theirs.mp3", theirs, theirs, false},
	} {
		path := filepath.Join(t.TempDir(), c.name)
		if err := os.WriteFile(path, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Artist: "A", Album: "B", Track: 1,
			TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Release Group Id", Value: c.group}}}), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := w.Apply(ctx, path, drop)
		if err != nil {
			t.Fatalf("%s: apply: %v", c.name, err)
		}
		if res.Changed != c.changed {
			t.Errorf("%s: changed = %v, want %v", c.name, res.Changed, c.changed)
		}
		fm, err := r.Read(ctx, path)
		if err != nil {
			t.Fatalf("%s: read: %v", c.name, err)
		}
		if fm.Tags.MBReleaseGroupID != c.want {
			t.Errorf("%s: group = %q, want %q", c.name, fm.Tags.MBReleaseGroupID, c.want)
		}
	}
}

// TestApplyCustomTagGuardsTheKey: a custom tag is written only where it lands as itself. A
// file whose format would write the key onto a modelled field (TCMP, the ID3 compilation
// frame, on an MP3; an MP4 name folded onto a MusicBrainz id) refuses it and is left
// untouched, a key the format cannot store (one letter, which no APEv2 item name is) is
// reported as a lost write, and the same key on a FLAC, whose comments are free-form, is an
// ordinary custom tag.
func TestApplyCustomTagGuardsTheKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mp3 := writeTemp(t, "song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "T", Artist: "A", Album: "Al"}))
	m4a := writeTemp(t, "song.m4a", testaudio.Fixture(t, "sample.m4a"))
	flac := writeTemp(t, "song.flac", testaudio.EncodeAs(t, "flac", "", 8000, testaudio.ReferenceSignal(8000, time.Second)))
	wv := writeTemp(t, "song.wv", testaudio.EncodeAs(t, "wavpack", "", 8000, testaudio.ReferenceSignal(8000, time.Second)))
	w := NewWriter()
	one := func(path, key string, values []string) (*CustomTagsResult, error) {
		return w.ApplyCustomTags(ctx, path, []TagEdit{{Key: key, Values: values}})
	}

	for _, c := range []struct{ path, key string }{
		{mp3, "TCMP"}, {m4a, "MUSICBRAINZ TRACK ID"},
	} {
		before, err := os.ReadFile(c.path)
		if err != nil {
			t.Fatal(err)
		}
		res, err := one(c.path, c.key, []string{"x"})
		if refused := res.Refused[c.key]; err != nil || !waxerr.Is(refused, waxerr.CodeUnsupported) || !errors.Is(refused, ErrNotCustomTag) {
			t.Errorf("%s on %s = %+v (err %v), want it refused as a field of the format's own", c.key, filepath.Base(c.path), res, err)
		}
		if after, _ := os.ReadFile(c.path); !bytes.Equal(before, after) {
			t.Errorf("%s on %s rewrote the file", c.key, filepath.Base(c.path))
		}
	}

	res, err := one(wv, "X", []string{"x"})
	if err != nil || res.Changed || len(res.Refused) != 0 || !slices.ContainsFunc(res.Warnings, func(wn model.TagWriteWarning) bool {
		return wn.Unrepresented && wn.Key == "X"
	}) {
		t.Errorf("X on wv = %+v (err %v), want an unchanged file and the value reported lost", res, err)
	}

	for _, path := range []string{mp3, flac} {
		key := "MOOD"
		if path == flac {
			key = "TCMP"
		}
		res, err := one(path, key, []string{"calm"})
		if err != nil || !res.Changed || len(res.Refused) != 0 || slices.ContainsFunc(res.Warnings, func(wn model.TagWriteWarning) bool { return wn.Unrepresented }) {
			t.Fatalf("%s on %s = %+v (err %v), want a clean write", key, filepath.Base(path), res, err)
		}
		fm, err := NewReader().Read(ctx, path)
		if err != nil || !slices.Equal(fm.Tags.Custom[key], []string{"calm"}) {
			t.Errorf("%s on %s reads back %v (err %v), want [calm]", key, filepath.Base(path), fm.Tags.Custom[key], err)
		}
	}
	if res, err := one(mp3, "ABSENT", nil); err != nil || res.Changed || len(res.Warnings) != 0 || len(res.Refused) != 0 {
		t.Errorf("clearing an absent key = %+v (err %v), want a quiet no-op", res, err)
	}
}

// TestJudgeCustomTagReadsTheChanges: the values landing under another tag key while the
// requested one did not take them is the format's own field (permanent for the file);
// another key changing beside a key that landed is a side effect, refused for itself; a
// picture or chapter delta is no tag key and the write goes ahead.
func TestJudgeCustomTagReadsTheChanges(t *testing.T) {
	t.Parallel()
	x := []string{"x"}
	for _, c := range []struct {
		name       string
		values     []string
		held       []string
		changes    []tag.Change
		refused    bool
		notCustom  bool
		lostKeyRow bool
	}{
		{"landed alone", x, nil, []tag.Change{{Key: "MOOD", Kind: tag.ChangeAdded, New: x}}, false, false, false},
		{"landed beside a picture delta", x, nil, []tag.Change{
			{Key: "MOOD", Kind: tag.ChangeAdded, New: x}, {Key: "pictures", Kind: tag.ChangeChanged}}, false, false, false},
		{"written as another field", x, nil, []tag.Change{{Key: "ALBUMARTIST", Kind: tag.ChangeAdded, New: x}}, true, true, false},
		{"landed while another field changed", x, nil, []tag.Change{
			{Key: "MOOD", Kind: tag.ChangeAdded, New: x}, {Key: "ARTIST", Kind: tag.ChangeRemoved}}, true, false, false},
		{"a clear that would remove another field", nil, nil, []tag.Change{{Key: "ALBUMARTIST", Kind: tag.ChangeRemoved}}, true, false, false},
		{"dropped without a word", x, nil, nil, false, false, true},
		{"already held", x, x, nil, false, false, false},
	} {
		got, err := judgeCustomTag("op", "MOOD", c.values, c.held, c.changes, nil)
		if (err != nil) != c.refused || errors.Is(err, ErrNotCustomTag) != c.notCustom {
			t.Errorf("%s: err = %v, want refused %v, not custom %v", c.name, err, c.refused, c.notCustom)
		}
		lost := slices.ContainsFunc(got, func(wn model.TagWriteWarning) bool { return wn.Unrepresented && wn.Key == "MOOD" })
		if lost != c.lostKeyRow {
			t.Errorf("%s: lost warning %v, want %v", c.name, lost, c.lostKeyRow)
		}
	}
}

// TestApplyCustomTagsWritesThemTogether: keys the format takes as themselves go in with one
// rewrite, a clear among them, and the same keys again rewrite nothing; a file whose format
// writes one key as a field of its own still takes the others in one rewrite, naming the one
// it refused and leaving that field alone.
func TestApplyCustomTagsWritesThemTogether(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mp3 := writeTemp(t, "song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "T", Artist: "A", Album: "Al"}))
	w := NewWriter()
	if _, err := w.ApplyCustomTags(ctx, mp3, []TagEdit{{Key: "OCCASION", Values: []string{"party"}}}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	read := func() map[string][]string {
		t.Helper()
		fm, err := NewReader().Read(ctx, mp3)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return fm.Tags.Custom
	}

	together := []TagEdit{{Key: "MOOD", Values: []string{"calm"}}, {Key: "STYLE", Values: []string{"lofi"}}, {Key: "OCCASION"}}
	res, err := w.ApplyCustomTags(ctx, mp3, together)
	if err != nil || !res.Changed || len(res.Refused) != 0 {
		t.Fatalf("together = %+v (err %v), want the file rewritten and nothing refused", res, err)
	}
	if c := read(); !slices.Equal(c["MOOD"], []string{"calm"}) || !slices.Equal(c["STYLE"], []string{"lofi"}) || c["OCCASION"] != nil {
		t.Errorf("custom tags = %v, want MOOD and STYLE set and OCCASION cleared", c)
	}
	if res, err := w.ApplyCustomTags(ctx, mp3, together); err != nil || res.Changed {
		t.Errorf("the same keys again = %+v (err %v), want no rewrite", res, err)
	}

	res, err = w.ApplyCustomTags(ctx, mp3, []TagEdit{
		{Key: "TCMP", Values: []string{"1"}}, {Key: "MOOD", Values: []string{"bright"}}, {Key: "GROOVE", Values: []string{"y"}},
	})
	if err != nil || !res.Changed || len(res.Refused) != 1 || !errors.Is(res.Refused["TCMP"], ErrNotCustomTag) {
		t.Fatalf("with a format's own key = %+v (err %v), want the others written and TCMP refused as not custom", res, err)
	}
	fm, err := NewReader().Read(ctx, mp3)
	if err != nil || fm.Tags.Compilation || !slices.Equal(fm.Tags.Custom["MOOD"], []string{"bright"}) ||
		!slices.Equal(fm.Tags.Custom["GROOVE"], []string{"y"}) {
		t.Errorf("after the fallback: compilation %v, custom %v (err %v), want MOOD and GROOVE alone written",
			fm.Tags.Compilation, fm.Tags.Custom, err)
	}

	if res, err := w.ApplyCustomTags(ctx, mp3, []TagEdit{{Key: "TCMP", Values: []string{"0"}}}); err != nil ||
		res.Changed || !errors.Is(res.Refused["TCMP"], ErrNotCustomTag) {
		t.Errorf("one refused key = %+v (err %v), want it refused with no rewrite", res, err)
	}
}

// TestJudgeCustomTagsReadsTheChanges: several keys landing as asked go ahead; any other
// key changing refuses the combined write, which the caller then makes a key at a time; a
// key the plan dropped without a word is reported lost.
func TestJudgeCustomTagsReadsTheChanges(t *testing.T) {
	t.Parallel()
	x, y := []string{"x"}, []string{"y"}
	edits := []TagEdit{{Key: "MOOD", Values: x}, {Key: "STYLE", Values: y}}
	for _, c := range []struct {
		name    string
		held    map[string][]string
		changes []tag.Change
		refused bool
		lost    []string
	}{
		{"both landed", nil, []tag.Change{{Key: "MOOD", New: x}, {Key: "STYLE", New: y}}, false, nil},
		{"one already held", map[string][]string{"STYLE": y}, []tag.Change{{Key: "MOOD", New: x}}, false, nil},
		{"another field changed", nil, []tag.Change{{Key: "MOOD", New: x}, {Key: "ALBUMARTIST", New: y}}, true, nil},
		{"beside a picture delta", nil, []tag.Change{{Key: "MOOD", New: x}, {Key: "STYLE", New: y}, {Key: "pictures"}}, false, nil},
		{"one dropped", nil, []tag.Change{{Key: "MOOD", New: x}}, false, []string{"STYLE"}},
	} {
		got, err := judgeCustomTags("op", edits, c.held, c.changes, nil)
		if (err != nil) != c.refused {
			t.Errorf("%s: err = %v, want refused %v", c.name, err, c.refused)
		}
		var lost []string
		for _, wn := range got {
			if wn.Unrepresented {
				lost = append(lost, wn.Key)
			}
		}
		if !slices.Equal(lost, c.lost) {
			t.Errorf("%s: lost %v, want %v", c.name, lost, c.lost)
		}
	}
}

// TestApplyCustomTagsIsolatesAValueTheWriterRefuses: a value the tag writer refuses to
// prepare (a NUL byte here) is refused alone while the other keys go in with one rewrite,
// and a file whose every key the writer refuses fails whole, as a lone such key does.
func TestApplyCustomTagsIsolatesAValueTheWriterRefuses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mp3 := writeTemp(t, "song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "T", Artist: "A", Album: "Al"}))
	w := NewWriter()
	res, err := w.ApplyCustomTags(ctx, mp3, []TagEdit{
		{Key: "MOOD", Values: []string{"calm"}}, {Key: "STYLE", Values: []string{"a\x00b"}}, {Key: "GROOVE", Values: []string{"y"}},
	})
	if err != nil || !res.Changed || len(res.Refused) != 1 || res.Refused["STYLE"] == nil {
		t.Fatalf("with one bad value = %+v (err %v), want STYLE refused alone and the others written", res, err)
	}
	fm, err := NewReader().Read(ctx, mp3)
	if err != nil || !slices.Equal(fm.Tags.Custom["MOOD"], []string{"calm"}) || !slices.Equal(fm.Tags.Custom["GROOVE"], []string{"y"}) ||
		fm.Tags.Custom["STYLE"] != nil {
		t.Errorf("custom on disk = %v (err %v), want MOOD and GROOVE alone", fm.Tags.Custom, err)
	}
	for _, edits := range [][]TagEdit{
		{{Key: "STYLE", Values: []string{"a\x00b"}}},
		{{Key: "STYLE", Values: []string{"a\x00b"}}, {Key: "OTHER", Values: []string{"c\x00d"}}},
	} {
		if res, err := w.ApplyCustomTags(ctx, mp3, edits); err == nil {
			t.Errorf("%d bad keys = %+v, want the file to fail whole", len(edits), res)
		}
	}
}

// TestCheckJudgesAWriteWithoutMakingIt: Check answers what Apply would do with the same
// edits and leaves every file as it was: a writable file takes them, and a WMA and a
// fragmented MP4, which the writer reads and never writes, are refused.
func TestCheckJudgesAWriteWithoutMakingIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	edits := []TagEdit{{Key: string(tag.MBReleaseID), Values: []string{"e4000000-0000-4000-8000-000000000001"}}}
	mp3 := writeTemp(t, "a.mp3", testaudio.BuildMP3("A", "Artist", "Album", 1))
	before, err := os.ReadFile(mp3)
	if err != nil {
		t.Fatal(err)
	}
	if lost, err := NewWriter().Check(ctx, mp3, edits); err != nil || len(lost) != 0 {
		t.Errorf("Check on an mp3 = %v lost (err %v), want the edits taken", lost, err)
	}
	if after, err := os.ReadFile(mp3); err != nil || !bytes.Equal(before, after) {
		t.Errorf("Check changed the file (err %v)", err)
	}
	rate := 44100
	for name, data := range map[string][]byte{
		"a.wma":    testaudio.Fixture(t, "lossless-s16.wma"),
		"frag.m4a": testaudio.EncodeAs(t, "aac", "fragmented", rate, testaudio.ReferenceSignal(rate, time.Second/2)),
	} {
		if _, err := NewWriter().Check(ctx, writeTemp(t, name, data), edits); !waxerr.Is(err, waxerr.CodeUnsupported) || !FormRefused(err) {
			t.Errorf("Check on %s = %v, want the file's form refused", name, err)
		}
	}
	if _, err := NewWriter().Check(ctx, filepath.Join(t.TempDir(), "gone.mp3"), edits); err == nil || FormRefused(err) {
		t.Errorf("Check on a missing file = %v, want an error that is not the file's form", err)
	}
}

// TestCheckRefusesAFileItCannotReplace: a write replaces the file through its folder, so
// Check refuses one it could not replace now, a folder that takes no new file or, on
// Windows, a read-only file, and still writes nothing.
func TestCheckRefusesAFileItCannotReplace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := writeTemp(t, "a.mp3", testaudio.BuildMP3("A", "Artist", "Album", 1))
	if runtime.GOOS == "windows" {
		if err := os.Chmod(path, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
	} else {
		if os.Geteuid() == 0 {
			t.Skip("root writes past a folder's mode")
		}
		dir := filepath.Dir(path)
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	}
	edits := []TagEdit{{Key: string(tag.MBReleaseID), Values: []string{"e4000000-0000-4000-8000-000000000001"}}}
	if _, err := NewWriter().Check(ctx, path, edits); err == nil {
		t.Fatal("Check on a file it cannot replace passed")
	}
}

// TestCheckProbesBeforeItParses: the question of whether the file can be replaced is
// asked before the file is read, so one held by its folder costs no parse and answers
// as a file that cannot be written now.
func TestCheckProbesBeforeItParses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := writeTemp(t, "junk.mp3", []byte("not audio at all"))
	if runtime.GOOS == "windows" {
		if err := os.Chmod(path, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
	} else {
		if os.Geteuid() == 0 {
			t.Skip("root writes past a folder's mode")
		}
		dir := filepath.Dir(path)
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	}
	_, err := NewWriter().Check(ctx, path, []TagEdit{{Key: "TITLE", Values: []string{"x"}}})
	if !waxerr.Is(err, waxerr.CodeIO) {
		t.Errorf("Check on an unreadable file it cannot replace = %v (code %s), want the replace refused first", err, waxerr.CodeOf(err))
	}
}

// TestApplyLeavesAValueReadFromAnotherKey: a file states its year only as an original date, or
// its tempo only in the TBPM ffmpeg carries over. An edit giving the value a scan already reads
// leaves the file as it is, and one giving another writes it.
func TestApplyLeavesAValueReadFromAnotherKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct{ held, field, same, other string }{
		{"ORIGINALDATE", "year", "1999", "2001"},
		{"RELEASEDATE", "year", "1999", "2001"},
		{"TBPM", "bpm", "128", "130"},
	} {
		t.Run(c.held, func(t *testing.T) {
			t.Parallel()
			p := writeTemp(t, "converted.flac", testaudio.EncodeAs(t, "flac", "", 8000, testaudio.ReferenceSignal(8000, time.Second)))
			doc, err := waxlabel.ParseFile(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			held := c.same
			if c.field == "year" {
				held += "-03-01"
			}
			plan, err := doc.Edit().Set(tag.Key(c.held), held).Prepare()
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
				t.Fatal(err)
			}
			key, _ := TagKeyForField(c.field)
			for _, v := range []string{c.same, c.other} {
				e := TagEdit{Key: key, Values: []string{v}}
				if c.field == "year" {
					year, _ := strconv.Atoi(v)
					e = YearEdit(year, "")
				}
				res, err := NewWriter().Apply(ctx, p, []TagEdit{e})
				if err != nil {
					t.Fatal(err)
				}
				if res.Changed != (v == c.other) {
					t.Errorf("%s = %s: changed = %v", c.field, v, res.Changed)
				}
				fm, err := NewReader().Read(ctx, p)
				if err != nil {
					t.Fatal(err)
				}
				if got := map[string]int{"year": fm.Tags.Year, "bpm": fm.Tags.BPM}[c.field]; strconv.Itoa(got) != v {
					t.Errorf("%s reads %d, want %s", c.field, got, v)
				}
			}
		})
	}
}
