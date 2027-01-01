package tests

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
)

// datedItem catalogs one file dated date, a value of DATE each, and returns its library, path and pid.
func datedItem(t *testing.T, ctx context.Context, name string, date ...string) (*waxbin.Library, string, model.PID) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, name)
	switch filepath.Ext(name) {
	case ".flac":
		writeFile(t, path, testaudio.EncodeAs(t, "flac", "", 44100, testaudio.ReferenceSignal(44100, time.Second)))
	case ".mp3":
		data := id3v24(testaudio.DefaultAudio())
		if strings.HasPrefix(name, "v23") {
			data = testaudio.BuildMP3("x", "x", "x", 1)
		}
		writeFile(t, path, data)
	default:
		writeFile(t, path, testaudio.Fixture(t, "sample.m4a"))
	}
	tags := [][]string{{"TITLE", "Song"}, {"ARTIST", "Alpha"}, {"ALBUMARTIST", "Alpha"}, {"ALBUM", "One"}}
	if len(date) > 0 {
		tags = append(tags, append([]string{"DATE"}, date...))
	}
	tagFile(t, ctx, path, tags)
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("catalog holds %d items (err %v), want one", len(items), err)
	}
	return lib, path, items[0].PID
}

func getItem(t *testing.T, ctx context.Context, lib *waxbin.Library, pid model.PID) *model.ItemView {
	t.Helper()
	v, err := lib.Get(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

var writeBack = waxbin.EditOptions{Lock: model.LockUnchanged, WriteBack: true}

// TestAnApprovalTakenBackPutsTheDateBack: a rip that names its release's day, or a download the day
// it was uploaded, is approved to a match, which gives the year or a date of its own, and the
// approval is taken back with the date the item had. The match's year alone leaves a file of that
// year as it is.
func TestAnApprovalTakenBackPutsTheDateBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, name := range []string{"v24.mp3", "v23.mp3", "song.flac", "song.m4a", "book.m4b"} {
		for _, held := range []string{"2019-03-08", "2019-03", "2019"} {
			if held == "2019-03" && name == "v23.mp3" {
				continue // ID3v2.3 holds a day or a year
			}
			t.Run(name+" "+held, func(t *testing.T) {
				t.Parallel()
				lib, path, pid := datedItem(t, ctx, name, held)
				was := getItem(t, ctx, lib, pid)
				if was.Date != held || was.Year != 2019 {
					t.Fatalf("the item is dated %q, year %d, want %q and 2019", was.Date, was.Year, held)
				}
				edit := func(field, value string) {
					t.Helper()
					if err := lib.EditFields(ctx, pid, map[string]string{field: value}, writeBack); err != nil {
						t.Fatalf("%s = %s: %v", field, value, err)
					}
				}
				want := func(what, date string, year int) {
					t.Helper()
					if got := rawTag(t, ctx, path, "RECORDINGDATE"); !slices.Equal(got, []string{date}) {
						t.Errorf("%s: the file is dated %q, want %q", what, got, date)
					}
					if v := getItem(t, ctx, lib, pid); v.Date != date || v.Year != year {
						t.Errorf("%s: the item is dated %q, year %d, want %q and %d", what, v.Date, v.Year, date, year)
					}
					if owed := owedOn(t, ctx, lib, pid); len(owed) != 0 {
						t.Errorf("%s: the file owes %v", what, owed)
					}
				}
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				edit("year", "2019")
				if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
					t.Errorf("the year the file has already rewrote it (err %v)", err)
				}
				want("approved to its own year", held, 2019)
				for _, match := range []struct {
					field, value string
					year         int
				}{{"year", "2021", 2021}, {"date", "2021-05-02", 2021}, {"date", "2019-11-30", 2019}} {
					edit(match.field, match.value)
					want("approved to "+match.value, match.value, match.year)
					edit("date", was.Date)
					want("taken back from "+match.value, held, 2019)
				}
				if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
					t.Fatal(err)
				}
				want("read again", held, 2019)
			})
		}
	}
}

// TestAYearWriteFillsInTheDayTheCatalogHas: a date edited in the catalog alone, and then the form
// that shows its year saved with write-back. A file of another year takes the day too, or the next
// read of it would cut the catalog's date.
func TestAYearWriteFillsInTheDayTheCatalogHas(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct{ name, held, want string }{
		{"song.flac", "2021", "2019-03-08"},
		{"song.flac", "2019-11-30", "2019-11-30"},
		{"book.m4b", "2021", "2019-03-08"},
	} {
		lib, path, pid := datedItem(t, ctx, c.name, c.held)
		if err := lib.EditFields(ctx, pid, map[string]string{"date": "2019-03-08"}, waxbin.EditOptions{}); err != nil {
			t.Fatal(err)
		}
		if owed := owedOn(t, ctx, lib, pid); !slices.Equal(owed, []string{"date"}) {
			t.Errorf("%s dated %s: the file owes %v, want the date", c.name, c.held, owed)
		}
		if err := lib.EditFields(ctx, pid, map[string]string{"year": "2019"}, writeBack); err != nil {
			t.Fatal(err)
		}
		if got := rawTag(t, ctx, path, "RECORDINGDATE"); !slices.Equal(got, []string{c.want}) {
			t.Errorf("%s dated %s: the file says %q, want %q", c.name, c.held, got, c.want)
		}
		var still []string
		if c.want != "2019-03-08" {
			still = []string{"date"}
		}
		if owed := owedOn(t, ctx, lib, pid); !slices.Equal(owed, still) {
			t.Errorf("%s dated %s: the file owes %v after the write, want %v", c.name, c.held, owed, still)
		}
	}
}

// TestADateWrittenPaysForItsYear: a year edited in the catalog alone is owed until the date that says
// it lands in the file, and so is one that a clear leaves nothing of.
func TestADateWrittenPaysForItsYear(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct{ first, value, then, with string }{
		{"year", "2021", "date", "2021-05-02"},
		{"date", "2021-05-02", "year", ""},
	} {
		lib, _, pid := datedItem(t, ctx, "song.flac", "2019-03-08")
		if err := lib.EditFields(ctx, pid, map[string]string{c.first: c.value}, waxbin.EditOptions{}); err != nil {
			t.Fatal(err)
		}
		if owed := owedOn(t, ctx, lib, pid); !slices.Equal(owed, []string{c.first}) {
			t.Errorf("%s = %s: the file owes %v", c.first, c.value, owed)
		}
		if err := lib.EditFields(ctx, pid, map[string]string{c.then: c.with}, writeBack); err != nil {
			t.Fatal(err)
		}
		if owed := owedOn(t, ctx, lib, pid); len(owed) != 0 {
			t.Errorf("%s = %s, then %s = %q written: the file owes %v", c.first, c.value, c.then, c.with, owed)
		}
	}
}

// TestAYearGivenBackFindsTheFilesDay: an approval made in the catalog alone is taken back by typing the
// year. The file has said the day all along, so the item has it again and owes nothing. One the approval
// was written to says it no more, and is given it back.
func TestAYearGivenBackFindsTheFilesDay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, name := range []string{"song.flac", "book.m4b"} {
		for _, approval := range []map[string]string{{"year": "2021"}, {"date": "2021-05-02"}, {"date": "2019-11-30"}} {
			for _, back := range []waxbin.EditOptions{{}, writeBack} {
				what := fmt.Sprintf("%s, %v, taken back with write-back %v", name, approval, back.WriteBack)
				lib, path, pid := datedItem(t, ctx, name, "2019-03-08")
				if err := lib.EditFields(ctx, pid, approval, waxbin.EditOptions{}); err != nil {
					t.Fatal(err)
				}
				if err := lib.EditFields(ctx, pid, map[string]string{"year": "2019"}, back); err != nil {
					t.Fatal(err)
				}
				want, owes := "2019-03-08", []string(nil)
				if approval["date"] == "2019-11-30" { // a day of that year, which the year leaves
					want, owes = "2019-11-30", []string{"date"}
				}
				if v := getItem(t, ctx, lib, pid); v.Date != want {
					t.Errorf("%s: the item is dated %q, want %q", what, v.Date, want)
				}
				if owed := owedOn(t, ctx, lib, pid); !slices.Equal(owed, owes) {
					t.Errorf("%s: the file owes %v, want %v", what, owed, owes)
				}
				if got := rawTag(t, ctx, path, "RECORDINGDATE"); !slices.Equal(got, []string{"2019-03-08"}) {
					t.Errorf("%s: the file is dated %q", what, got)
				}
			}
		}
		lib, path, pid := datedItem(t, ctx, name, "2019-03-08")
		if err := lib.EditFields(ctx, pid, map[string]string{"year": "2021"}, writeBack); err != nil {
			t.Fatal(err)
		}
		if err := lib.EditFields(ctx, pid, map[string]string{"year": "2019"}, waxbin.EditOptions{}); err != nil {
			t.Fatal(err)
		}
		if v, owed := getItem(t, ctx, lib, pid), owedOn(t, ctx, lib, pid); v.Date != "2019-03-08" || !slices.Equal(owed, []string{"year"}) {
			t.Errorf("%s written over: dated %q and owing %v, want its day again and the year", name, v.Date, owed)
		}
		if err := lib.EditFields(ctx, pid, map[string]string{"year": "2019"}, writeBack); err != nil {
			t.Fatal(err)
		}
		if got, owed := rawTag(t, ctx, path, "RECORDINGDATE"), owedOn(t, ctx, lib, pid); !slices.Equal(got, []string{"2019-03-08"}) || len(owed) != 0 {
			t.Errorf("%s written over and back: the file is dated %q and owes %v", name, got, owed)
		}
	}
}

// TestAYearGivenBackFindsADayWrittenOrShared: the same where another program or an enrichment pass put
// the day in the file, and on the tracks of a rip, whose sheet says the day and whose file the year.
func TestAYearGivenBackFindsADayWrittenOrShared(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	there := func(lib *waxbin.Library, pid model.PID, what, date string) {
		t.Helper()
		if v := getItem(t, ctx, lib, pid); v.Date != date {
			t.Fatalf("%s: dated %q, want %q; the test's premise is gone", what, v.Date, date)
		}
		for _, year := range []string{"1990", date[:4]} {
			if err := lib.EditFields(ctx, pid, map[string]string{"year": year}, waxbin.EditOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		if v, owed := getItem(t, ctx, lib, pid), owedOn(t, ctx, lib, pid); v.Date != date || len(owed) != 0 {
			t.Errorf("%s: its year given back, dated %q and owing %v, want %q and nothing", what, v.Date, owed, date)
		}
	}

	lib, path, pid := datedItem(t, ctx, "song.flac", "2019-03-08")
	tagFile(t, ctx, path, [][]string{{"DATE", "2020-06-01"}})
	scanLib(t, ctx, lib)
	there(lib, pid, "a file retagged since", "2020-06-01")

	root := t.TempDir()
	path = filepath.Join(root, "book.m4b")
	writeFile(t, path, testaudio.Fixture(t, "sample.m4a"))
	tagFile(t, ctx, path, [][]string{{"TITLE", "The Hobbit"}, {"ALBUM", "The Hobbit"}, {"ALBUMARTIST", "J.R.R. Tolkien"}})
	books := &enrich.Mock{ProviderName: "audible", Caps: enrich.CapBookMeta,
		EnrichFunc: func(context.Context, enrich.Request) (*enrich.Candidate, error) {
			return &enrich.Candidate{Fields: map[string]string{"year": "1937-09-21"}}, nil
		}}
	shelf, err := openSeeded(t, ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), WriteEnrichmentTags: true,
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}}, EnrichmentProviders: []enrich.Provider{books}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = shelf.Close() })
	scanLib(t, ctx, shelf)
	if _, err := shelf.Enrich(ctx, waxbin.EnrichOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := rawTag(t, ctx, path, "RECORDINGDATE"); !slices.Equal(got, []string{"1937-09-21"}) {
		t.Fatalf("the pass dated the file %q; the test's premise is gone", got)
	}
	there(shelf, itemPIDByTitle(t, ctx, shelf, "The Hobbit"), "a book the pass wrote", "1937-09-21")

	root = t.TempDir()
	rip := filepath.Join(root, "Rip", "album.flac")
	writeFile(t, rip, testaudio.EncodeAs(t, "flac", "", 44100, testaudio.ReferenceSignal(44100, 4*time.Second)))
	tagFile(t, ctx, rip, [][]string{{"ALBUM", "Rip"}, {"ARTIST", "Alpha"}, {"DATE", "1997"}})
	writeFile(t, filepath.Join(root, "Rip", "album.cue"), []byte("PERFORMER \"Alpha\"\nTITLE \"Rip\"\nREM DATE 1997-05-21\nFILE \"album.flac\" WAVE\n"+
		"  TRACK 01 AUDIO\n    TITLE \"One\"\n    INDEX 01 00:00:00\n  TRACK 02 AUDIO\n    TITLE \"Two\"\n    INDEX 01 00:02:00\n"))
	lib = openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	there(lib, itemPIDByTitle(t, ctx, lib, "Two"), "a rip's track", "1997-05-21")
	writeFile(t, filepath.Join(root, "Rip", "album.cue"), []byte("FILE \"album.flac\" WAVE\n  TRACK 01 AUDIO\n    INDEX 01 99:99:99\n"))
	scanLib(t, ctx, lib)
	there(lib, itemPIDByTitle(t, ctx, lib, "Two"), "a rip's track, its sheet unreadable since", "1997-05-21")
}

// TestAYearGivenBackFindsTheLastDayOfIt: the day comes back that a person gave the file in that year, and
// not the one they corrected. What another program does to the file since ends what is remembered of it.
func TestAYearGivenBackFindsTheLastDayOfIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, path, pid := datedItem(t, ctx, "song.flac", "2019-03-08")
	for i, step := range []struct{ field, value, want string }{
		{"date", "2019-05-01", "2019-05-01"},
		{"year", "2021", "2021"},
		{"date", "2021-05-02", "2021-05-02"},
		{"year", "2019", "2019-05-01"},
		{"year", "2021", "2021"},
		{"", "2022-06-01", "2022-06-01"}, // by another program
		{"year", "2019", "2019"},
	} {
		if step.field == "" {
			tagFile(t, ctx, path, [][]string{{"DATE", step.value}})
			scanLib(t, ctx, lib)
		} else if err := lib.EditFields(ctx, pid, map[string]string{step.field: step.value}, writeBack); err != nil {
			t.Fatal(err)
		}
		if v, got := getItem(t, ctx, lib, pid), rawTag(t, ctx, path, "RECORDINGDATE"); v.Date != step.want || !slices.Equal(got, []string{step.want}) {
			t.Errorf("step %d, %s = %s: the item is dated %q and the file %q, want %q", i, step.field, step.value, v.Date, got, step.want)
		}
	}
}

// TestAnUnchangedYearKeepsADateLock: a batch forces the year over a selection. An item locked to the
// day of that year goes on being locked to it.
func TestAnUnchangedYearKeepsADateLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, name := range []string{"song.flac", "book.m4b"} {
		lib, path, pid := datedItem(t, ctx, name, "2019-03-08")
		if err := lib.Lock(ctx, pid, waxbin.LockOptions{}, "date"); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.EditManyFields(ctx, []model.PID{pid}, map[string]string{"year": "2019"}, waxbin.EditOptions{Force: model.ForceAll}); err != nil {
			t.Fatal(err)
		}
		tagFile(t, ctx, path, [][]string{{"DATE", "2019-05-01"}})
		scanLib(t, ctx, lib)
		if v := getItem(t, ctx, lib, pid); v.Date != "2019-03-08" {
			t.Errorf("%s: retagged, the item is dated %q, want the day it is locked to", name, v.Date)
		}
	}
}

// TestADownloadDatedWithoutHyphensHasItsDay: yt-dlp gives ffmpeg a video's upload date as
// "20190308", which goes into the tags as it is. A form saved as the catalog shows it leaves that.
func TestADownloadDatedWithoutHyphensHasItsDay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, name := range []string{"v24.mp3", "song.flac", "song.m4a"} {
		lib, path, pid := datedItem(t, ctx, name, "20190308")
		v := getItem(t, ctx, lib, pid)
		if v.Year != 2019 || v.Date != "2019-03-08" {
			t.Fatalf("%s: the item is dated %q, year %d, want 2019-03-08 and 2019", name, v.Date, v.Year)
		}
		for field, value := range map[string]string{"year": "2019", "date": v.Date} {
			if err := lib.EditFields(ctx, pid, map[string]string{field: value}, writeBack); err != nil {
				t.Fatal(err)
			}
		}
		if got := rawTag(t, ctx, path, "RECORDINGDATE"); !slices.Equal(got, []string{"20190308"}) {
			t.Errorf("%s: the file is dated %q, want it left as yt-dlp wrote it", name, got)
		}
	}
}

// TestAReleaseDateTagSaysTheDay: a podcast's file gives its year in the one tag and the day it came out in
// the other, where iTunes looks for it. The two are read as one date, and an edit of it leaves none of
// the other to read.
func TestAReleaseDateTagSaysTheDay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, name := range []string{"v24.mp3", "song.flac", "book.m4b"} {
		lib, path, pid := datedItem(t, ctx, name, "2019")
		tagFile(t, ctx, path, [][]string{{"RELEASEDATE", "2019-03-08T06:00:00"}})
		scanLib(t, ctx, lib)
		for _, c := range []struct{ field, value, date, tag, release string }{
			{"year", "2019", "2019-03-08", "2019", "2019-03-08T06:00:00"},
			{"date", "2019-03-08", "2019-03-08", "2019", "2019-03-08T06:00:00"},
			{"date", "2019", "2019", "2019", ""},
			{"date", "2019-03-08", "2019-03-08", "2019-03-08", ""},
		} {
			if err := lib.EditFields(ctx, pid, map[string]string{c.field: c.value}, writeBack); err != nil {
				t.Fatal(err)
			}
			if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
				t.Fatal(err)
			}
			got, release := rawTag(t, ctx, path, "RECORDINGDATE"), strings.Join(rawTag(t, ctx, path, "RELEASEDATE"), "")
			if v := getItem(t, ctx, lib, pid); v.Date != c.date || !slices.Equal(got, []string{c.tag}) || release != c.release {
				t.Errorf("%s, %s = %s: the item is dated %q and the file %q with a release date %q, want %q, %q and %q", name, c.field, c.value,
					v.Date, got, release, c.date, c.tag, c.release)
			}
		}
	}
}

// TestADateTheEditRefuses: what no file could give back, and a year that is not the date's.
func TestADateTheEditRefuses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, path, pid := datedItem(t, ctx, "song.flac", "2019-03-08")
	for _, c := range []struct {
		edits map[string]string
		says  string
	}{
		{map[string]string{"year": "2019-03-08"}, "date"},
		{map[string]string{"year": "20190"}, "year"},
		{map[string]string{"date": "2019-02-30"}, "2019-03-08"},
		{map[string]string{"date": "March 2019"}, "2019-03-08"},
		{map[string]string{"date": "2019-03-08", "year": "2021"}, "2021"},
	} {
		err := lib.EditFields(ctx, pid, c.edits, writeBack)
		if !waxerr.Is(err, waxerr.CodeInvalid) || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%v: err = %v, want CodeInvalid saying %q", c.edits, err, c.says)
		}
	}
	if err := lib.EditFields(ctx, pid, map[string]string{"date": "2020-01-02", "year": "2020"}, writeBack); err != nil {
		t.Errorf("a date beside its own year: %v", err)
	}
	if got := rawTag(t, ctx, path, "RECORDINGDATE"); !slices.Equal(got, []string{"2020-01-02"}) {
		t.Errorf("the file is dated %q, want 2020-01-02", got)
	}
}

// TestAClearedDateLeavesNone: a year of 0 is none, as a form shows one, and the file is left with no
// date rather than a zero. Mp3tag writes a release time beside the year.
func TestAClearedDateLeavesNone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, name := range []string{"v24.mp3", "book.m4b"} {
		for _, clearing := range []map[string]string{{"year": "0"}, {"year": "0000"}, {"year": ""}, {"date": ""}} {
			lib, path, pid := datedItem(t, ctx, name, "2019")
			tagFile(t, ctx, path, [][]string{{"RELEASEDATE", "2019-03-08"}})
			if err := lib.EditFields(ctx, pid, clearing, writeBack); err != nil {
				t.Fatal(err)
			}
			if a, b := rawTag(t, ctx, path, "RECORDINGDATE"), rawTag(t, ctx, path, "RELEASEDATE"); len(a)+len(b) != 0 {
				t.Errorf("%s, %v: the file is dated %q, released %q, want neither", name, clearing, a, b)
			}
			if v := getItem(t, ctx, lib, pid); v.Date != "" || v.Year != 0 {
				t.Errorf("%s, %v: the item is dated %q, year %d", name, clearing, v.Date, v.Year)
			}
		}
	}
}

// TestADayTheFileCannotHoldIsReported: an ID3v2.3 tag, which Mp3tag writes, holds a day or a year
// and no month alone. The write says so, once, and a locked edit is not owed again at each scan.
func TestADayTheFileCannotHoldIsReported(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, path, pid := datedItem(t, ctx, "v23.mp3", "2021")
	err := lib.EditFields(ctx, pid, map[string]string{"date": "2019-03"}, waxbin.EditOptions{Lock: model.LockOn, WriteBack: true})
	var wb *waxbin.WriteBackError
	if !errors.As(err, &wb) || len(wb.Failures) != 1 || !wb.Failures[0].Lost || wb.Failures[0].Key != "RECORDINGDATE" {
		t.Fatalf("err = %v (%+v), want one lost date", err, wb)
	}
	if got := rawTag(t, ctx, path, "RECORDINGDATE"); !slices.Equal(got, []string{"2019"}) {
		t.Errorf("the file is dated %q, want the year it can hold", got)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatal(err)
	}
	if v := getItem(t, ctx, lib, pid); v.Date != "2019-03" {
		t.Errorf("the locked date reads %q after a scan, want 2019-03", v.Date)
	}
	if owed := owedOn(t, ctx, lib, pid); len(owed) != 0 {
		t.Errorf("the file owes %v, which it cannot hold", owed)
	}
}

// datedParts catalogs a book of a part for each day, uploaded on it.
func datedParts(t *testing.T, ctx context.Context, days ...string) (lib *waxbin.Library, parts []string, pid model.PID) {
	t.Helper()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	for i, day := range days {
		path := filepath.Join(root, "Book", fmt.Sprintf("0%d.mp3", i+1))
		writeFile(t, path, id3v24(testaudio.AudioWithSeed(byte(i+1))))
		tags := [][]string{{"TITLE", "Chapter"}, {"ALBUM", "Book"}, {"ALBUMARTIST", "Author"}, {"NARRATOR", "Reader"}, {"TRACKNUMBER", fmt.Sprint(i + 1)}}
		if day != "" {
			tags = append(tags, []string{"DATE", day})
		}
		tagFile(t, ctx, path, tags)
		parts = append(parts, path)
	}
	lib = openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	return lib, parts, model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM playable_item WHERE kind = 'book'"))
}

// wantDays checks that each file is dated its own day still, that none is owed another, by a forced
// scan either, and that the item is dated the first's.
func wantDays(t *testing.T, ctx context.Context, lib *waxbin.Library, pid model.PID, files, days []string, what string) {
	t.Helper()
	for _, when := range []string{"", ", read again"} {
		if when != "" {
			if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
				t.Fatal(err)
			}
		}
		for i, p := range files {
			var want []string
			if days[i] != "" {
				want = days[i : i+1]
			}
			if got := rawTag(t, ctx, p, "RECORDINGDATE"); !slices.Equal(got, want) {
				t.Errorf("%s%s: file %d is dated %q, want %q", what, when, i+1, got, want)
			}
		}
		if owed := owedOn(t, ctx, lib, pid); len(owed) != 0 {
			t.Errorf("%s%s: the files owe %v", what, when, owed)
		}
		if v := getItem(t, ctx, lib, pid); v.Date != days[0] {
			t.Errorf("%s%s: the item is dated %q, want its first file's %q", what, when, v.Date, days[0])
		}
	}
}

// TestAFormSavedLeavesThePartsTheirOwnDays: the chapters of a book uploaded on different days, one of
// them past a new year. The date or the year the book has already, saved again with the rest of a form,
// is no word against any of them, locked or not.
func TestAFormSavedLeavesThePartsTheirOwnDays(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, days := range [][]string{{"2019-03-08", "2019-03-15"}, {"2019-12-20", "2020-01-03"}, {"", "2020-01-03"}} {
		for _, form := range []map[string]string{{"date": days[0]}, {"year": days[0][:min(4, len(days[0]))]}} {
			for _, opts := range []waxbin.EditOptions{writeBack, {Lock: model.LockOn}, {Lock: model.LockOn, WriteBack: true}} {
				lib, parts, pid := datedParts(t, ctx, days...)
				if err := lib.EditFields(ctx, pid, form, opts); err != nil {
					t.Fatal(err)
				}
				wantDays(t, ctx, lib, pid, parts, days, fmt.Sprintf("%v, saved %v, lock %v, write-back %v", days, form, opts.Lock, opts.WriteBack))
			}
		}
	}
}

// TestAnApprovalTakenBackGivesEachFileItsOwnDay: a book of such chapters is approved to a match and the
// approval taken back, by the date the book had or by its year. Each chapter has its own day again,
// whether the approval was written to them or not.
func TestAnApprovalTakenBackGivesEachFileItsOwnDay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, days := range [][]string{{"2019-03-08", "2019-03-15"}, {"2019-12-20", "2020-01-03"}, {"", "2020-01-03"}} {
		for _, approval := range []map[string]string{{"year": "2021"}, {"date": "2021-05-02"}, {"date": "2019-11-30"}} {
			for _, back := range []map[string]string{{"date": days[0]}, {"year": days[0][:min(4, len(days[0]))]}} {
				if back["year"] == "2019" && approval["date"] == "2019-11-30" {
					continue // a day of that year, which the year leaves
				}
				for _, written := range []waxbin.EditOptions{{}, writeBack} {
					what := fmt.Sprintf("%v, approved to %v with write-back %v, taken back by %v", days, approval, written.WriteBack, back)
					lib, parts, pid := datedParts(t, ctx, days...)
					if err := lib.EditFields(ctx, pid, approval, written); err != nil {
						t.Fatal(err)
					}
					if owed := owedOn(t, ctx, lib, pid); written.WriteBack == (len(owed) > 0) {
						t.Errorf("%s: approved, the parts owe %v", what, owed)
					}
					if err := lib.EditFields(ctx, pid, back, writeBack); err != nil {
						t.Fatal(err)
					}
					wantDays(t, ctx, lib, pid, parts, days, what)
				}
			}
		}
	}

}

// TestAnApprovalTakenBackGivesACopyItsOwnDay: a song's copy from another release has a day of its own. It
// has that again once an approval is taken back, though the copy was out of reach, on a drive that was
// away, when the approval was written or when it was taken back. Saved with the rest of the song after
// that, the date goes on the copy as the rest does.
func TestAnApprovalTakenBackGivesACopyItsOwnDay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	days := []string{"2019-03-08", "2019-05-01"}
	audio := testaudio.EncodeAs(t, "flac", "", 44100, testaudio.ReferenceSignal(44100, time.Second))
	for _, away := range []string{"never", "at the approval", "on the way back"} {
		root := t.TempDir()
		var copies []string
		for i, day := range days {
			copies = append(copies, filepath.Join(root, fmt.Sprint(i), "song.flac"))
			writeFile(t, copies[i], audio)
			tagFile(t, ctx, copies[i], [][]string{{"TITLE", "Song"}, {"ARTIST", "Alpha"}, {"ALBUM", "One"}, {"DATE", day}})
		}
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
		scanLib(t, ctx, lib)
		pid := itemPIDByTitle(t, ctx, lib, "Song")
		write := func(date string, reached bool) {
			t.Helper()
			if !reached {
				if err := os.Rename(copies[1], copies[1]+".away"); err != nil {
					t.Fatal(err)
				}
			}
			if err := lib.EditFields(ctx, pid, map[string]string{"date": date}, writeBack); (err == nil) != reached {
				t.Fatalf("%s: the write of %s ended in %v", away, date, err)
			}
			if !reached {
				if err := os.Rename(copies[1]+".away", copies[1]); err != nil {
					t.Fatal(err)
				}
			}
			if owed := owedOn(t, ctx, lib, pid); (len(owed) == 0) != reached {
				t.Errorf("%s: %s written, the files owe %v", away, date, owed)
			}
		}
		write("2021-05-02", away != "at the approval")
		write(days[0], away != "on the way back")
		if away == "on the way back" {
			write(days[0], true)
		}
		wantDays(t, ctx, lib, pid, copies, days, "away "+away)
		write(days[0], true)
		wantDays(t, ctx, lib, pid, copies, []string{days[0], days[0]}, "saved again")
	}
}

// TestAClearedDateIsSetOnEveryPart: discs ripped under different years. Cleared off the book, none is
// remembered, so the year of the first set again goes on them all.
func TestAClearedDateIsSetOnEveryPart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, field := range []string{"year", "date"} {
		lib, parts, pid := datedParts(t, ctx, "2003", "2004")
		for _, value := range []string{"", "2003"} {
			if err := lib.EditFields(ctx, pid, map[string]string{field: value}, writeBack); err != nil {
				t.Fatal(err)
			}
			wantDays(t, ctx, lib, pid, parts, []string{value, value}, fmt.Sprintf("%s = %q", field, value))
		}
	}
}

// TestALockedYearLetsTheFileSayTheDay: an approval locks the year it gave. Picard then gives the file
// the release's day, which the lock has nothing against, and another year, which it has.
func TestALockedYearLetsTheFileSayTheDay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		field, value, retag, want string
		owes                      []string
	}{
		{"year", "2019", "2019-05-01", "2019-05-01", nil},
		{"year", "2019", "2020-05-01", "2019-03-08", []string{"year"}},
		{"date", "2019-03-08", "2019-05-01", "2019-03-08", []string{"date"}},
	} {
		for _, name := range []string{"song.flac", "book.m4b"} {
			lib, path, pid := datedItem(t, ctx, name, "2019-03-08")
			if err := lib.EditFields(ctx, pid, map[string]string{c.field: c.value}, waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
				t.Fatal(err)
			}
			tagFile(t, ctx, path, [][]string{{"DATE", c.retag}})
			scanLib(t, ctx, lib)
			if v := getItem(t, ctx, lib, pid); v.Date != c.want {
				t.Errorf("%s, %s locked: retagged %s it is dated %q, want %q", name, c.field, c.retag, v.Date, c.want)
			}
			if owed := owedOn(t, ctx, lib, pid); !slices.Equal(owed, c.owes) {
				t.Errorf("%s, %s locked: retagged %s the file owes %v, want %v", name, c.field, c.retag, owed, c.owes)
			}
		}
	}
}

// TestADateHeldOverALockedYear: a year locked by an approval holds no day. The date locked beside it does,
// and so does one forced over the lock, whatever a later read of the file finds.
func TestADateHeldOverALockedYear(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, name := range []string{"song.flac", "book.m4b"} {
		for _, want := range []string{"2019-03-08", "2019-05-01"} {
			lib, path, pid := datedItem(t, ctx, name, "2019-03-08")
			if err := lib.EditFields(ctx, pid, map[string]string{"year": "2019"}, waxbin.EditOptions{Lock: model.LockOn}); err != nil {
				t.Fatal(err)
			}
			if want == "2019-03-08" {
				if err := lib.Lock(ctx, pid, waxbin.LockOptions{}, "date"); err != nil {
					t.Fatal(err)
				}
			} else if _, err := lib.EditManyFields(ctx, []model.PID{pid}, map[string]string{"date": want}, waxbin.EditOptions{Force: model.ForceAll}); err != nil {
				t.Fatal(err)
			}
			tagFile(t, ctx, path, [][]string{{"DATE", "2019-07-04"}})
			scanLib(t, ctx, lib)
			if v := getItem(t, ctx, lib, pid); v.Date != want {
				t.Errorf("%s: retagged, the item is dated %q, want the %s it is locked to", name, v.Date, want)
			}
		}
	}
}

// TestADateGoneIsOwedByNoPart: a date edited in the catalog alone, whose year alone is locked, goes at the
// next read of the book's first part. No other part is left owing it.
func TestADateGoneIsOwedByNoPart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, days := range [][]string{{"2019-03-08", "2019-03-15"}, {"2019-03-08", ""}} {
		lib, parts, pid := datedParts(t, ctx, days...)
		if err := lib.EditFields(ctx, pid, map[string]string{"date": "2019-11-30"}, waxbin.EditOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := lib.Lock(ctx, pid, waxbin.LockOptions{}, "year"); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
			t.Fatal(err)
		}
		wantDays(t, ctx, lib, pid, parts, days, fmt.Sprintf("%v", days))
	}
}

// TestADateIsAskedForAsItIsShown: the date field sorts a year's songs by day and finds them by month,
// and a song nobody knows the first release of is placed by its own day among the originals.
func TestADateIsAskedForAsItIsShown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	for i, s := range []struct{ title, date, original string }{
		{"May", "2019-05-01", ""}, {"March", "2019-03-08", ""}, {"Year", "2019", ""}, {"Remaster", "2019-04-01", "1973-03-01"}, {"None", "", ""},
	} {
		path := filepath.Join(root, s.title, "song.mp3")
		writeFile(t, path, id3v24(testaudio.AudioWithSeed(byte(i+1))))
		tags := [][]string{{"TITLE", s.title}, {"ARTIST", "Alpha"}, {"ALBUM", s.title}}
		for key, v := range map[string]string{"DATE": s.date, "ORIGINALDATE": s.original} {
			if v != "" {
				tags = append(tags, []string{key, v})
			}
		}
		tagFile(t, ctx, path, tags)
	}
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	titles := func(q query.Query) []string {
		t.Helper()
		items, err := lib.Query(ctx, q, "")
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, len(items))
		for i, v := range items {
			out[i] = v.Title
		}
		return out
	}
	items := func() *query.Builder { return query.New(query.EntityItems) }
	for _, c := range []struct {
		what string
		q    query.Query
		want []string
	}{
		{"by date", items().WherePresence("date", query.OpIsPresent).OrderBy("date", false).Build(), []string{"Year", "March", "Remaster", "May"}},
		{"in March", items().Where("date", query.OpStartsWith, "2019-03").Build(), []string{"March"}},
		{"undated", items().WherePresence("date", query.OpIsMissing).Build(), []string{"None"}},
		{"before 1980", items().Where("date", query.OpBefore, "1980").Build(), []string{}},
		{"first out before 1980", items().Where("original_date", query.OpBefore, "1980").Build(), []string{"Remaster"}},
		{"after a year given as a number", items().Where("date", query.OpGt, 2030).Build(), []string{}},
		{"before a year given as a number", items().Where("date", query.OpLt, 2030).OrderBy("date", false).Build(), []string{"Year", "March", "Remaster", "May"}},
		{"by original date", items().WherePresence("original_date", query.OpIsPresent).OrderBy("original_date", false).Build(), []string{"Remaster", "Year", "March", "May"}},
	} {
		if got := titles(c.q); !slices.Equal(got, c.want) {
			t.Errorf("%s = %q, want %q", c.what, got, c.want)
		}
	}
}

// TestTheWriterLeavesAFileOfTheYear: the year edit leaves whatever date falls in the year, and takes
// the day it is given to any other file.
func TestTheWriterLeavesAFileOfTheYear(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct{ held, want string }{
		{"2019-11-30", "2019-11-30"}, {"2019", "2019"}, {"2019-03-08T07:00:00Z", "2019-03-08T07:00:00Z"}, {"2021-01-01", "2019-03-08"}, {"", "2019-03-08"},
	} {
		path := filepath.Join(t.TempDir(), "song.mp3")
		writeFile(t, path, id3v24(testaudio.DefaultAudio()))
		if c.held != "" {
			tagFile(t, ctx, path, [][]string{{"DATE", c.held}})
		}
		if _, err := meta.NewWriter().Apply(ctx, path, []meta.TagEdit{meta.YearEdit(2019, "2019-03-08")}); err != nil {
			t.Fatal(err)
		}
		if got := rawTag(t, ctx, path, "RECORDINGDATE"); !slices.Equal(got, []string{c.want}) {
			t.Errorf("a file dated %q reads %q after a year of 2019, want %q", c.held, got, c.want)
		}
	}
}

// TestAYearClearedInTheCatalogAloneStaysOwed: the file says its date still, which a scan of it finds.
func TestAYearClearedInTheCatalogAloneStaysOwed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, name := range []string{"song.flac", "book.m4b"} {
		for _, field := range []string{"year", "date"} {
			lib, _, pid := datedItem(t, ctx, name, "2019-03-08")
			if err := lib.EditFields(ctx, pid, map[string]string{field: ""}, waxbin.EditOptions{Lock: model.LockOn}); err != nil {
				t.Fatal(err)
			}
			if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
				t.Fatal(err)
			}
			if v, owed := getItem(t, ctx, lib, pid), owedOn(t, ctx, lib, pid); v.Date != "" || !slices.Equal(owed, []string{field}) {
				t.Errorf("%s: %s cleared, dated %q and owing %v, want no date and the %s", name, field, v.Date, owed, field)
			}
		}
	}
}

// TestALockedYearTheOriginalDateGivesIsNotOwed: Picard gives a release nobody dated its original date
// alone, which the year is read from. The approval of that year writes nothing into such a file, nor
// can a clear take it off, so no scan of it finds the year owing.
func TestALockedYearTheOriginalDateGivesIsNotOwed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, name := range []string{"song.flac", "book.m4b"} {
		for _, edit := range []map[string]string{{"year": "1973"}, {"date": "1973-03-01"}, {"year": ""}, {"date": ""}} {
			lib, path, pid := datedItem(t, ctx, name)
			tagFile(t, ctx, path, [][]string{{"ORIGINALDATE", "1973-03-01"}})
			scanLib(t, ctx, lib)
			if err := lib.EditFields(ctx, pid, edit, waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
				t.Fatal(err)
			}
			if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
				t.Fatal(err)
			}
			if got := rawTag(t, ctx, path, "RECORDINGDATE"); len(got) != 0 {
				t.Errorf("%s, %v: the file was dated %q", name, edit, got)
			}
			if owed := owedOn(t, ctx, lib, pid); len(owed) != 0 {
				t.Errorf("%s, %v: the file owes %v, which no write gives it", name, edit, owed)
			}
		}
	}
}
