package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testcancel"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
)

// TestDiagnosticsListNamesTheSetter: `diagnostics list` filters owed rows by who set the
// value, prints the setter and the item in JSON and the setter in text, and refuses a
// source outside the vocabulary.
func TestDiagnosticsListNamesTheSetter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, root, pid := creditCLIFixture(t)
	lib := openCLILib(t, ctx, db, root, false)
	if err := lib.EditField(ctx, pid, "genre", "Jazz", waxbin.EditOptions{}); err != nil {
		t.Fatalf("user edit: %v", err)
	}
	if err := lib.EditField(ctx, pid, "year", "1999",
		waxbin.EditOptions{Source: model.SourceEnrichment, Provider: "musicbrainz"}); err != nil {
		t.Fatalf("enrichment edit: %v", err)
	}
	if err := lib.EditField(ctx, pid, "title", "Song (Live)", waxbin.EditOptions{Source: model.SourceNormalize}); err != nil {
		t.Fatalf("normalize edit: %v", err)
	}
	if err := lib.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	out, err := runCLIJSON(t, db, root, "diagnostics", "list", "--code", "tag_write_owed", "--exclude-source", "normalize")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var env struct {
		Data []struct {
			ItemPID  string `json:"itemPid"`
			TagKey   string `json:"tagKey"`
			Source   string `json:"source"`
			Provider string `json:"provider"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	got := map[string]string{}
	for _, r := range env.Data {
		if r.ItemPID != string(pid) {
			t.Errorf("%s item = %q, want %s", r.TagKey, r.ItemPID, pid)
		}
		got[r.TagKey] = r.Source + "/" + r.Provider
	}
	if len(got) != 2 || got["genre"] != "user/" || got["year"] != "enrichment/musicbrainz" {
		t.Errorf("rows excluding normalize = %v, want genre by the user and year by musicbrainz", got)
	}

	text, err := runCLIText(t, db, root, "diagnostics", "list", "--source", "normalize")
	if err != nil {
		t.Fatalf("list text: %v", err)
	}
	if !strings.Contains(text, "[title]") || !strings.Contains(text, "set by normalize") || strings.Contains(text, "[genre]") {
		t.Errorf("text for normalize = %q, want the title row naming its setter alone", text)
	}

	if _, err := runCLIText(t, db, root, "diagnostics", "summary", "--source", "robot"); err == nil ||
		!strings.Contains(err.Error(), "unknown provenance source") {
		t.Errorf("summary --source robot = %v, want the vocabulary refusal", err)
	}
}

// TestDiagnosticsSayAndPayWhatIsOwed: a row says in JSON and in text what paying it does to the file, and
// `diagnostics pay` does it, saying what it paid, and that nothing is owed after.
func TestDiagnosticsSayAndPayWhatIsOwed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, root, pid := creditCLIFixture(t)
	const given, other = "75757575-7575-4575-8575-757575757575", "76767676-7676-4676-8676-767676767676"
	lib := openCLILib(t, ctx, db, root, false)
	it, err := lib.Get(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []struct {
		id        string
		writeBack bool
	}{{given, true}, {"", false}, {other, false}} {
		if _, err := lib.EditEntity(ctx, model.MergeAlbum, it.AlbumPID, map[string]string{"mbid": e.id}, waxbin.EntityEditOptions{WriteBack: e.writeBack}); err != nil {
			t.Fatal(err)
		}
	}
	if err := lib.EditField(ctx, pid, "genre", "Jazz", waxbin.EditOptions{Lock: model.LockOn}); err != nil {
		t.Fatal(err)
	}
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}
	type row struct {
		TagKey   string   `json:"tagKey"`
		Writes   bool     `json:"writes"`
		Strip    []string `json:"strip"`
		StripAll bool     `json:"stripAll"`
	}
	out, err := runCLIJSON(t, db, root, "diagnostics", "list", "--code", "tag_write_owed")
	if err != nil {
		t.Fatal(err)
	}
	var env struct{ Data []row }
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatal(err)
	}
	want := []row{{TagKey: "album.mbid", Writes: true, Strip: []string{given}}, {TagKey: "genre", Writes: true}}
	if !reflect.DeepEqual(env.Data, want) {
		t.Errorf("rows = %+v, want %+v", env.Data, want)
	}
	text, err := runCLIText(t, db, root, "diagnostics", "list")
	if err != nil || !strings.Contains(text, "(to write, to take off "+given+")") || !strings.Contains(text, "(to write)") {
		t.Errorf("text = %q (%v), want what each row does", text, err)
	}
	if text, err = runCLIText(t, db, root, "diagnostics", "pay", string(pid)); err != nil || !strings.Contains(text, "paid album.mbid, genre") {
		t.Errorf("pay = %q (%v), want both paid", text, err)
	}
	if text, err = runCLIText(t, db, root, "diagnostics", "pay", string(pid)); err != nil || !strings.Contains(text, "nothing owed") {
		t.Errorf("pay again = %q (%v), want nothing owed", text, err)
	}
}

// TestDiagnosticsPayCutShortSaysWhatItPaid: a cancel lands once the first of two songs is written.
func TestDiagnosticsPayCutShortSaysWhatItPaid(t *testing.T) {
	t.Parallel()
	for _, asJSON := range []bool{false, true} {
		t.Run(strconv.FormatBool(asJSON), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			for i, name := range []string{"one", "two"} {
				writeAsset(t, filepath.Join(root, name+".mp3"), testaudio.BuildMP3WithAudio(name, "Artist", "Album", i+1, testaudio.AudioWithSeed(byte(i+1))))
			}
			lib := openCLILib(t, ctx, db, root, false)
			if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
				t.Fatal(err)
			}
			items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
			if err != nil || len(items) != 2 {
				t.Fatalf("%d items (%v), want two", len(items), err)
			}
			args := []string{"--db", db, "--root", root + ":managed:waxbin-native"}
			if asJSON {
				args = append(args, "--json")
			}
			args = append(args, "diagnostics", "pay")
			for _, it := range items {
				if err := lib.EditField(ctx, it.PID, "genre", "Jazz", waxbin.EditOptions{}); err != nil {
					t.Fatal(err)
				}
				args = append(args, string(it.PID))
			}
			if err := lib.Close(); err != nil {
				t.Fatal(err)
			}
			cmd := newRootCmd(&globals{})
			var stdout bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(args)
			err = cmd.ExecuteContext(testcancel.OnceWritten(t, items[0].DisplayPath))
			if !waxerr.Is(err, waxerr.CodeCanceled) {
				t.Errorf("err = %v, want the cancel", err)
			}
			want := items[0].DisplayPath + ": paid genre"
			if asJSON {
				want = `"paid": [`
			}
			if got := stdout.String(); strings.Count(got, want) != 1 || asJSON && !strings.Contains(got, `"error"`) {
				t.Errorf("stdout = %q, want what was paid by then", got)
			}
		})
	}
}
