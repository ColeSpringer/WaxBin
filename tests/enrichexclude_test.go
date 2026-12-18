package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/art"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testsock"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/proxy"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/colespringer/waxlabel"
)

// unofficialRule leaves out the items a host tagged RELEASESTATUS=unofficial, which is
// how WaxDeck marks what it downloads.
func unofficialRule() query.Query {
	return query.New(query.EntityItems).Where("tag.RELEASESTATUS", query.OpIs, "unofficial").Build()
}

func ruleDoc(t *testing.T, q query.Query) json.RawMessage {
	t.Helper()
	doc, err := query.MarshalRule(q)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

// exclusionFixture is a library a download is imported into, its managed music root
// beside an in-place root for an official copy, enriched by a stand-in that answers any
// group's front by its title the way a search-backed cover service does.
type exclusionFixture struct {
	lib          *waxbin.Library
	official     string
	thumb, cover []byte

	mu    sync.Mutex
	asked []string
}

func openExclusionFixture(t *testing.T, ctx context.Context, libraryRule bool, sock string) *exclusionFixture {
	t.Helper()
	f := &exclusionFixture{official: t.TempDir(), thumb: folderCover(t, 4), cover: folderCover(t, 9)}
	titles := &enrich.Mock{ProviderName: "titles", Caps: enrich.CapCover,
		EnrichFunc: func(_ context.Context, req enrich.Request) (*enrich.Candidate, error) {
			if req.Type != enrich.TargetReleaseGroup {
				return nil, nil
			}
			f.mu.Lock()
			f.asked = append(f.asked, req.Title)
			f.mu.Unlock()
			return &enrich.Candidate{Cover: &model.ArtImage{Data: f.cover, Format: "png", Width: 9, Height: 9}}, nil
		}}
	var ec config.EnrichConfig // no contact: the stand-in's phases alone
	if libraryRule {
		ec.Exclude = ruleDoc(t, unofficialRule())
	}
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath: filepath.Join(t.TempDir(), "catalog.db"),
		Roots: []config.Root{
			{Path: t.TempDir(), Mode: model.ModeManaged, Media: model.MediaMusic, Profile: "waxbin-native"},
			{Path: f.official, Mode: model.ModeInPlace, Profile: "waxbin-native"},
		},
		Enrichment:          ec,
		EnrichmentProviders: []enrich.Provider{titles},
		IPCSocket:           sock,
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	f.lib = lib
	return f
}

// importDownload imports "Song" off "Song - Single" the way the host files a download: its
// video's thumbnail in the tags as a stand-in for the cover, and RELEASESTATUS=unofficial.
func (f *exclusionFixture) importDownload(t *testing.T, ctx context.Context) model.PID {
	t.Helper()
	path := filepath.Join(t.TempDir(), "song.mp3")
	writeFile(t, path, testaudio.BuildMP3WithAudio("Song", "Uploader", "Song - Single", 1, testaudio.AudioWithSeed(71)))
	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := doc.Edit().AddPicture(waxlabel.Picture{Type: waxlabel.PicFrontCover, Data: f.thumb}).Prepare(waxlabel.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
		t.Fatal(err)
	}
	if _, err := meta.NewWriter().Apply(ctx, path, []meta.TagEdit{{Key: "RELEASESTATUS", Values: []string{"unofficial"}}}); err != nil {
		t.Fatal(err)
	}
	res, err := f.lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: path, PlaceholderCover: true}, model.KindTrack,
		waxbin.AcquiredMeta{SourceType: model.SourceYouTube})
	if err != nil {
		t.Fatalf("ImportAcquired: %v", err)
	}
	if rep, err := f.lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != 1 {
		t.Fatalf("apply = %+v (err %v)", rep, err)
	}
	pid := itemPIDByTitle(t, ctx, f.lib, "Song")
	if got := itemTagValues(t, ctx, f.lib, pid, "RELEASESTATUS"); !slices.Equal(got, []string{"unofficial"}) {
		t.Fatalf("the download's RELEASESTATUS = %v, want [unofficial]", got)
	}
	return pid
}

func (f *exclusionFixture) askedAbout(title string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.asked, title)
}

// front reads what the download's art request lands on, once db verify finds the catalog
// clean.
func (f *exclusionFixture) front(t *testing.T, ctx context.Context, pid model.PID) *model.ArtProvenance {
	t.Helper()
	if rep, err := f.lib.VerifyDerived(ctx); err != nil || !rep.Consistent() {
		t.Fatalf("db verify = %+v (err %v), want clean", rep, err)
	}
	prov, err := f.lib.ArtProvenance(ctx, model.EntityRef{Type: model.ArtTrack, PID: pid}, model.ArtRoleFront)
	if err != nil {
		t.Fatalf("provenance: %v", err)
	}
	return prov
}

// TestAnExclusionKeepsADownloadOnItsOwnPicture is WaxDeck's ask end to end: a download
// whose group a title-keyed provider would answer keeps drawing its own picture under the
// rule, given per run or by the library, while without the rule the group's front lands
// above it. The group is walked when an official album holds it too, and a scoped run
// reaches the download whatever the library's rule says.
func TestAnExclusionKeepsADownloadOnItsOwnPicture(t *testing.T) {
	t.Parallel()
	rule := unofficialRule()
	ownPicture := func(t *testing.T, f *exclusionFixture, prov *model.ArtProvenance) {
		t.Helper()
		if f.askedAbout("Song - Single") {
			t.Errorf("the provider was asked about the download's group (%v)", f.asked)
		}
		if prov.SourceHash != art.Hash(f.thumb) || prov.Level != model.ArtTrack || !prov.Placeholder {
			t.Errorf("the download's front = %+v, want its own thumbnail standing in", prov)
		}
	}
	groupFront := func(t *testing.T, f *exclusionFixture, prov *model.ArtProvenance) {
		t.Helper()
		if !f.askedAbout("Song - Single") {
			t.Errorf("the provider was asked about %v, want the download's group among them", f.asked)
		}
		if prov.SourceHash != art.Hash(f.cover) || prov.Level != model.ArtReleaseGroup || prov.Placeholder {
			t.Errorf("the download's front = %+v, want the group's front above its thumbnail", prov)
		}
	}

	t.Run("per run", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		f := openExclusionFixture(t, ctx, false, "")
		pid := f.importDownload(t, ctx)
		if _, err := f.lib.Enrich(ctx, waxbin.EnrichOptions{Exclude: &rule}); err != nil {
			t.Fatalf("enrich: %v", err)
		}
		ownPicture(t, f, f.front(t, ctx, pid))
	})
	t.Run("from the library with a bare run", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		f := openExclusionFixture(t, ctx, true, "")
		pid := f.importDownload(t, ctx)
		if _, err := f.lib.Enrich(ctx, waxbin.EnrichOptions{}); err != nil {
			t.Fatalf("enrich: %v", err)
		}
		ownPicture(t, f, f.front(t, ctx, pid))
		cov, err := f.lib.EnrichmentCoverage(ctx)
		if err != nil || cov.Tracks != 0 || cov.TracksExcluded != 1 {
			t.Errorf("coverage = %+v (err %v), want the excluded download out of the track figures and counted apart", cov, err)
		}
	})
	t.Run("without a rule", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		f := openExclusionFixture(t, ctx, false, "")
		pid := f.importDownload(t, ctx)
		if _, err := f.lib.Enrich(ctx, waxbin.EnrichOptions{}); err != nil {
			t.Fatalf("enrich: %v", err)
		}
		groupFront(t, f, f.front(t, ctx, pid))
		cov, err := f.lib.EnrichmentCoverage(ctx)
		if err != nil || cov.Tracks != 1 {
			t.Errorf("coverage = %+v (err %v), want the download counted", cov, err)
		}
	})
	t.Run("an official album in the group", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		f := openExclusionFixture(t, ctx, true, "")
		pid := f.importDownload(t, ctx)
		writeFile(t, filepath.Join(f.official, "Uploader", "Song - Single (Official)", "1.mp3"),
			testaudio.BuildMP3WithAudio("Song (Official Audio)", "Uploader", "Song - Single", 1, testaudio.AudioWithSeed(72)))
		if _, err := f.lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.lib.Enrich(ctx, waxbin.EnrichOptions{}); err != nil {
			t.Fatalf("enrich: %v", err)
		}
		groupFront(t, f, f.front(t, ctx, pid))
	})
	t.Run("the library's rule and a run's", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		f := openExclusionFixture(t, ctx, true, "")
		pid := f.importDownload(t, ctx)
		for title, seed := range map[string]byte{"Live Take": 73, "Keeper": 74} {
			writeFile(t, filepath.Join(f.official, "Band", title+" - Single", "1.mp3"),
				testaudio.BuildMP3WithAudio(title, "Band", title+" - Single", 1, testaudio.AudioWithSeed(seed)))
		}
		if _, err := f.lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
			t.Fatal(err)
		}
		live := query.New(query.EntityItems).Where("title", query.OpIs, "Live Take").Build()
		if _, err := f.lib.Enrich(ctx, waxbin.EnrichOptions{Exclude: &live}); err != nil {
			t.Fatalf("enrich: %v", err)
		}
		if f.askedAbout("Live Take - Single") || !f.askedAbout("Keeper - Single") {
			t.Errorf("the provider was asked about %v, want Keeper's group and not the one the run's rule names", f.asked)
		}
		ownPicture(t, f, f.front(t, ctx, pid))
	})
	t.Run("a scoped run", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		f := openExclusionFixture(t, ctx, true, "")
		pid := f.importDownload(t, ctx)
		if _, err := f.lib.Enrich(ctx, waxbin.EnrichOptions{ItemPID: pid}); err != nil {
			t.Fatalf("enrich: %v", err)
		}
		groupFront(t, f, f.front(t, ctx, pid))
	})
}

// TestAnExclusionIsRefusedBeforeAnythingRuns: a rule a pass cannot use, or one beside a
// scope, is refused before a job starts, and a library rule that cannot be used is
// refused at Open.
func TestAnExclusionIsRefusedBeforeAnythingRuns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := openExclusionFixture(t, ctx, false, "")
	pid := f.importDownload(t, ctx)
	rule := unofficialRule()
	sorted := query.New(query.EntityItems).Where("tag.RELEASESTATUS", query.OpIs, "unofficial").OrderBy("title", false).Build()
	perUser := query.New(query.EntityItems).Where("starred", query.OpIs, 1).Build()
	for name, opts := range map[string]waxbin.EnrichOptions{
		"beside an item scope":    {Exclude: &rule, ItemPID: pid},
		"beside an entity scope":  {Exclude: &rule, EntityType: "artist", EntityPID: "01J0NONEXISTENT0000000000"},
		"with a sort":             {Exclude: &sorted},
		"naming a per-user field": {Exclude: &perUser},
	} {
		if _, err := f.lib.Enrich(ctx, opts); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("Enrich %s = %v, want CodeInvalid", name, err)
		}
		if _, err := f.lib.StartEnrich(ctx, opts); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("StartEnrich %s = %v, want CodeInvalid", name, err)
		}
	}
	jobs, err := f.lib.Jobs(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		if j.Kind == "enrich" {
			t.Fatalf("a refused rule still started job %+v", j)
		}
	}

	for name, doc := range map[string]json.RawMessage{
		"not JSON":         json.RawMessage(`{`),
		"not a rule":       json.RawMessage(`{"kind":"waxbin.profile","version":1,"payload":{}}`),
		"a rule with sort": ruleDoc(t, sorted),
		"a per-user rule":  ruleDoc(t, perUser),
	} {
		// Not seeded: Open refuses the rule before any catalog exists.
		lib, err := waxbin.Open(ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"),
			Enrichment: config.EnrichConfig{Exclude: doc}})
		if lib != nil {
			_ = lib.Close()
		}
		if !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("Open with %s = %v, want CodeInvalid", name, err)
		}
	}
}

// TestServeProxiedExclusion: a run's rule crosses the wire as a rule document and leaves
// the download out server-side; a document the server cannot read is refused before a
// job starts, and a version-26 client, which would send no rule, is refused outright.
func TestServeProxiedExclusion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sock := testsock.Path(t)
	f := openExclusionFixture(t, ctx, false, sock)
	pid := f.importDownload(t, ctx)
	serveLib(t, ctx, f.lib, sock)
	c := dialWhenReady(t, sock)

	for name, doc := range map[string]json.RawMessage{
		"not a rule":         json.RawMessage(`{"kind":"waxbin.profile","version":1,"payload":{}}`),
		"a per-user rule":    ruleDoc(t, query.New(query.EntityItems).Where("starred", query.OpIs, 1).Build()),
		"beside a scope too": ruleDoc(t, unofficialRule()),
	} {
		params := proxy.EnrichParams{Exclude: doc}
		if name == "beside a scope too" {
			params.ItemPID = string(pid)
		}
		if _, err := c.RunEnrich(ctx, params); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("proxied %s = %v, want CodeInvalid", name, err)
		}
	}
	frame := fmt.Sprintf(`{"v":26,"method":%q,"params":{"exclude":%s}}`+"\n", proxy.MethodRunEnrich, ruleDoc(t, unofficialRule()))
	if code, msg := rawFrame(t, sock, frame); code != string(waxerr.CodeInvalid) || !strings.Contains(msg, proxy.VersionMismatchPrefix+" 26") {
		t.Errorf("a version-26 run_enrich = %q/%q, want the version refused", code, msg)
	}
	jobs, err := f.lib.Jobs(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		if j.Kind == "enrich" {
			t.Fatalf("a refused request still started job %+v", j)
		}
	}

	jobPID, err := c.RunEnrich(ctx, proxy.EnrichParams{Exclude: ruleDoc(t, unofficialRule())})
	if err != nil {
		t.Fatalf("proxied enrich: %v", err)
	}
	waitForJobDone(t, ctx, f.lib, jobPID)
	if f.askedAbout("Song - Single") {
		t.Errorf("the provider was asked about the download's group over the wire (%v)", f.asked)
	}
	if prov := f.front(t, ctx, pid); prov.SourceHash != art.Hash(f.thumb) || !prov.Placeholder {
		t.Errorf("the download's front = %+v, want its own thumbnail", prov)
	}

	// A client writing an unset field as null asks for no rule, as the config does.
	nullFrame := fmt.Sprintf(`{"v":%d,"method":%q,"params":{"exclude":null}}`+"\n", proxy.ProtocolVersion, proxy.MethodRunEnrich)
	if code, msg := rawFrame(t, sock, nullFrame); code != "" {
		t.Fatalf("run_enrich with exclude null = %q/%q, want a run", code, msg)
	}
	if jobs, err = f.lib.Jobs(ctx, 10); err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		if j.Kind == "enrich" && j.PID != jobPID {
			waitForJobDone(t, ctx, f.lib, j.PID)
		}
	}
	if !f.askedAbout("Song - Single") {
		t.Errorf("after a run with no rule the provider was asked about %v, want the download's group among them", f.asked)
	}
}
