package meta

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
)

// id3v24 is an MP3 with an ID3v2.4 tag of the given frames, a frame's id and its text each; a
// user frame's text holds its description and a NUL ahead of its value.
func id3v24(frames [][2]string) []byte {
	size := func(n int) []byte {
		return []byte{byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}
	}
	var body []byte
	for _, f := range frames {
		text := append([]byte{3}, f[1]...)
		body = append(body, f[0]...)
		body = append(body, size(len(text))...)
		body = append(append(body, 0, 0), text...)
	}
	out := append([]byte{'I', 'D', '3', 4, 0, 0}, size(len(body))...)
	return append(append(out, body...), testaudio.DefaultAudio()...)
}

// editionFile writes a file of the format ext names with the given tags.
func editionFile(t *testing.T, ext string, edits []TagEdit) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "song"+ext)
	var data []byte
	switch ext {
	case ".flac":
		data = testaudio.EncodeAs(t, "flac", "", 44100, testaudio.ReferenceSignal(44100, time.Second))
	case ".m4a":
		data = testaudio.Fixture(t, "sample.m4a")
	default:
		data = id3v24(nil)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if len(edits) > 0 {
		if _, err := NewWriter().Apply(context.Background(), path, edits); err != nil {
			t.Fatalf("tag %s: %v", ext, err)
		}
	}
	return path
}

func tagsOf(t *testing.T, path string) model.Tags {
	t.Helper()
	fm, err := NewReader().Read(context.Background(), path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return fm.Tags
}

// TestReadKeepsEveryLabelAndCatalogNumber: Picard writes each label and catalog number of a
// release as a value of its own.
func TestReadKeepsEveryLabelAndCatalogNumber(t *testing.T) {
	t.Parallel()
	for _, ext := range []string{".mp3", ".flac", ".m4a"} {
		tags := tagsOf(t, editionFile(t, ext, []TagEdit{
			{Key: "LABEL", Values: []string{"Harvest", "Capitol"}}, {Key: "CATALOGNUMBER", Values: []string{"SHVL 804", "SMAS-11163"}},
		}))
		if tags.Label != "Harvest; Capitol" || tags.CatalogNumber != "SHVL 804; SMAS-11163" {
			t.Errorf("%s: label %q, catalog number %q, want both of each in order", ext, tags.Label, tags.CatalogNumber)
		}
		PromoteBookFields(&tags)
		if tags.Publisher != "Harvest" {
			t.Errorf("%s: a book's publisher = %q, want the first label", ext, tags.Publisher)
		}
	}
}

// TestReadTakesTheFinestOriginalDate: Picard's ORIGINALYEAR is read as another ORIGINALDATE, in
// an MP3 ahead of the full date.
func TestReadTakesTheFinestOriginalDate(t *testing.T) {
	t.Parallel()
	mp3 := filepath.Join(t.TempDir(), "picard.mp3")
	if err := os.WriteFile(mp3, id3v24([][2]string{
		{"TDRC", "2011-09-26"}, {"TXXX", "originalyear\x001973"}, {"TDOR", "1973-03-01"},
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	both := []TagEdit{{Key: "DATE", Values: []string{"2011-09-26"}}, {Key: "ORIGINALDATE", Values: []string{"1973", "1973-03-01"}}}
	for name, path := range map[string]string{"mp3": mp3, "flac": editionFile(t, ".flac", both), "m4a": editionFile(t, ".m4a", both)} {
		if tags := tagsOf(t, path); tags.OriginalDate != "1973-03-01" || tags.Year != 2011 {
			t.Errorf("%s: original date %q, year %d, want 1973-03-01 beside 2011", name, tags.OriginalDate, tags.Year)
		}
	}
	// With no other date a file goes on giving its year from it.
	for _, ext := range []string{".mp3", ".flac", ".m4a"} {
		if tags := tagsOf(t, editionFile(t, ext, []TagEdit{{Key: "ORIGINALDATE", Values: []string{"1973-03"}}})); tags.OriginalDate != "1973-03" || tags.Year != 1973 {
			t.Errorf("%s: original date %q, year %d, want 1973-03 and 1973", ext, tags.OriginalDate, tags.Year)
		}
	}
}

// TestPartialDatesMatchTheTagLibrary holds the model's reading of a date, which an edit is
// checked by, to the tag library's.
func TestPartialDatesMatchTheTagLibrary(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"", "1973", "1973-03", "1973-03-01", "1973-13", "1973-02-31", "0000", "73", "1973-3-1", "1973-03-01T00:00:00", "abcd"} {
		if got, want := model.ValidPartialDate(v), tag.ValidPartialDate(v); got != want {
			t.Errorf("ValidPartialDate(%q) = %v, the tag library says %v", v, got, want)
		}
	}
}

// TestAnEditionListSavedAsItStandsLeavesTheFile: a list compares as a list, and one edited goes
// in as a value each with nothing reported lost.
func TestAnEditionListSavedAsItStandsLeavesTheFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, ext := range []string{".mp3", ".flac", ".m4a"} {
		path := editionFile(t, ext, []TagEdit{
			{Key: "LABEL", Values: []string{"Harvest", "Capitol"}}, {Key: "CATALOGNUMBER", Values: []string{"SHVL 804"}},
			{Key: "ORIGINALDATE", Values: []string{"1973-03-01"}},
		})
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		res, err := NewWriter().Apply(ctx, path, []TagEdit{
			{Key: "LABEL", Values: []string{"Harvest", "Capitol"}}, {Key: "CATALOGNUMBER", Values: []string{"SHVL 804"}},
			{Key: "ORIGINALDATE", Values: []string{"1973-03-01"}},
		})
		if err != nil || res.Changed {
			t.Errorf("%s: saved as it stands: %+v, %v, want nothing written", ext, res, err)
		}
		if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
			t.Errorf("%s: the file was rewritten", ext)
		}
		res, err = NewWriter().Apply(ctx, path, []TagEdit{{Key: "LABEL", Values: []string{"Harvest", "EMI"}}, {Key: "CATALOGNUMBER", Values: []string{"A 1", "B 2"}}})
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(res.Warnings, func(w model.TagWriteWarning) bool { return w.Unrepresented }) {
			t.Errorf("%s: two labels reported lost: %+v", ext, res.Warnings)
		}
		want := model.FileEdition{Label: "Harvest; EMI", CatalogNumber: "A 1; B 2", OriginalDate: "1973-03-01"}
		if res.Edition == nil || *res.Edition != want {
			t.Errorf("%s: the write leaves the file stating %+v, want %+v", ext, res.Edition, want)
		}
		// One of the two alone takes the other out.
		if _, err := NewWriter().Apply(ctx, path, []TagEdit{{Key: "LABEL", Values: []string{"Harvest"}}}); err != nil {
			t.Fatal(err)
		}
		if tags := tagsOf(t, path); tags.Label != "Harvest" {
			t.Errorf("%s: label = %q, want Harvest alone", ext, tags.Label)
		}
	}
}

// TestAnOriginalYearIsKeptByAnUnchangedSave: the value shown is the full date, so saving it
// leaves the year Picard wrote beside it.
func TestAnOriginalYearIsKeptByAnUnchangedSave(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "picard.mp3")
	data := id3v24([][2]string{{"TXXX", "originalyear\x001973"}, {"TDOR", "1973-03-01"}})
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := NewWriter().Apply(context.Background(), path, []TagEdit{{Key: "ORIGINALDATE", Values: []string{"1973-03-01"}}})
	if err != nil || res.Changed {
		t.Fatalf("apply = %+v, %v, want nothing written", res, err)
	}
	// Edited, both go: the old year would read on beside the new date.
	if _, err := NewWriter().Apply(context.Background(), path, []TagEdit{{Key: "ORIGINALDATE", Values: []string{"1972-05"}}}); err != nil {
		t.Fatal(err)
	}
	if tags := tagsOf(t, path); tags.OriginalDate != "1972-05" || tags.Year != 1972 {
		t.Errorf("original date %q, year %d after the edit, want 1972-05 and 1972", tags.OriginalDate, tags.Year)
	}
}

// TestAYearClearTakesTheReleaseDate: Mp3tag writes a release time beside the year, and the
// reader takes the year from it where DATE is gone.
func TestAYearClearTakesTheReleaseDate(t *testing.T) {
	t.Parallel()
	for name, keys := range map[string][]string{"track": TrackFieldClearKeys("year"), "book": BookFieldClearKeys("year")} {
		path := editionFile(t, ".mp3", []TagEdit{{Key: "DATE", Values: []string{"2011"}}, {Key: "RELEASEDATE", Values: []string{"2011-09-26"}}})
		edits := []TagEdit{{Key: "DATE"}}
		for _, k := range keys {
			edits = append(edits, TagEdit{Key: k})
		}
		if _, err := NewWriter().Apply(context.Background(), path, edits); err != nil {
			t.Fatal(err)
		}
		if tags := tagsOf(t, path); tags.Year != 0 {
			t.Errorf("%s: the cleared year reads back as %d", name, tags.Year)
		}
	}
}

// landedCtx is canceled from the moment the file at path is not the one it was.
type landedCtx struct {
	context.Context
	path string
	was  os.FileInfo
}

func (c landedCtx) Err() error {
	if is, err := os.Stat(c.path); err == nil && (is.Size() != c.was.Size() || !is.ModTime().Equal(c.was.ModTime())) {
		return context.Canceled
	}
	return nil
}

// TestAWriteCanceledAsItLandsSaysWhatTheFileStates: the catalog records the file as written, so the
// next scan passes it over, and has to hear what it says now.
func TestAWriteCanceledAsItLandsSaysWhatTheFileStates(t *testing.T) {
	t.Parallel()
	path := editionFile(t, ".flac", []TagEdit{{Key: "LABEL", Values: []string{"Harvest"}}, {Key: "MUSICBRAINZ_ALBUMID", Values: []string{"6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03"}}})
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	was, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	res, err := NewWriter().Apply(landedCtx{context.Background(), path, was}, path, []TagEdit{{Key: "LABEL"}, {Key: "MUSICBRAINZ_ALBUMID"}})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !res.Changed || res.Edition == nil || res.Edition.Label != "" || res.ReleaseIDs == nil || *res.ReleaseIDs != (model.ReleaseIDs{}) {
		t.Errorf("result = %+v, edition %+v, ids %+v, want the file as it was left", res, res.Edition, res.ReleaseIDs)
	}
}

// TestReadsTheDateAsTaggersWriteIt: a file gives its date to the day where any value under the first
// key to hold one does, and its year from the same.
func TestReadsTheDateAsTaggersWriteIt(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		tags     [][]string
		want     string
		unstated bool
	}{
		"a rip's day":                {[][]string{{"DATE", "2019-03-08"}}, "2019-03-08", false},
		"yt-dlp's upload date":       {[][]string{{"DATE", "20190308"}}, "2019-03-08", false},
		"an iTunes purchase":         {[][]string{{"DATE", "2005-09-27T07:00:00Z"}}, "2005-09-27", false},
		"beets' year and day":        {[][]string{{"DATE", "2011", "2011-09-26"}}, "2011-09-26", false},
		"the year before a release":  {[][]string{{"DATE", "2011"}, {"RELEASEDATE", "2019-03-08"}}, "2011", false},
		"the release date alone":     {[][]string{{"RELEASEDATE", "2019-03-08"}, {"ORIGINALDATE", "1973"}}, "2019-03-08", false},
		"a remaster's own date":      {[][]string{{"DATE", "2011-09-26"}, {"ORIGINALDATE", "1973-03-01"}}, "2011-09-26", false},
		"the original date alone":    {[][]string{{"ORIGINALDATE", "1973", "1973-03-01"}}, "1973-03-01", true},
		"a date nobody can read":     {[][]string{{"DATE", "unknown"}, {"ORIGINALDATE", "1973"}}, "1973", true},
		"a run of digits is no date": {[][]string{{"DATE", "1552003200"}}, "", false},
	} {
		for _, ext := range []string{".flac", ".m4a"} {
			edits := make([]TagEdit, len(c.tags))
			for i, kv := range c.tags {
				edits[i] = TagEdit{Key: kv[0], Values: kv[1:]}
			}
			tags := tagsOf(t, editionFile(t, ext, edits))
			if tags.Date != c.want || tags.Year != model.DateYear(c.want) || tags.YearUnstated != c.unstated {
				t.Errorf("%s in a %s: dated %q, year %d, unstated %v, want %q and %v", name, ext, tags.Date, tags.Year, tags.YearUnstated, c.want, c.unstated)
			}
		}
	}
}

// TestAYearFromTheOriginalDateIsNotStated: the original date stands in for a year no tag gives,
// which the scan has to know from one that does.
func TestAYearFromTheOriginalDateIsNotStated(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		edits []TagEdit
		want  bool
	}{
		"the original date alone": {[]TagEdit{{Key: "ORIGINALDATE", Values: []string{"1973"}}}, true},
		"beside a date":           {[]TagEdit{{Key: "ORIGINALDATE", Values: []string{"1973"}}, {Key: "DATE", Values: []string{"1973"}}}, false},
		"beside a release date":   {[]TagEdit{{Key: "ORIGINALDATE", Values: []string{"1973"}}, {Key: "RELEASEDATE", Values: []string{"2011"}}}, false},
		"no date":                 {nil, false},
	} {
		path := editionFile(t, ".flac", append([]TagEdit{{Key: "TITLE", Values: []string{"Time"}}}, c.edits...))
		tags := tagsOf(t, path)
		derived, d := DisplayFallbacks(&tags, filepath.Dir(path), path, false)
		for _, f := range []string{"year", "date"} {
			if got := slices.Contains(derived, f); got != c.want || d != nil {
				t.Errorf("%s: %s among the fields not stated: %v (diagnostic %v), want %v and none", name, f, got, d, c.want)
			}
		}
	}
}

// TestAFillAndADropReadAListAsAScanDoes: a tagger can save two labels as one text, which holds the
// two all the same.
func TestAFillAndADropReadAListAsAScanDoes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, ext := range []string{".mp3", ".flac", ".m4a"} {
		for _, c := range []struct {
			has  []string
			edit TagEdit
			want []string
			set  bool
		}{
			{[]string{"Harvest; Capitol"}, TagEdit{Drop: []string{"Harvest", "Capitol"}}, nil, false},
			{[]string{"Harvest; EMI"}, TagEdit{Drop: []string{"harvest"}}, []string{"EMI"}, true},
			{[]string{"Harvest; EMI"}, TagEdit{Drop: []string{"Capitol"}}, []string{"Harvest; EMI"}, false},
			{nil, TagEdit{Values: []string{"Capitol"}, Fill: true}, []string{"Capitol"}, true},
			{[]string{"Own"}, TagEdit{Values: []string{"Capitol"}, Fill: true}, []string{"Own"}, false},
			{[]string{"Harvest"}, TagEdit{Values: []string{"Capitol"}, Fill: true, Drop: []string{"Harvest"}}, []string{"Capitol"}, true},
			{[]string{"Harvest", "Own"}, TagEdit{Values: []string{"Capitol"}, Fill: true, Drop: []string{"Harvest"}}, []string{"Own"}, true},
		} {
			var tags []TagEdit
			if c.has != nil {
				tags = []TagEdit{{Key: "LABEL", Values: c.has}}
			}
			path := editionFile(t, ext, tags)
			c.edit.Key = "LABEL"
			res, err := NewWriter().Apply(ctx, path, []TagEdit{c.edit})
			if err != nil {
				t.Fatal(err)
			}
			doc, err := waxlabel.ParseFile(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := doc.Get(tag.Label); !slices.Equal(got, c.want) || slices.Contains(res.Set, "LABEL") != c.set {
				t.Errorf("%s: %q after %+v is %q with %q set, want %q and set %v", ext, c.has, c.edit, got, res.Set, c.want, c.set)
			}
		}
	}
}
