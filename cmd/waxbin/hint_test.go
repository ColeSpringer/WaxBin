package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/audit"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testcatalog"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/podcast"
	"github.com/colespringer/waxbin/port"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/scan"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

// pngBytes is a small picture.
func pngBytes(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// accepted checks that each command a hint names is one the CLI takes as written, each of its
// placeholders standing for a value and "..." for a command.
func accepted(t *testing.T, hint string) {
	t.Helper()
	named := regexp.MustCompile("`waxbin ([^`]*)`").FindAllStringSubmatch(hint, -1)
	if len(named) == 0 {
		t.Errorf("hint %q names no command", hint)
	}
	for _, m := range named {
		cmd, args, err := newRootCmd(&globals{}).Find(strings.Fields(strings.ReplaceAll(m[1], "...", "query")))
		if err == nil {
			err = cmd.ParseFlags(args)
		}
		if err == nil {
			err = cmd.ValidateArgs(cmd.Flags().Args())
		}
		if err == nil {
			err = cmd.ValidateRequiredFlags()
		}
		if err != nil || !cmd.Runnable() || cmd.HasSubCommands() {
			t.Errorf("the CLI does not take `waxbin %s` (%s): %v", m[1], cmd.CommandPath(), err)
		}
	}
}

// TestHintForNamesTheCommand: a refusal a command mends is followed by that command, read off
// the refusal's reason, which a server's answer carries too, or off what the command that met
// it knows; any other error is followed by none.
func TestHintForNamesTheCommand(t *testing.T) {
	t.Parallel()
	reasoned := func(r waxerr.Reason) error {
		return waxerr.Wrap(waxerr.CodeIO, "cli", waxerr.New(waxerr.CodeInvalid, "op", "words").WithReason(r))
	}
	for _, c := range []struct {
		err  error
		want string // a part of the hint, "" for no hint
	}{
		{reasoned(model.ReasonNotInitialized), "`waxbin init`"},
		{reasoned(model.ReasonStaleBaseline), "`waxbin db reset` and then `waxbin rebuild`"},
		{reasoned(port.ReasonStaleBackup), "--read-only --allow-stale"},
		{reasoned(podcast.ReasonPasswordMissing), "`waxbin podcast auth <podcast-pid> <user> --pass <password>`"},
		{reasoned(waxbin.ReasonPodcastEpisode), "`waxbin podcast unfetch"},
		{withHint(errors.New("words"), "run `waxbin art unlock`"), "`waxbin art unlock`"},
		{reasoned("some_other"), ""},
		{errors.New("disk full"), ""},
		{nil, ""},
	} {
		got := hintFor(c.err)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("hintFor(%v, reason %q) = %q, want it to say %q", c.err, waxerr.ReasonOf(c.err), got, c.want)
		}
		if waxerr.ReasonOf(c.err) != "" && c.want != "" {
			accepted(t, got)
		}
	}
	locked := withHint(waxerr.New(waxerr.CodeLocked, "op", "locked").WithReason("r"), "hint")
	if exitCodeFor(locked) != exitLocked || waxerr.ReasonOf(locked) != "r" || locked.Error() != "op: locked" {
		t.Errorf("a hinted error = %v (exit %d), want its own words, class and reason", locked, exitCodeFor(locked))
	}
	if withHint(nil, "hint") != nil {
		t.Error("no error with a hint is an error")
	}
}

// TestCatalogRefusalsAreHinted: reading a file that was never made a catalog, one another
// build's schema made, and restoring a backup of that one, each end in a refusal the CLI
// follows with what to run.
func TestCatalogRefusalsAreHinted(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	stamp := func(path, statement string) string {
		raw, err := sql.Open("sqlite", "file:"+path)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		if _, err := raw.Exec(statement); err != nil {
			t.Fatal(err)
		}
		return path
	}
	empty := stamp(filepath.Join(t.TempDir(), "empty.db"), "CREATE TABLE placeholder (x INTEGER)")
	stale := stamp(testcatalog.Seed(t, filepath.Join(t.TempDir(), "stale.db")), "PRAGMA user_version = 1515870810")
	for _, c := range []struct {
		args []string
		db   string
		want string
	}{
		{[]string{"query"}, empty, "`waxbin init`"},
		{[]string{"query"}, stale, "`waxbin db reset`"},
		{[]string{"restore", stale}, filepath.Join(t.TempDir(), "new.db"), "--allow-stale"},
	} {
		_, err := runCLIText(t, c.db, root, c.args...)
		if err == nil || !strings.Contains(hintFor(err), c.want) || strings.Contains(err.Error(), "waxbin ") {
			t.Errorf("%v = %v, hinted %q, want a refusal hinted with %s", c.args, err, hintFor(err), c.want)
		}
	}
}

// TestALockedArtSlotIsHinted: `art set` on a locked slot names the unlock of that very slot,
// with a server holding the catalog as without one.
func TestALockedArtSlotIsHinted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, served := range []bool{false, true} {
		root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
		writeTestFile(t, filepath.Join(root, "one.mp3"), testaudio.BuildMP3("One", "Band", "Record", 1))
		cover := filepath.Join(t.TempDir(), "cover.png")
		writeTestFile(t, cover, pngBytes(t))
		lib := openCLILib(t, ctx, db, root, false)
		if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
			t.Fatal(err)
		}
		items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
		if err != nil || len(items) != 1 {
			t.Fatalf("items = %d (err %v)", len(items), err)
		}
		if err := lib.Close(); err != nil {
			t.Fatal(err)
		}
		if served {
			serveCatalog(t, waxbin.Options{DBPath: db})
		}
		item, album := string(items[0].PID), string(items[0].AlbumPID)
		for _, c := range []struct {
			args []string
			want string
		}{
			{[]string{item}, "`waxbin art unlock " + item + " --type track`"},
			{[]string{album, "--type", "album", "--role", "back"}, "`waxbin art unlock " + album + " --type album --role back`"},
		} {
			set := append([]string{"art", "set", "--file", cover}, c.args...)
			if _, err := runLibraryCmd(t, db, false, set...); err != nil {
				t.Fatalf("%v: %v", set, err)
			}
			_, err := runLibraryCmd(t, db, false, set...)
			if !waxerr.Is(err, waxerr.CodeLocked) || !strings.Contains(hintFor(err), c.want) || !strings.Contains(hintFor(err), "--force") {
				t.Errorf("served %v: %v again = %v, hinted %q, want it locked and hinted with %s", served, c.args, err, hintFor(err), c.want)
			}
			accepted(t, hintFor(err))
			if _, err := runLibraryCmd(t, db, false, append(set, "--force")...); err != nil {
				t.Errorf("served %v: %v --force: %v", served, c.args, err)
			}
		}
		_, err = runLibraryCmd(t, db, false, "entity", "edit", "album", album, "--set", "art=cover.png")
		if !waxerr.Is(err, waxerr.CodeInvalid) || !strings.Contains(hintFor(err), "`waxbin art set "+album+" --type album --file <image>`") {
			t.Errorf("served %v: an entity edit of art = %v, hinted %q, want it pointed at art set", served, err, hintFor(err))
		}
		accepted(t, hintFor(err))
	}
}

// TestAuditTextSaysHowToMend: each finding a command mends is printed with it, a merge with
// the pids it takes, survivor first, and in JSON the command stands apart from the message; a
// finding no command mends has none, albums one name is split over among them, which a merge
// joins only until their files are read again.
func TestAuditTextSaysHowToMend(t *testing.T) {
	t.Parallel()
	rep := &audit.Report{Findings: []model.AuditFinding{
		{Check: model.CheckDuplicateArtist, Severity: model.SeverityWarn, Message: "duplicate", MergeType: model.MergeArtist, Entities: []model.PID{"A1", "A2"}},
		{Check: model.CheckDuplicateAlbum, Severity: model.SeverityWarn, Message: "one id", MergeType: model.MergeAlbum, Entities: []model.PID{"L1", "L2", "L3"},
			Reason: string(model.ReasonSharedMBID)},
		{Check: model.CheckDuplicateAlbum, Severity: model.SeverityWarn, Message: "one name", MergeType: model.MergeAlbum, Entities: []model.PID{"L4", "L5"},
			Reason: string(model.ReasonSameAlbumName)},
		{Check: model.CheckSplitAlbum, Severity: model.SeverityWarn, Message: "split", MergeType: model.MergeAlbum, Entities: []model.PID{"L6", "L7"}},
		{Check: model.CheckMissingReplayGain, Severity: model.SeverityInfo, Message: "no gain"},
		{Check: model.CheckDerivedData, Severity: model.SeverityError, Message: "drift"},
		{Check: model.CheckFileDiagnostic, Severity: model.SeverityInfo, Message: "not derived", Reason: model.DiagnosticsNotDerived},
		{Check: model.CheckLibraryConflict, Severity: model.SeverityWarn, Message: "roots", Entities: []model.PID{"R1", "R2"}},
		{Check: model.CheckFileDiagnostic, Severity: model.SeverityInfo, Message: "a diagnostic", Reason: "unsupported_format"},
		{Check: model.CheckMissingArt, Severity: model.SeverityInfo, Message: "no cover"},
		{Check: model.CheckLibraryConflict, Severity: model.SeverityWarn, Message: "60 library root collisions (50 shown)", More: 10},
	}}
	wants := []string{"`waxbin merge artist A1 A2`", "`waxbin merge album L1 L2 L3`", "", "", "`waxbin analyze`", "`waxbin db verify --fix`",
		"`waxbin scan --force`", "`waxbin library remove", "", "", ""}
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	printAuditText(cmd, rep)
	lines := strings.Split(buf.String(), "\n")
	view := toAuditView(rep)
	for i, want := range wants {
		f := rep.Findings[i]
		fix := view.Findings[i].Fix
		if (want == "") != (fix == "") || !strings.Contains(fix, want) || view.Findings[i].Message != f.Message {
			t.Errorf("%s in JSON = %q fixed by %q, want its message alone and %s", f.Check, view.Findings[i].Message, fix, want)
		}
		if fix != "" {
			accepted(t, fix)
		}
		if !strings.Contains(lines[i], f.Message) || !strings.Contains(lines[i], want) || (want == "" && strings.Contains(lines[i], "waxbin")) {
			t.Errorf("%s in text = %q, want its message and %s", f.Check, lines[i], want)
		}
	}
}

// TestAnEmptyRootIsHinted: what a scan and a watch print of a root standing empty says how to
// reconcile a library emptied on purpose, which no watch may be holding the catalog for.
func TestAnEmptyRootIsHinted(t *testing.T) {
	t.Parallel()
	command := "`waxbin scan --library L1 --reconcile-deletions`"
	print := func(f func(cmd *cobra.Command)) string {
		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		f(cmd)
		return buf.String()
	}
	for name, text := range map[string]string{
		"scan of an empty root": print(func(cmd *cobra.Command) {
			runLines(cmd, []scan.Result{{LibraryPID: "L1", LibraryName: "/mnt/usb", RootUnreachable: true, RootReason: model.RootEmpty, MissingHeld: 3}}, "marked missing")
		}),
		"scan the gate held": print(func(cmd *cobra.Command) {
			runLines(cmd, []scan.Result{{LibraryPID: "L1", LibraryName: "/srv/music", MissingHeld: 7}}, "marked missing")
		}),
		"watch": print(func(cmd *cobra.Command) {
			reachPrinter(cmd, false)(waxbin.WatchReach{LibraryPID: "L1", Root: "/mnt/usb", Reason: model.RootEmpty, Err: errors.New("the folder is empty")})
		}),
	} {
		if !strings.Contains(text, command) || !strings.Contains(text, "watch") {
			t.Errorf("%s says %q, want %s and that no watch may be running", name, text, command)
		}
		accepted(t, text)
	}
	gone := print(func(cmd *cobra.Command) {
		reachPrinter(cmd, false)(waxbin.WatchReach{LibraryPID: "L1", Root: "/mnt/usb", Reason: model.RootGone, Err: errors.New("not there")})
	})
	if strings.Contains(gone, "reconcile") || !strings.Contains(gone, "/mnt/usb is not reachable: not there") {
		t.Errorf("a root that is gone says %q, want no word of a reconcile", gone)
	}
}

// TestHeldFilesAreHintedInTheLog: under a watch the log is all that says a rescan held files,
// a library mostly deleted but not empty, so the CLI's log adds the command to the library's
// word, naming the library, whatever the logger it was given carries.
func TestHeldFilesAreHintedInTheLog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	for i, name := range []string{"a", "b", "c"} {
		writeTestFile(t, filepath.Join(root, name+".mp3"), testaudio.BuildMP3WithAudio(name, "Band", "Record", i+1, testaudio.AudioWithSeed(byte(i+1))))
	}
	var log bytes.Buffer
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"),
		Logger: slog.New(logHandler(&log, slog.LevelWarn)).With("run", 1),
		Roots:  []config.Root{{Path: root, Mode: model.ModeInPlace, Profile: "waxbin-native"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatal(err)
	}
	if log.Len() != 0 {
		t.Errorf("a plain scan logged %q", log.String())
	}
	for _, name := range []string{"b", "c"} {
		if err := os.Remove(filepath.Join(root, name+".mp3")); err != nil {
			t.Fatal(err)
		}
	}
	res, err := lib.Scan(ctx, waxbin.ScanRequest{})
	if err != nil || res.Total.MissingHeld != 2 {
		t.Fatalf("scan = %+v (err %v), want two files held", res, err)
	}
	if want := "`waxbin scan --library " + string(res.Runs[0].LibraryPID) + " --reconcile-deletions`"; !strings.Contains(log.String(), want) || !strings.Contains(log.String(), "run=1") {
		t.Errorf("log = %q, want %s", log.String(), want)
	}
}

// TestAFailedSyncIsHintedInTheLog: under a watch the log is all that says a show could not be
// synced, so a show whose password a trimmed backup lost is logged with the command that
// stores it again, naming the show.
func TestAFailedSyncIsHintedInTheLog(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = io.WriteString(w, oneEpisodeFeed)
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db := filepath.Join(t.TempDir(), "catalog.db")
	log := &cancelOn{want: "podcast sync failed", cancel: cancel}
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: db, Logger: slog.New(logHandler(log, slog.LevelWarn)),
		Roots: []config.Root{{Path: t.TempDir(), Mode: model.ModeInPlace, Profile: "waxbin-native"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	added, err := lib.Podcasts().Add(ctx, srv.URL, podcast.AddOptions{User: "a", Pass: "p"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", "file:"+db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("DELETE FROM secret"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lib.Watch(ctx, waxbin.WatchOptions{SyncSources: true}); !waxerr.Is(err, waxerr.CodeCanceled) {
		t.Fatalf("watch = %v, want it stopped once it logged the show", err)
	}
	if want := "`waxbin podcast auth " + string(added.PID) + " <user> --pass <password>`"; !strings.Contains(log.String(), want) {
		t.Errorf("log = %q, want %s", log.String(), want)
	}
}
