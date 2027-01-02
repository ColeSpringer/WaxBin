package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testcatalog"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/scan"
	"github.com/colespringer/waxbin/store/sqlite"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

// TestInboxImportForcesAKind: `inbox import --as book` imports a staged folder's plain
// files as books, each pinned with a kind lock as `import --as` pins one, and --as refuses
// a kind an import cannot force.
func TestInboxImportForcesAKind(t *testing.T) {
	t.Parallel()
	root, staging := t.TempDir(), t.TempDir()
	db := testcatalog.Seed(t, filepath.Join(t.TempDir(), "catalog.db"))
	src := filepath.Join(staging, "Persuasion", "01.mp3")
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Chapter 01", Artist: "Jane Austen",
		Album: "Persuasion", Track: 1, Audio: testaudio.AudioWithSeed(1)}), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLIJSON(t, db, root, "inbox", "import", staging, "--as", "episode"); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("--as episode = %v, want CodeInvalid", err)
	}
	out, err := runCLIJSON(t, db, root, "inbox", "import", staging, "--as", "book", "--apply")
	if err != nil {
		t.Fatalf("inbox import --as book: %v", err)
	}
	var env struct {
		Data struct {
			Imported int `json:"imported"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || env.Data.Imported != 1 {
		t.Fatalf("report %q (err %v), want one import", out, err)
	}
	ctx := context.Background()
	lib := openCLILib(t, ctx, db, root, true)
	defer lib.Close()
	books, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
	if err != nil || len(books) != 1 {
		t.Fatalf("books = %d (err %v), want the import", len(books), err)
	}
	rows, err := lib.Provenance(ctx, books[0].PID)
	if err != nil {
		t.Fatal(err)
	}
	locked := false
	for _, r := range rows {
		locked = locked || (r.Field == model.KindLockField && r.Locked)
	}
	if !locked {
		t.Errorf("provenance = %+v, want the forced kind locked", rows)
	}
}

// TestImportReportSaysWhatItPruned: an applied import says how many staging folders it
// emptied and removed, in both outputs.
func TestImportReportSaysWhatItPruned(t *testing.T) {
	t.Parallel()
	render := func(asJSON bool) string {
		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		if err := emitImportReport(cmd, &globals{jsonOut: asJSON}, "/staging", &inbox.Report{Imported: 2, DirsPruned: 1}); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	if out := render(false); !strings.Contains(out, "pruned 1 folder") {
		t.Errorf("report text lacks the pruned count:\n%s", out)
	}
	var env struct {
		Data struct {
			DirsPruned int `json:"dirsPruned"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(render(true)), &env); err != nil || env.Data.DirsPruned != 1 {
		t.Errorf("report json = %+v (err %v), want dirsPruned 1", env, err)
	}
}

// TestImportReportNamesWhatEachFileDid: an applied import names each file that joined, came
// back to or copied an item standing before it, and the JSON carries every file's verdict.
func TestImportReportNamesWhatEachFileDid(t *testing.T) {
	t.Parallel()
	rep := &inbox.Report{Imported: 8, Files: []inbox.FileOutcome{
		{Path: "/lib/a.mp3", ItemPID: "ITEMA", Verdict: scan.VerdictCreated},
		{Path: "/lib/b.mp3", ItemPID: "ITEMB", Verdict: scan.VerdictJoined},
		{Path: "/lib/c.mp3", ItemPID: "ITEMC", Verdict: scan.VerdictRevived, Relinked: true, Restores: "ITEMC"},
		{Path: "/lib/d.mp3", ItemPID: "ITEMD", Verdict: scan.VerdictCopy, AttachedAsCopy: true},
		{Path: "/lib/e.mp3", ItemPID: "ITEME", Verdict: scan.VerdictUnchanged, Restores: "ITEME"},
		{Path: "/lib/f.mp3", ItemPID: "ITEMF", Verdict: scan.VerdictRevived, AttachedAsCopy: true},
		{Path: "/lib/rip.flac", Verdict: scan.VerdictRevived},
		{Path: "/lib/rip2.flac", Verdict: scan.VerdictUpdated, Restores: "TRACK1"},
	}}
	render := func(asJSON bool) string {
		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		if err := emitImportReport(cmd, &globals{jsonOut: asJSON}, "/staging", rep); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	text := render(false)
	for _, want := range []string{"joined /lib/b.mp3: item ITEMB", "revived /lib/c.mp3: item ITEMC", "copy /lib/d.mp3: item ITEMD",
		"restored /lib/e.mp3: item ITEME", "revived /lib/f.mp3: item ITEMF", "revived /lib/rip.flac\n", "restored /lib/rip2.flac: item TRACK1"} {
		if !strings.Contains(text, want) {
			t.Errorf("report text lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "item \n") {
		t.Errorf("report text names an empty item:\n%s", text)
	}
	if strings.Contains(text, "/lib/a.mp3") {
		t.Errorf("report text names a file that made a new item:\n%s", text)
	}
	var env struct {
		Data struct {
			Files []struct {
				Path     string `json:"path"`
				Verdict  string `json:"verdict"`
				Relinked bool   `json:"relinked"`
				Restores string `json:"restores"`
			} `json:"files"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(render(true)), &env); err != nil || len(env.Data.Files) != 8 {
		t.Fatalf("report json = %+v (err %v)", env, err)
	}
	for i, want := range []string{"created", "joined", "revived", "copy", "unchanged", "revived"} {
		if got := env.Data.Files[i]; got.Verdict != want || got.Relinked != (i == 2) || (got.Restores != "") != (i == 2 || i == 4) {
			t.Errorf("file %d = %+v, want verdict %s", i, got, want)
		}
	}
}

// TestInboxHistoryListsWhatACrashedBatchLanded: an import dies with its file moved into the library.
// The next command that writes finishes it, `inbox history` shows its batch as crashed, and with
// --batch it lists the file, its item and where it was staged, as the import's own report would
// have. An import that ran to its end names no file there.
func TestInboxHistoryListsWhatACrashedBatchLanded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, staging := t.TempDir(), t.TempDir()
	db := testcatalog.Seed(t, filepath.Join(t.TempDir(), "catalog.db"))
	song := func(path string, seed byte) []byte {
		b := testaudio.BuildMP3WithAudio("Song "+string(rune('0'+seed)), "A", "R", int(seed), testaudio.AudioWithSeed(seed))
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return b
	}
	song(filepath.Join(staging, "1.mp3"), 1)
	if _, err := runCLIText(t, db, root, "inbox", "import", staging, "--apply"); err != nil {
		t.Fatal(err)
	}
	// Not seeded: the import above made the catalog.
	st, err := sqlite.Open(ctx, sqlite.OpenOptions{Path: db, Owner: "a server that dies"})
	if err != nil {
		t.Fatal(err)
	}
	libs, err := st.Libraries(ctx)
	if err != nil || len(libs) != 1 {
		t.Fatalf("libraries = %v (err %v)", libs, err)
	}
	src, dst := filepath.Join(staging, "2.mp3"), filepath.Join(root, "2.mp3")
	batch := &model.ImportBatch{Source: staging, LibraryID: libs[0].ID}
	if err := st.CreateImportBatch(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordImport(ctx, model.ImportPending{PID: model.NewPID(), BatchID: batch.ID, LibraryID: libs[0].ID, Src: []byte(src), Dst: []byte(dst),
		Essence: "sha256/x:00", Size: int64(len(song(dst, 2))), Detail: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLIText(t, db, root, "scan"); err != nil {
		t.Fatal(err)
	}

	out, err := runCLIJSON(t, db, root, "inbox", "history")
	if err != nil {
		t.Fatal(err)
	}
	var history struct {
		Data []struct{ PID, State string } `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &history); err != nil || len(history.Data) != 2 || history.Data[0].PID != string(batch.PID) ||
		history.Data[0].State != "crashed" || history.Data[1].State != "done" {
		t.Fatalf("history = %s (err %v), want a crashed batch after one that is done", out, err)
	}
	if out, err = runCLIJSON(t, db, root, "ls", "--title", "Song 2"); err != nil {
		t.Fatal(err)
	}
	var songs struct {
		Data []struct{ PID string } `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &songs); err != nil || len(songs.Data) != 1 {
		t.Fatalf("songs = %s (err %v), want the one the scan's open cataloged", out, err)
	}
	item := songs.Data[0].PID
	text, err := runCLIText(t, db, root, "inbox", "history", "--batch", string(batch.PID))
	if err != nil || !strings.Contains(text, "created") || !strings.Contains(text, item) || !strings.Contains(text, dst) || !strings.Contains(text, src) {
		t.Errorf("files of the crashed batch = %q (err %v), want %s on item %s, staged at %s", text, err, dst, item, src)
	}
	files := func(batch string) (out []struct{ Path, Src, ItemPID, FilePID, Verdict string }) {
		t.Helper()
		text, err := runCLIJSON(t, db, root, "inbox", "history", "--batch", batch)
		if err != nil {
			t.Fatal(err)
		}
		env := struct{ Data any }{&out}
		if err := json.Unmarshal([]byte(text), &env); err != nil || out == nil {
			t.Fatalf("files = %s (err %v), want a list", text, err)
		}
		return out
	}
	if got := files(history.Data[0].PID); len(got) != 1 || got[0].Path != dst || got[0].Src != src || got[0].ItemPID != item || got[0].FilePID == "" || got[0].Verdict != "created" {
		t.Errorf("files of the crashed batch = %+v, want the one that landed", got)
	}
	if got := files(history.Data[1].PID); len(got) != 0 {
		t.Errorf("files of the batch that ended = %+v, want none", got)
	}
	if text, err := runCLIText(t, db, root, "inbox", "history", "--batch", history.Data[1].PID); err != nil || !strings.Contains(text, "No files") {
		t.Errorf("files of the batch that ended = %q (err %v), want it said that there are none", text, err)
	}
	if _, err := runCLIText(t, db, root, "inbox", "history", "--batch", "01NOSUCHBATCH"); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("no such batch: err = %v, want CodeNotFound", err)
	}
}

// TestImportPlanNamesEachHold: a plan names each refusal's code beside its reason, the
// destination a quarantine would have taken, the standing book a part joins or is held from and
// the album a track joins, one left with no song as that. The JSON carries the code, destination,
// occupant, the item an import restores and that book.
func TestImportPlanNamesEachHold(t *testing.T) {
	t.Parallel()
	plan := &inbox.Plan{Source: "/staging", Actions: []inbox.Action{
		{Src: "/staging/a.mp3", Dst: "/lib/a.mp3", Outcome: inbox.OutcomeImport, Restores: "ITEMA", AlbumPID: "ALBUMA"},
		{Src: "/staging/b.mp3", Dst: "/lib/a.mp3", Outcome: inbox.OutcomeQuarantine, Code: inbox.HoldClaimed,
			Reason: "destination already claimed by another staged file", Occupant: &inbox.Occupant{Path: "/lib/a.mp3", StagedSrc: "/staging/a.mp3"}},
		{Src: "/staging/c.mp3", Outcome: inbox.OutcomeDuplicate, Code: inbox.HoldDuplicateCatalog, Reason: "audio already in the catalog",
			Occupant: &inbox.Occupant{Path: "/lib/c.mp3", FilePID: "FILEC", ItemPID: "ITEMC"}},
		{Src: "/staging/d.mp3", Outcome: inbox.OutcomeQuarantine, Code: inbox.HoldPlaceTaken, Reason: "its place is held by part /lib/Dune - 01.mp3",
			Occupant: &inbox.Occupant{Path: "/lib/Dune - 01.mp3", FilePID: "FILED", ItemPID: "BOOKD"}, BookPID: "BOOKD"},
		{Src: "/staging/e.mp3", Dst: "/lib/e.mp3", Outcome: inbox.OutcomeImport, AlbumPID: "ALBUME", AlbumTitle: "Jazz", AlbumArtist: "Queen", AlbumYear: 1978},
	}}
	render := func(asJSON bool) string {
		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		if err := emitImportPlan(cmd, &globals{jsonOut: asJSON}, plan); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	text := render(false)
	for _, want := range []string{
		"quarantine /staging/b.mp3 [claimed] (destination already claimed by another staged file)\n             -> /lib/a.mp3",
		"duplicate  /staging/c.mp3 [duplicate] (audio already in the catalog)",
		"restores item ITEMA\n             album ALBUMA, which has no song\n",
		"-> /lib/e.mp3\n             album ALBUME: Queen - Jazz (1978)\n",
		"quarantine /staging/d.mp3 [place-taken] (its place is held by part /lib/Dune - 01.mp3)\n             book BOOKD",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("plan text lacks %q:\n%s", want, text)
		}
	}
	var env struct {
		Data struct {
			Actions []struct {
				Dst      string          `json:"dst"`
				Code     string          `json:"code"`
				Restores string          `json:"restores"`
				Occupant *inbox.Occupant `json:"occupant"`
				BookPID  *string         `json:"bookPid"`
				AlbumPID *string         `json:"albumPid"`
			} `json:"actions"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(render(true)), &env); err != nil || len(env.Data.Actions) != 5 {
		t.Fatalf("plan json = %+v (err %v)", env, err)
	}
	if a := env.Data.Actions; a[0].Restores != "ITEMA" || a[1].Code != "claimed" || a[1].Dst != "/lib/a.mp3" ||
		a[1].Occupant == nil || a[1].Occupant.StagedSrc != "/staging/a.mp3" || a[2].Code != "duplicate" || a[2].Occupant == nil || a[2].Occupant.ItemPID != "ITEMC" ||
		a[0].BookPID != nil || a[3].BookPID == nil || *a[3].BookPID != "BOOKD" || a[3].Occupant == nil || a[3].Occupant.ItemPID != "BOOKD" ||
		a[0].AlbumPID == nil || *a[0].AlbumPID != "ALBUMA" || a[3].AlbumPID != nil {
		t.Errorf("plan json actions = %+v", a)
	}
}

// TestImportReportNamesItsHolds: an applied import names each file it did not bring in,
// with its code and reason, in both outputs, and the JSON the book a part was held from.
func TestImportReportNamesItsHolds(t *testing.T) {
	t.Parallel()
	rep := &inbox.Report{Duplicates: 1, Quarantined: 1, Holds: []inbox.Held{
		{Src: "/staging/a.mp3", Outcome: inbox.OutcomeDuplicate, Code: inbox.HoldLandedSince, Reason: "audio reached the catalog since the plan",
			Occupant: &inbox.Occupant{Path: "/lib/a.mp3", ItemPID: "ITEMA"}},
		{Src: "/staging/b.mp3", Dst: "/lib/b.mp3", Outcome: inbox.OutcomeQuarantine, Code: inbox.HoldExists, Reason: "destination already exists in the library",
			BookPID: "BOOKB"},
	}}
	render := func(asJSON bool) string {
		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		if err := emitImportReport(cmd, &globals{jsonOut: asJSON}, "/staging", rep); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	text := render(false)
	for _, want := range []string{
		"duplicate /staging/a.mp3 [landed-since] (audio reached the catalog since the plan)",
		"quarantine /staging/b.mp3 [exists] (destination already exists in the library)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("report text lacks %q:\n%s", want, text)
		}
	}
	var env struct {
		Data struct {
			Holds []inbox.Held `json:"holds"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(render(true)), &env); err != nil || len(env.Data.Holds) != 2 ||
		env.Data.Holds[0].Code != inbox.HoldLandedSince || env.Data.Holds[0].Occupant == nil || env.Data.Holds[1].Dst != "/lib/b.mp3" ||
		env.Data.Holds[0].BookPID != "" || env.Data.Holds[1].BookPID != "BOOKB" {
		t.Errorf("report json holds = %+v (err %v)", env.Data.Holds, err)
	}
}
