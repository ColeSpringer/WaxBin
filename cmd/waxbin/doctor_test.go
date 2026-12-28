package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testcatalog"
	"github.com/colespringer/waxbin/internal/testfpcalc"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/port"
	"github.com/colespringer/waxbin/query"
)

// TestDoctorPrintsEnrichmentPhases: the phase line sits under the enrichment line, so an
// operator reading doctor sees what this build's enrichment pass walks.
func TestDoctorPrintsEnrichmentPhases(t *testing.T) {
	t.Parallel()
	db, root, _ := creditCLIFixture(t)
	cmd := newRootCmd(&globals{getenv: envOf("WAXBIN_ENRICH_CONTACT", "t@e.com")})
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--db", db, "--root", root + ":managed:waxbin-native", "doctor"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("doctor: %v", err)
	}
	want := "enrichment:     enabled"
	out := stdout.String()
	i := strings.Index(out, want)
	if i < 0 {
		t.Fatalf("doctor output has no enabled enrichment line:\n%s", out)
	}
	line := "\n                phases: artist, release-group, album-release, album-facts, group-art, album-art, book, lyrics\n"
	if !strings.Contains(out[i:], line) {
		t.Errorf("doctor output lacks the phase line %q under enrichment:\n%s", strings.TrimSpace(line), out)
	}
}

// TestDoctorPrintsHowFarEnrichmentGot: the enrichment line counts what was looked up out of
// what a pass can look up, here the artist and not yet the album's group. The lyrics line
// counts every track holding lyrics, whatever supplied them, and the tracks a lookup found
// none for.
func TestDoctorPrintsHowFarEnrichmentGot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	files := map[string][]byte{
		"song.mp3": testaudio.BuildMP3WithAudio("Song", "Artist", "Album", 1, testaudio.AudioWithSeed(1)),
		"song.lrc": []byte("[00:01.00]la la\n"),
		"break.mp3": testaudio.BuildMP3WithAudio("Instrumental Break", "Artist", "Album", 2,
			testaudio.AudioWithSeed(2)),
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(root, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/artist":
			_, _ = w.Write([]byte(`{"artists":[]}`))
		case "/release-group":
			_, _ = w.Write([]byte(`{"release-groups":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mb.Close)
	lrc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"instrumental":true,"syncedLyrics":null,"plainLyrics":null}`))
	}))
	t.Cleanup(lrc.Close)
	off := false
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath: db,
		Roots:  []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		Enrichment: config.EnrichConfig{
			Contact: "t@e.com", MusicBrainzBaseURL: mb.URL, LRCLibBaseURL: lrc.URL,
			CoverArt: &off, CommunityGenres: &off, MatchReleases: &off,
		},
	})
	if err != nil {
		t.Fatalf("open library: %v", err)
	}
	// A failure below still releases the catalog; the close before the command is the
	// one that matters, and a second close is a no-op.
	t.Cleanup(func() { _ = lib.Close() })
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if _, err := lib.Enrich(ctx, waxbin.EnrichOptions{Phases: []model.EnrichPhase{model.EnrichPhaseArtist, model.EnrichPhaseLyrics}}); err != nil {
		t.Fatalf("enrich: %v", err)
	}
	if err := lib.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	cmd := newRootCmd(&globals{})
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--db", db, "--root", root + ":managed:waxbin-native", "doctor"})
	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("doctor: %v", err)
	}
	for _, want := range []string{
		"\nenrichment:     enabled (1 of 2 entities looked up, 0 matched)\n",
		"\nlyrics:         1 of 2 tracks (1 looked up, none found)\n",
	} {
		if want = strings.Replace(want, "enabled", enabledLabel(false), 1); !strings.Contains(stdout.String(), want) {
			t.Errorf("doctor output lacks %q:\n%s", strings.TrimSpace(want), stdout.String())
		}
	}
}

// TestDoctorSaysWhatTheExclusionLeavesOut: under enrichment.exclude the lyrics line counts
// the tracks a pass can reach and says how many more the rule leaves out.
func TestDoctorSaysWhatTheExclusionLeavesOut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := testcatalog.Seed(t, filepath.Join(t.TempDir(), "catalog.db"))
	for i, title := range []string{"Song", "Download"} {
		if err := os.WriteFile(filepath.Join(root, title+".mp3"),
			testaudio.BuildMP3WithAudio(title, "Artist", "Album", i+1, testaudio.AudioWithSeed(byte(i+1))), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runCLIText(t, db, root, "scan"); err != nil {
		t.Fatalf("scan: %v", err)
	}
	doc, err := query.MarshalRule(query.New(query.EntityItems).Where("title", query.OpIs, "Download").Build())
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(t.TempDir(), "waxbin.json")
	if err := os.WriteFile(cfg, []byte(`{"enrichment":{"exclude":`+string(doc)+`}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := newRootCmd(&globals{getenv: envOf("WAXBIN_CONFIG", cfg)})
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--db", db, "--root", root + ":managed:waxbin-native", "doctor"})
	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if want := "\nlyrics:         0 of 1 tracks (0 looked up, none found; 1 more left out by enrichment.exclude)\n"; !strings.Contains(stdout.String(), want) {
		t.Errorf("doctor output lacks %q:\n%s", strings.TrimSpace(want), stdout.String())
	}
}

// TestDoctorPrintsTheBaselineStamp: doctor names the schema stamp this build writes, the
// one port.ReadStamp reads off a backup, in text and JSON.
func TestDoctorPrintsTheBaselineStamp(t *testing.T) {
	t.Parallel()
	db, root, _ := creditCLIFixture(t)
	stamp, err := port.BaselineStamp()
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%08x", uint32(stamp))
	text, err := runCLIText(t, db, root, "doctor")
	if err != nil || !strings.Contains(text, "baseline:       "+want) {
		t.Fatalf("doctor printed %q (err %v), want the baseline stamp %s", text, err, want)
	}
	out, err := runCLIJSON(t, db, root, "doctor")
	if err != nil || !strings.Contains(out, `"BaselineStamp": "`+want+`"`) {
		t.Fatalf("doctor JSON = %s (err %v), want BaselineStamp %s", out, err, want)
	}
}

// TestDoctorNamesTheFpcalcInUse: WAXBIN_FPCALC names the fpcalc the catalog runs, which
// doctor prints in text and JSON, and one that is not there is reported, not fatal.
func TestDoctorNamesTheFpcalcInUse(t *testing.T) {
	t.Parallel()
	db, root, _ := creditCLIFixture(t)
	bin := testfpcalc.Write(t, "", "", 0)
	text, err := runCLITextEnv(t, envOf("WAXBIN_FPCALC", bin), db, root, "doctor")
	if err != nil || !strings.Contains(text, "fpcalc:         "+bin+"\n") {
		t.Fatalf("doctor printed %q (err %v), want the configured fpcalc", text, err)
	}
	out, err := runCLIJSONEnv(t, envOf("WAXBIN_FPCALC", bin), db, root, "doctor")
	if err != nil || !strings.Contains(out, `"FpcalcPath": "`+bin+`"`) {
		t.Fatalf("doctor JSON = %s (err %v), want FpcalcPath %s", out, err, bin)
	}
	missing := filepath.Join(t.TempDir(), "fpcalc")
	text, err = runCLITextEnv(t, envOf("WAXBIN_FPCALC", missing), db, root, "doctor")
	if err != nil || !strings.Contains(text, "fpcalc:         not usable: ") || !strings.Contains(text, missing) {
		t.Errorf("doctor with a missing fpcalc printed %q (err %v), want it to report the path as not usable", text, err)
	}
}

// runCLITextEnv is runCLIText with the command reading its WAXBIN_ settings from env.
func runCLITextEnv(t *testing.T, env func(string) string, db, root string, args ...string) (string, error) {
	t.Helper()
	cmd := newRootCmd(&globals{getenv: env})
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(append([]string{"--db", db, "--root", root + ":managed:waxbin-native"}, args...))
	err := cmd.ExecuteContext(context.Background())
	return stdout.String(), err
}
