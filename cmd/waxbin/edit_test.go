package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

func TestParseSetFlags(t *testing.T) {
	t.Parallel()
	t.Run("trims whitespace around the equals sign", func(t *testing.T) {
		edits, err := parseSetFlags([]string{"title = My Song", " artist=The Band "})
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if edits["title"] != "My Song" {
			t.Errorf("title = %q, want %q", edits["title"], "My Song")
		}
		if edits["artist"] != "The Band" {
			t.Errorf("artist = %q, want %q", edits["artist"], "The Band")
		}
	})

	t.Run("keeps interior whitespace and empty values", func(t *testing.T) {
		edits, err := parseSetFlags([]string{"album=A B C", "genre="})
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if edits["album"] != "A B C" {
			t.Errorf("album = %q, want %q", edits["album"], "A B C")
		}
		if v, ok := edits["genre"]; !ok || v != "" {
			t.Errorf("genre = %q (present %v), want empty clear", v, ok)
		}
	})

	t.Run("rejects bad and duplicate flags", func(t *testing.T) {
		for _, bad := range [][]string{
			nil,                    // none
			{"noequals"},           // missing '='
			{"=value"},             // empty field
			{"title=a", "title=b"}, // duplicate
		} {
			if _, err := parseSetFlags(bad); err == nil {
				t.Errorf("parseSetFlags(%q): want error, got nil", bad)
			}
		}
	})
}

func TestParseArtistIDs(t *testing.T) {
	t.Parallel()
	const id = "c3c3c3c3-c3c3-c3c3-c3c3-c3c3c3c3c3c3"
	got, err := parseArtistIDs([]string{"Gamma=" + id, "E=MC2 = " + id})
	if err != nil || len(got) != 2 || got["Gamma"] != id || got["E=MC2"] != id {
		t.Errorf("ids = %v (err %v), want both, the name with an = in it whole", got, err)
	}
	for _, bad := range [][]string{{"Gamma"}, {"=" + id}, {"Gamma=x"}, {"Gamma=" + id, "Gamma=" + id}} {
		if _, err := parseArtistIDs(bad); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("%q: err = %v, want it refused", bad, err)
		}
	}
}

func TestLoadBatchEdits(t *testing.T) {
	t.Parallel()
	doc := `[
		{"itemPid": "i1", "fields": {"title": "Opener", "track_no": "1"}},
		{"itemPid": "i2", "fields": {"title": "Closer"}},
		{"itemPid": "i3", "album": {"on": "a1"}},
		{"itemPid": "i4", "fields": {"album": "Upload"}, "album": {"off": true}},
		{"itemPid": "i5", "artistIds": {"Gamma": "c3c3c3c3-c3c3-c3c3-c3c3-c3c3c3c3c3c3"}}
	]`

	t.Run("reads a file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "batch.json")
		if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}
		edits, err := loadBatchEdits(&cobra.Command{}, path)
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if len(edits) != 5 || edits[4].ArtistIDs["Gamma"] == "" || edits[0].ItemPID != "i1" || edits[0].Fields["track_no"] != "1" ||
			edits[1].Fields["title"] != "Closer" || edits[1].Album.Named() ||
			edits[2].Album != (model.AlbumTarget{On: "a1"}) || edits[3].Album != (model.AlbumTarget{Off: true}) {
			t.Fatalf("edits = %+v", edits)
		}
	})

	t.Run("reads stdin via dash", func(t *testing.T) {
		cmd := &cobra.Command{}
		cmd.SetIn(strings.NewReader(doc))
		edits, err := loadBatchEdits(cmd, "-")
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if len(edits) != 5 {
			t.Fatalf("edits = %+v", edits)
		}
	})

	t.Run("rejects malformed documents", func(t *testing.T) {
		for name, bad := range map[string]string{
			"empty array": `[]`,
			"no pid":      `[{"fields": {"title": "x"}}]`,
			"no fields":   `[{"itemPid": "i1"}]`,
			"no album":    `[{"itemPid": "i1", "album": {}}]`,
			"not json":    `{`,
			// The engine refuses a repeated item unconditionally, so the loader
			// refuses it too instead of letting a dry-run preview both entries.
			"duplicate pid": `[{"itemPid": "i1", "fields": {"title": "a"}},
				{"itemPid": "i1", "fields": {"title": "b"}}]`,
		} {
			cmd := &cobra.Command{}
			cmd.SetIn(strings.NewReader(bad))
			if _, err := loadBatchEdits(cmd, "-"); err == nil {
				t.Errorf("%s: want error, got nil", name)
			}
		}
	})
}

// TestEditPutsATrackOnAnAlbum: --on-album files a track on the album it names, with fields or
// without, --off-album takes it off, and an entry of --batch does either, on a catalog the command
// opens itself and on one a server holds.
func TestEditPutsATrackOnAnAlbum(t *testing.T) {
	t.Parallel()
	for _, served := range []bool{false, true} {
		t.Run(fmt.Sprintf("served=%v", served), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			for i, name := range []string{"Album", "Upload"} {
				writeTestFile(t, filepath.Join(root, name, "1.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
					Title: name + " Song", Artist: "Alpha", AlbumArtist: "Alpha", Album: name, Track: 1, Audio: testaudio.AudioWithSeed(byte(40 + i))}))
			}
			lib := openCLILib(t, ctx, db, root, false)
			if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
				t.Fatal(err)
			}
			by := map[string]*model.ItemView{}
			items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
			if err != nil || len(items) != 2 {
				t.Fatalf("items = %d (err %v), want 2", len(items), err)
			}
			for _, it := range items {
				by[it.Album] = it
			}
			if err := lib.Close(); err != nil {
				t.Fatal(err)
			}
			if served {
				serveCatalog(t, waxbin.Options{DBPath: db})
			}
			album, song := string(by["Album"].AlbumPID), string(by["Upload"].PID)
			on := func() bool {
				t.Helper()
				lib := openCLILib(t, ctx, db, root, true)
				defer lib.Close()
				it, err := lib.Get(ctx, model.PID(song))
				if err != nil {
					t.Fatal(err)
				}
				return string(it.AlbumPID) == album
			}
			batch := func(entry string) string {
				path := filepath.Join(t.TempDir(), "batch.json")
				if err := os.WriteFile(path, []byte("["+entry+"]"), 0o644); err != nil {
					t.Fatal(err)
				}
				return path
			}
			for _, c := range []struct {
				args []string
				said string
				on   bool
			}{
				{[]string{"edit", song, "--on-album", album}, "put " + song + " on album " + album, true},
				{[]string{"edit", song, "--off-album"}, song + " is on album ", false},
				{[]string{"edit", song, "--off-album"}, song + " stays on album ", false},
				{[]string{"edit", song, "--set", "track_no=2", "--on-album", album, "--write-back"}, "track_no", true},
				{[]string{"edit", "--batch", batch(`{"itemPid": "` + song + `", "album": {"off": true}}`), "--yes"}, "edited 1 item(s)", false},
				{[]string{"edit", "--batch", batch(`{"itemPid": "` + song + `", "fields": {"comment": "x"}, "album": {"on": "` + album + `"}}`), "--yes"}, "edited 1 item(s)", true},
				{[]string{"edit", "--title", "Upload Song", "--off-album", "--yes"}, "edited 1 item(s)", false},
			} {
				text, err := runLibraryCmd(t, db, false, c.args...)
				if err != nil || !strings.Contains(text, c.said) {
					t.Fatalf("%v printed %q (err %v), want %q in it", c.args, text, err, c.said)
				}
				if got := on(); got != c.on {
					t.Fatalf("after %v the song is on the album %v, want %v", c.args, got, c.on)
				}
			}
			for _, args := range [][]string{
				{"edit", song, "--on-album", album, "--off-album"},
				{"edit", "--batch", batch(`{"itemPid": "` + song + `", "fields": {"comment": "x"}}`), "--off-album", "--yes"},
				{"edit", song},
			} {
				if _, err := runLibraryCmd(t, db, false, args...); err == nil {
					t.Errorf("%v was taken, want it refused", args)
				}
			}
		})
	}
}

// TestACanceledBatchOntoAnAlbumIsReported: a batch that put tracks on albums and was canceled while it
// wrote their files has been applied, so its result is printed though nothing more can be read.
func TestACanceledBatchOntoAnAlbumIsReported(t *testing.T) {
	t.Parallel()
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	var stdout, stderr strings.Builder
	cmd := &cobra.Command{Use: "edit"}
	cmd.SetContext(gone)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	g := &globals{jsonOut: true, dbPath: filepath.Join(t.TempDir(), "none.db")}
	res := &waxbin.BatchEditResult{Edited: []model.PID{"i1"}}
	if err := printBatchEditResult(cmd, g, res, map[model.PID]model.AlbumTarget{"i1": {Off: true}}, true, context.Canceled); err != nil {
		t.Errorf("printing failed: %v", err)
	}
	if !strings.Contains(stdout.String(), `"i1"`) || !strings.Contains(stderr.String(), "could not be read") {
		t.Errorf("printed %q and %q, want the result and that the albums could not be read", stdout.String(), stderr.String())
	}
}

// noProvenance is a catalog whose provenance reads end with err.
type noProvenance struct{ err error }

func (p noProvenance) Provenance(context.Context, model.PID) ([]model.FieldProvenance, error) {
	return nil, p.err
}

// TestAnEditWhoseOutcomeCannotBeReadIsReported: a track was put on an album or taken off one, and the
// command was canceled before it read back where that is. It says that the edit went through.
func TestAnEditWhoseOutcomeCannotBeReadIsReported(t *testing.T) {
	t.Parallel()
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for _, target := range []model.AlbumTarget{{On: "a1"}, {Off: true}} {
		for _, json := range []bool{false, true} {
			for _, failure := range []error{nil, context.Canceled} {
				var stdout, stderr strings.Builder
				cmd := &cobra.Command{Use: "edit"}
				cmd.SetContext(gone)
				cmd.SetOut(&stdout)
				cmd.SetErr(&stderr)
				g := &globals{jsonOut: json, dbPath: filepath.Join(t.TempDir(), "none.db")}
				err := reportPlacedEdit(cmd, g, noProvenance{failure}, &model.ItemView{PID: "i1"}, waxbin.EditOptions{Album: target})
				if !errors.Is(err, failure) || err != nil && !strings.Contains(err.Error(), "the edit was applied") {
					t.Errorf("%+v, json %v: error %v, want %v saying the edit was applied", target, json, err, failure)
				}
				if !strings.Contains(stderr.String(), "the edit was applied") || strings.Contains(stdout.String(), "albumPid") ||
					err == nil && !strings.Contains(stdout.String(), "i1") {
					t.Errorf("%+v, json %v: printed %q and %q, want the item, and that its album could not be read", target, json, stdout.String(), stderr.String())
				}
			}
		}
	}
}

// TestEditOffAnAlbumSaysWhatIsLeft: taken off an album without write-back, a song whose file names the
// release goes back at its next read, which the command says, as it says how to take the id off. With
// write-back nothing is left to say. --json names the album the song is on, and the preview of a batch
// what an entry does to it.
func TestEditOffAnAlbumSaysWhatIsLeft(t *testing.T) {
	t.Parallel()
	const release = "71717171-7171-4171-8171-717171717171"
	for _, served := range []bool{false, true} {
		t.Run(fmt.Sprintf("served=%v", served), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			for i, name := range []string{"Album", "Upload"} {
				spec := testaudio.MP3Spec{Title: name + " Song", Artist: "Alpha", AlbumArtist: "Alpha", Album: name, Track: 1, Audio: testaudio.AudioWithSeed(byte(50 + i))}
				if i == 0 {
					spec.TXXX = []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: release}}
				}
				writeTestFile(t, filepath.Join(root, name, "1.mp3"), testaudio.BuildMP3FromSpec(spec))
			}
			lib := openCLILib(t, ctx, db, root, false)
			if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
				t.Fatal(err)
			}
			items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
			if err != nil || len(items) != 2 {
				t.Fatalf("items = %d (err %v), want 2", len(items), err)
			}
			by := map[string]*model.ItemView{}
			for _, it := range items {
				by[it.Album] = it
			}
			if err := lib.Close(); err != nil {
				t.Fatal(err)
			}
			if served {
				serveCatalog(t, waxbin.Options{DBPath: db})
			}
			album, own, song := string(by["Album"].AlbumPID), string(by["Album"].PID), string(by["Upload"].PID)
			batch := filepath.Join(t.TempDir(), "batch.json")
			write := func(entry string) {
				if err := os.WriteFile(batch, []byte("["+entry+"]"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			run := func(json bool, args ...string) string {
				t.Helper()
				cmd, said := newRootCmd(&globals{}), &strings.Builder{}
				cmd.SetOut(said)
				cmd.SetErr(said)
				cmd.SetArgs(append([]string{"--db", db, fmt.Sprintf("--json=%v", json)}, args...))
				if err := cmd.ExecuteContext(ctx); err != nil {
					t.Fatalf("%v: %v", args, err)
				}
				return said.String()
			}
			const warned = "names the release"
			run(false, "edit", song, "--on-album", album, "--write-back")
			if text := run(false, "edit", song, "--off-album"); !strings.Contains(text, warned) || !strings.Contains(text, "--off-album --write-back") {
				t.Errorf("off without write-back printed %q, want a warning that names the way", text)
			}
			if text := run(false, "edit", song, "--off-album", "--write-back"); strings.Contains(text, warned) {
				t.Errorf("off with write-back printed %q, want no warning", text)
			}
			run(false, "edit", song, "--on-album", album, "--write-back")
			write(`{"itemPid": "` + song + `", "album": {"off": true}}`)
			if text := run(false, "edit", "--batch", batch, "--dry-run"); !strings.Contains(text, song+" (off its album)") {
				t.Errorf("the preview printed %q, want what the entry does", text)
			}
			if text := run(false, "edit", "--batch", batch, "--yes"); !strings.Contains(text, warned) {
				t.Errorf("a batch without write-back printed %q, want the warning", text)
			}
			write(`{"itemPid": "` + song + `", "fields": {"comment": "x"}, "album": {"on": "` + album + `"}}`)
			if text := run(false, "edit", "--batch", batch, "--dry-run"); !strings.Contains(text, song+" (1 field(s), onto album "+album+")") {
				t.Errorf("the preview printed %q, want what the entry does", text)
			}
			if text := run(true, "edit", "--batch", batch, "--yes"); !strings.Contains(text, `"`+song+`": "`+album+`"`) {
				t.Errorf("the batch printed %q, want the album the song is on", text)
			}
			if text := run(true, "edit", song, "--off-album"); !strings.Contains(text, `"albumPid": "`) || strings.Contains(text, `"albumPid": "`+album) {
				t.Errorf("the edit printed %q, want the album the song is on now", text)
			}
			if text := run(false, "edit", own, "--off-album", "--write-back"); !strings.Contains(text, own+" took album "+album+" off its release with it") {
				t.Errorf("an only song taken off printed %q, want that its album went along", text)
			}
			write(`{"itemPid": "` + song + `", "fields": {"comment": "x"}, "album": {"on": ""}}`)
			for _, args := range [][]string{{"edit", song, "--set", "comment=x", "--on-album", ""}, {"edit", song, "--on-album", " "}, {"edit", "--batch", batch, "--yes"}} {
				if _, err := runLibraryCmd(t, db, false, args...); err == nil {
					t.Errorf("%v was taken, want it refused", args)
				}
			}
		})
	}
}

// TestEditSetsADate: the date field takes the day, show prints it under the year where there is one,
// and setting that year again leaves it.
func TestEditSetsADate(t *testing.T) {
	t.Parallel()
	db, root, pid := creditCLIFixture(t)
	shown := func() (year int, date, text string) {
		t.Helper()
		out, err := runCLIJSON(t, db, root, "show", string(pid))
		var env struct {
			Data struct {
				Item struct {
					Year int    `json:"year"`
					Date string `json:"date"`
				} `json:"item"`
			} `json:"data"`
		}
		if err == nil {
			err = json.Unmarshal([]byte(out), &env)
		}
		if err != nil {
			t.Fatalf("show: %v\n%s", err, out)
		}
		cmd := newRootCmd(&globals{})
		var plain bytes.Buffer
		cmd.SetOut(&plain)
		cmd.SetArgs([]string{"--db", db, "--root", root + ":managed:waxbin-native", "show", string(pid)})
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatal(err)
		}
		return env.Data.Item.Year, env.Data.Item.Date, plain.String()
	}
	for _, c := range []struct {
		set, date string
		line      bool
	}{{"date=2019-03-08", "2019-03-08", true}, {"year=2019", "2019-03-08", true}, {"year=2021", "2021", false}} {
		if out, err := runCLIJSON(t, db, root, "edit", string(pid), "--set", c.set, "--force", "--write-back"); err != nil {
			t.Fatalf("%s: %v\n%s", c.set, err, out)
		}
		year, date, text := shown()
		if date != c.date || year != model.DateYear(c.date) || strings.Contains(text, "date:         "+c.date) != c.line {
			t.Errorf("after %s: year %d, date %q, want %q; printed\n%s", c.set, year, date, c.date, text)
		}
	}
	if _, err := runCLIJSON(t, db, root, "edit", string(pid), "--set", "year=2019-03-08", "--force"); err == nil || !strings.Contains(err.Error(), "field date") {
		t.Errorf("a day given as the year: err = %v, want it to name the date field", err)
	}
}

// TestForceNamesTheLocksItPasses: --force alone passes every lock, --force=services leaves one a person
// holds, and anything else is a malformed command line.
func TestForceNamesTheLocksItPasses(t *testing.T) {
	t.Parallel()
	db, root, pid := creditCLIFixture(t)
	set := func(title string, flags ...string) error {
		_, err := runCLIJSON(t, db, root, append([]string{"edit", string(pid), "--set", "title=" + title}, flags...)...)
		return err
	}
	if err := set("One"); err != nil {
		t.Fatal(err)
	}
	for _, flags := range [][]string{nil, {"--force=services"}, {"--force=false"}} {
		if err := set("Two", flags...); !waxerr.Is(err, waxerr.CodeLocked) || waxerr.ReasonOf(err) != model.ReasonUserLock {
			t.Errorf("%v over the lock of the edit before: %v, want it refused for a person's lock", flags, err)
		}
	}
	for _, flag := range []string{"--force", "--force=all", "--force=true"} {
		if err := set("Two", flag); err != nil {
			t.Errorf("%s: %v", flag, err)
		}
	}
	if err := set("Three", "--force=service"); err == nil || !strings.Contains(err.Error(), "want all or services") {
		t.Errorf("--force=service: %v, want it refused", err)
	}
}
