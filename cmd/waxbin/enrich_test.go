package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/internal/testcatalog"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

// TestEnrichScopeFlagValidation ensures the scope flag-shape errors fire in the
// command itself, before a server is dialed or the catalog opened (and its
// write lock taken); the facade re-validates for embedders and the proxy.
// Validation happens with no database configured, so reaching it proves the
// early path.
func TestEnrichScopeFlagValidation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"both scopes", []string{"--item", "01J0X", "--entity", "artist:01J0Y"}, "not both"},
		{"malformed entity", []string{"--entity", "artistonly"}, "wants type:pid"},
		{"non-enrichable entity type", []string{"--entity", "genre:01J0Y"}, "non-enrichable entity type"},
		{"unknown phase", []string{"--force-phase", "nope"}, "unknown enrichment phase"},
		{"retired aux-art key", []string{"--force-phase", "aux-art"}, "unknown enrichment phase \"aux-art\" (want one of artist|release-group|album-release|album-facts|group-art|"},
		{"phase with force", []string{"--force", "--force-phase", "artist"}, "exclusive"},
		{"phase with a scope", []string{"--item", "01J0X", "--force-phase", "lyrics"}, "cannot combine"},
		{"unknown listed phase", []string{"--phase", "nope"}, "unknown enrichment phase"},
		{"forced phase not listed", []string{"--phase", "lyrics", "--force-phase", "artist"}, "not among"},
		{"an exclusion with a scope", []string{"--item", "01J0X", "--exclude-rule", "no-such-rule.json"}, "takes no exclusion rule"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newEnrichCmd(&globals{})
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			cmd.SetArgs(tc.args)
			err := cmd.Execute()
			if err == nil {
				t.Fatalf("args %v: expected a validation error, got nil", tc.args)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("args %v: error = %q, want it to mention %q", tc.args, err, tc.want)
			}
		})
	}
}

// TestEnrichSummaryCoversEveryPhase: every phase that spends the --limit budget has to
// appear in the text summary, or a capped run reads as having done less than it did. The
// gated phases print only when they walked something, so this drives a result with all of
// them non-zero and checks each line is there. The album fields phase was added without
// its line, which is what this catches.
func TestEnrichSummaryCoversEveryPhase(t *testing.T) {
	t.Parallel()
	res := &waxbin.EnrichResult{Result: enrich.Result{
		ArtistsEnriched: 1, ReleaseGroupsEnriched: 1, AlbumsSearched: 1, BooksEnriched: 1,
		LyricsEnriched: 1, GroupArtEnriched: 1, ArtistArtEnriched: 1, AlbumArtEnriched: 1,
		TrackFieldsEnriched: 1, BookFieldsEnriched: 1, AlbumFieldsEnriched: 1,
		ArtFetched: 1, ArtReused: 1,
	}}
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	if err := renderEnrichResult(cmd, &globals{}, res); err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, want := range []string{
		"artists:", "release groups:", "album releases:", "books:", "lyrics:",
		"group art:", "artist art:", "album art:", "track fields:", "book fields:", "album fields:",
		"reused from the group cover",
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("summary is missing the %q line:\n%s", want, buf.String())
		}
	}
}

// TestEnrichViewOmitsArtReusedAtZero: the reuse count is new, so a payload from a run
// that reused nothing has to keep the shape it had.
func TestEnrichViewOmitsArtReusedAtZero(t *testing.T) {
	t.Parallel()
	zero, err := json.Marshal(toEnrichView(&waxbin.EnrichResult{}))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(zero), "artReused") {
		t.Errorf("zero payload = %s, want no artReused key", zero)
	}
	one, err := json.Marshal(toEnrichView(&waxbin.EnrichResult{Result: enrich.Result{ArtReused: 1}}))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(one), `"artReused":1`) {
		t.Errorf("payload = %s, want artReused 1", one)
	}
}

// TestEnrichSummaryReportsDeferred: a run that left lookups owed says how many targets it
// left queued, in the text summary and the JSON view, and a run with none keeps the
// shape it had.
func TestEnrichSummaryReportsDeferred(t *testing.T) {
	t.Parallel()
	render := func(r enrich.Result) string {
		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		if err := renderEnrichResult(cmd, &globals{}, &waxbin.EnrichResult{Result: r}); err != nil {
			t.Fatalf("render: %v", err)
		}
		return buf.String()
	}
	if out := render(enrich.Result{LyricsEnriched: 3, Deferred: 2}); !strings.Contains(out, "deferred:       2 left queued for the next pass\n") {
		t.Errorf("summary lacks the deferred line:\n%s", out)
	}
	if out := render(enrich.Result{LyricsEnriched: 3}); strings.Contains(out, "deferred:") {
		t.Errorf("summary with nothing deferred prints a deferred line:\n%s", out)
	}
	payload, err := json.Marshal(toEnrichView(&waxbin.EnrichResult{Result: enrich.Result{Deferred: 2}}))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(payload), `"deferred":2`) {
		t.Errorf("payload = %s, want deferred 2", payload)
	}
	zero, err := json.Marshal(toEnrichView(&waxbin.EnrichResult{}))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(zero), "deferred") {
		t.Errorf("zero payload = %s, want no deferred key", zero)
	}
}

// TestEnrichSummaryReportsUnanswered: a run MusicBrainz left without answers says how many
// targets it left as they were, in the text summary and the JSON view, and says nothing of it
// when there are none.
func TestEnrichSummaryReportsUnanswered(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		n          int
		line, json string
	}{
		{2, "unanswered:     2 MusicBrainz gave no answer about, left as they were\n", `"unanswered":2`},
		{0, "", ""},
	} {
		res := &waxbin.EnrichResult{Result: enrich.Result{ArtistsEnriched: 3, Unanswered: c.n}}
		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		if err := renderEnrichResult(cmd, &globals{}, res); err != nil {
			t.Fatalf("render: %v", err)
		}
		payload, err := json.Marshal(toEnrichView(res))
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(buf.String(), c.line) || strings.Contains(buf.String(), "unanswered") != (c.n > 0) {
			t.Errorf("%d unanswered: summary\n%s", c.n, buf.String())
		}
		if !strings.Contains(string(payload), c.json) || strings.Contains(string(payload), "unanswered") != (c.n > 0) {
			t.Errorf("%d unanswered: payload %s", c.n, payload)
		}
	}
}

// TestEnrichSummaryReportsStalled: a phase that ran out of live providers is named, so a
// run that stopped short of its targets does not read as having finished them.
func TestEnrichSummaryReportsStalled(t *testing.T) {
	t.Parallel()
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	res := &waxbin.EnrichResult{Result: enrich.Result{LyricsEnriched: 3,
		Stalled: []model.EnrichPhase{model.EnrichPhaseLyrics, model.EnrichPhaseAlbumArt}}}
	if err := renderEnrichResult(cmd, &globals{}, res); err != nil {
		t.Fatalf("render: %v", err)
	}
	want := "stalled:        lyrics, album-art (every provider serving them was out of this pass)\n"
	if !strings.Contains(buf.String(), want) {
		t.Errorf("summary lacks the stalled line:\n%s", buf.String())
	}
	payload, err := json.Marshal(toEnrichView(res))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(payload), `"stalled":["lyrics","album-art"]`) {
		t.Errorf("payload = %s, want the stalled phases", payload)
	}
	zero, err := json.Marshal(toEnrichView(&waxbin.EnrichResult{}))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(zero), "stalled") {
		t.Errorf("zero payload = %s, want no stalled key", zero)
	}
}

// TestEnrichPhaseReachesTheRun: the phase list is handed to the run, which refuses one
// this install does not build before anything is asked.
func TestEnrichPhaseReachesTheRun(t *testing.T) {
	t.Parallel()
	db, root := testcatalog.Seed(t, filepath.Join(t.TempDir(), "catalog.db")), t.TempDir()
	_, err := runCLIJSONEnv(t, envOf("WAXBIN_ENRICH_CONTACT", "test@example.com"), db, root, "enrich", "--phase", "track-fields")
	if !waxerr.Is(err, waxerr.CodeUnsupported) || !strings.Contains(err.Error(), "track-fields") {
		t.Fatalf("enrich --phase track-fields = %v, want the unbuilt phase refused", err)
	}
}

// TestEnrichExcludeRuleReachesTheRun: --exclude-rule reads a rule document, which the run
// checks before anything is asked; a file that is missing or holds no rule is refused.
func TestEnrichExcludeRuleReachesTheRun(t *testing.T) {
	t.Parallel()
	db, root := testcatalog.Seed(t, filepath.Join(t.TempDir(), "catalog.db")), t.TempDir()
	env := envOf("WAXBIN_ENRICH_CONTACT", "test@example.com")
	write := func(name string, q query.Query) string {
		t.Helper()
		doc, err := query.MarshalRule(q)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, doc, 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	byTag := query.New(query.EntityItems).Where("tag.RELEASESTATUS", query.OpIs, "unofficial")
	if _, err := runCLIJSONEnv(t, env, db, root, "enrich", "--exclude-rule", filepath.Join(t.TempDir(), "missing.json")); !waxerr.Is(err, waxerr.CodeIO) {
		t.Errorf("a missing rule file = %v, want CodeIO", err)
	}
	notRule := filepath.Join(t.TempDir(), "profile.json")
	if err := os.WriteFile(notRule, []byte(`{"kind":"waxbin.profile","version":1,"payload":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLIJSONEnv(t, env, db, root, "enrich", "--exclude-rule", notRule); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("a file holding no rule = %v, want CodeInvalid", err)
	}
	sorted := write("sorted.json", byTag.OrderBy("title", false).Build())
	if _, err := runCLIJSONEnv(t, env, db, root, "enrich", "--exclude-rule", sorted); !waxerr.Is(err, waxerr.CodeInvalid) ||
		!strings.Contains(err.Error(), "no sort, limit or offset") {
		t.Errorf("a sorted rule = %v, want the run to refuse it", err)
	}
	good := write("unofficial.json", query.New(query.EntityItems).Where("tag.RELEASESTATUS", query.OpIs, "unofficial").Build())
	if _, err := runCLIJSONEnv(t, env, db, root, "enrich", "--exclude-rule", good); err != nil {
		t.Errorf("enrich --exclude-rule = %v, want a run", err)
	}
}

// TestEnrichmentExcludeFromConfigIsCheckedAtOpen: enrichment.exclude in the config file is a
// rule document the catalog's open checks, so one a pass cannot use stops every command.
func TestEnrichmentExcludeFromConfigIsCheckedAtOpen(t *testing.T) {
	t.Parallel()
	db, root := testcatalog.Seed(t, filepath.Join(t.TempDir(), "catalog.db")), t.TempDir()
	withConfig := func(q query.Query) func(string) string {
		t.Helper()
		doc, err := query.MarshalRule(q)
		if err != nil {
			t.Fatal(err)
		}
		cfg := filepath.Join(t.TempDir(), "waxbin.json")
		if err := os.WriteFile(cfg, []byte(`{"enrichment":{"exclude":`+string(doc)+`}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		return envOf("WAXBIN_ENRICH_CONTACT", "test@example.com", "WAXBIN_CONFIG", cfg)
	}
	byTag := query.New(query.EntityItems).Where("tag.RELEASESTATUS", query.OpIs, "unofficial")
	_, err := runCLIJSONEnv(t, withConfig(byTag.Limit(5).Build()), db, root, "enrich")
	if !waxerr.Is(err, waxerr.CodeInvalid) || !strings.Contains(err.Error(), "enrichment.exclude") {
		t.Errorf("enrich under a limited config rule = %v, want the open to refuse it by name", err)
	}
	good := query.New(query.EntityItems).Where("tag.RELEASESTATUS", query.OpIs, "unofficial").Build()
	if _, err := runCLIJSONEnv(t, withConfig(good), db, root, "enrich"); err != nil {
		t.Errorf("enrich under a config rule = %v, want a run", err)
	}
}

// TestEnrichSummaryReportsReadOnlySkips: files left owed because their library turned
// read-only during the write-back are counted in both outputs, apart from the other
// skips.
func TestEnrichSummaryReportsReadOnlySkips(t *testing.T) {
	t.Parallel()
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	if err := renderEnrichResult(cmd, &globals{}, &waxbin.EnrichResult{Result: enrich.Result{TagsWritten: 1, TagsReadOnly: 2}}); err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(buf.String(), "2 in read-only libraries") {
		t.Errorf("summary lacks the read-only count:\n%s", buf.String())
	}
	payload, err := json.Marshal(toEnrichView(&waxbin.EnrichResult{Result: enrich.Result{TagsReadOnly: 2}}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), `"tagsReadOnly":2`) {
		t.Errorf("payload = %s, want tagsReadOnly 2", payload)
	}
}

// TestEnrichSummaryReportsHeldIDs: files an album's or a group's id waits on are counted
// in both outputs.
func TestEnrichSummaryReportsHeldIDs(t *testing.T) {
	t.Parallel()
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	if err := renderEnrichResult(cmd, &globals{}, &waxbin.EnrichResult{Result: enrich.Result{IDsHeld: 3}}); err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(buf.String(), "3 waiting on an album or group id") {
		t.Errorf("summary lacks the held count:\n%s", buf.String())
	}
	payload, err := json.Marshal(toEnrichView(&waxbin.EnrichResult{Result: enrich.Result{IDsHeld: 3}}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), `"idsHeld":3`) {
		t.Errorf("payload = %s, want idsHeld 3", payload)
	}
}
