package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/scan"
	"github.com/spf13/cobra"
)

// TestScanResultSaysTheSubPathWasGone: a scan of a sub-path that was not there says so,
// in both outputs, so a mistyped path does not read as an empty folder.
func TestScanResultSaysTheSubPathWasGone(t *testing.T) {
	t.Parallel()
	render := func(asJSON bool) string {
		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		if err := renderScanResult(cmd, &globals{jsonOut: asJSON}, "J1", scan.Result{SubPathGone: true}, nil); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	if out := render(false); !strings.Contains(out, "sub-path:     not found") {
		t.Errorf("scan text does not say the sub-path was gone:\n%s", out)
	}
	var env struct {
		Data struct {
			SubPathGone bool `json:"subPathGone"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(render(true)), &env); err != nil || !env.Data.SubPathGone {
		t.Errorf("scan json = %+v (err %v), want subPathGone", env, err)
	}
}

// TestScanResultSaysTheSubPathWasBehindALink: a scan of a sub-path reached through a
// link below the root walked nothing and says so, in both outputs, so it does not read
// as an empty folder.
func TestScanResultSaysTheSubPathWasBehindALink(t *testing.T) {
	t.Parallel()
	render := func(asJSON bool) string {
		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		if err := renderScanResult(cmd, &globals{jsonOut: asJSON}, "J1", scan.Result{SubPathLinked: true}, nil); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	if out := render(false); !strings.Contains(out, "sub-path:     behind a link") {
		t.Errorf("scan text does not say the sub-path was behind a link:\n%s", out)
	}
	var env struct {
		Data struct {
			SubPathLinked bool `json:"subPathLinked"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(render(true)), &env); err != nil || !env.Data.SubPathLinked {
		t.Errorf("scan json = %+v (err %v), want subPathLinked", env, err)
	}
}

// TestScanResultCountsLinks: links the walk met and did not follow are counted in both
// outputs, so a library of linked folders does not read as empty for no reason.
func TestScanResultCountsLinks(t *testing.T) {
	t.Parallel()
	render := func(asJSON bool) string {
		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		if err := renderScanResult(cmd, &globals{jsonOut: asJSON}, "J1", scan.Result{Links: 3}, nil); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	if out := render(false); !strings.Contains(out, "links:        3 (not followed)") {
		t.Errorf("scan text does not count the links:\n%s", out)
	}
	var env struct {
		Data struct {
			Links int `json:"links"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(render(true)), &env); err != nil || env.Data.Links != 3 {
		t.Errorf("scan json = %+v (err %v), want links 3", env, err)
	}
}

// TestScanResultSaysNothingWasReconciledUnderAnEmptyRoot: a sub-path gone with its root,
// as from a mount point whose drive was unplugged, is not said to be reconciled, since the
// scan marked nothing under the root.
func TestScanResultSaysNothingWasReconciledUnderAnEmptyRoot(t *testing.T) {
	t.Parallel()
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	run := scan.Result{LibraryPID: "L1", LibraryName: "/mnt/usb", SubPathGone: true, RootUnreachable: true, RootReason: model.RootEmpty, MissingHeld: 3}
	if err := renderScanResult(cmd, &globals{}, "J1", run, []scan.Result{run}); err != nil {
		t.Fatal(err)
	}
	if text := buf.String(); strings.Contains(text, "reconciled") || !strings.Contains(text, "sub-path:     not found") {
		t.Errorf("scan text claims a reconcile or hides the missing sub-path:\n%s", text)
	}
}

// TestScanResultSaysTheRootWasUnreachable: a scan of a root that was not there names it
// in both outputs with the reason, so an unmounted drive does not read as an empty
// library, and one root of several is told apart from the others. A root that stands
// empty says how many files the catalog knows there and how to reconcile a library
// emptied on purpose.
func TestScanResultSaysTheRootWasUnreachable(t *testing.T) {
	t.Parallel()
	runs := []scan.Result{
		{LibraryName: "/mnt/music", RootUnreachable: true, RootReason: model.RootGone, WalkErrors: 1},
		{LibraryPID: "L2", LibraryName: "/mnt/usb", RootUnreachable: true, RootReason: model.RootEmpty, MissingHeld: 120},
		{LibraryName: "/srv/books"},
	}
	render := func(asJSON bool) string {
		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		total := scan.Result{RootUnreachable: true, WalkErrors: 1, MissingHeld: 120}
		if err := renderScanResult(cmd, &globals{jsonOut: asJSON}, "J1", total, runs); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	text := render(false)
	for _, want := range []string{"/mnt/music is not reachable: it is not there", "/mnt/usb is not reachable: its folder is empty where the catalog knows 120 files",
		"waxbin scan --library L2 --reconcile-deletions"} {
		if !strings.Contains(text, want) {
			t.Errorf("scan text lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "/srv/books") {
		t.Errorf("scan text names the root it reached:\n%s", text)
	}
	var env struct {
		Data struct {
			RootUnreachable  bool              `json:"rootUnreachable"`
			MissingHeld      int               `json:"missingHeld"`
			UnreachableRoots []unreachableRoot `json:"unreachableRoots"`
		} `json:"data"`
	}
	want := []unreachableRoot{{"/mnt/music", "gone"}, {"/mnt/usb", "empty"}}
	if err := json.Unmarshal([]byte(render(true)), &env); err != nil || !env.Data.RootUnreachable || env.Data.MissingHeld != 120 ||
		!slices.Equal(env.Data.UnreachableRoots, want) {
		t.Errorf("scan json = %+v (err %v), want %v named with their reasons and 120 held", env, err, want)
	}
}

// TestScanResultCountsWhatTheGateHeld: a scan the survival gate held says how many files
// it kept under which root, and how to mark them missing when they were deleted.
func TestScanResultCountsWhatTheGateHeld(t *testing.T) {
	t.Parallel()
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	runs := []scan.Result{{LibraryPID: "L1", LibraryName: "/srv/music", MissingHeld: 7}, {LibraryName: "/srv/books"}}
	if err := renderScanResult(cmd, &globals{}, "J1", scan.Result{MissingHeld: 7}, runs); err != nil {
		t.Fatal(err)
	}
	text := buf.String()
	if !strings.Contains(text, "7 files under /srv/music") || !strings.Contains(text, "waxbin scan --library L1 --reconcile-deletions") || strings.Contains(text, "/srv/books") {
		t.Errorf("scan text does not count the held files under their root alone:\n%s", text)
	}
}

// TestScanResultCountsGoneParts: a scan that found a book short of a part says so in both
// outputs, since the book stays and nothing else tells of the file.
func TestScanResultCountsGoneParts(t *testing.T) {
	t.Parallel()
	render := func(asJSON bool, res scan.Result) string {
		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		if err := renderScanResult(cmd, &globals{jsonOut: asJSON}, "J1", res, nil); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	if out := render(false, scan.Result{PartsGone: 2}); !strings.Contains(out, "parts gone:   2") {
		t.Errorf("scan text does not count the gone parts:\n%s", out)
	}
	if out := render(false, scan.Result{}); strings.Contains(out, "parts gone") {
		t.Errorf("a scan that met none says:\n%s", out)
	}
	var env struct {
		Data struct {
			PartsGone int `json:"partsGone"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(render(true, scan.Result{PartsGone: 2})), &env); err != nil || env.Data.PartsGone != 2 {
		t.Errorf("scan json = %+v (err %v), want partsGone 2", env, err)
	}
}

// TestScanResultCountsArtistPictures: a scan that took pictures from artists' folders says so
// in both outputs, since no item changed to tell of it.
func TestScanResultCountsArtistPictures(t *testing.T) {
	t.Parallel()
	render := func(asJSON bool, res scan.Result) string {
		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		if err := renderScanResult(cmd, &globals{jsonOut: asJSON}, "J1", res, nil); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	if out := render(false, scan.Result{ArtistArt: 2}); !strings.Contains(out, "artist art:   2") {
		t.Errorf("scan text does not count the artists' pictures:\n%s", out)
	}
	if out := render(false, scan.Result{}); strings.Contains(out, "artist art") {
		t.Errorf("a scan that moved none says:\n%s", out)
	}
	var env struct {
		Data struct {
			ArtistArt int `json:"artistArt"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(render(true, scan.Result{ArtistArt: 2})), &env); err != nil || env.Data.ArtistArt != 2 {
		t.Errorf("scan json = %+v (err %v), want artistArt 2", env, err)
	}
}

// TestScanResultCarriesTheFoldMap: a scan that changed items' identities says so: the
// JSON maps each, and the text counts them.
func TestScanResultCarriesTheFoldMap(t *testing.T) {
	t.Parallel()
	res := scan.Result{Converted: []model.PID{"BOOK"}, Absorbed: map[model.PID]model.PID{"T2": "BOOK"},
		Created: map[model.PID]model.PID{"T9": "OLD"}}
	render := func(asJSON bool) string {
		cmd := &cobra.Command{}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		if err := renderScanResult(cmd, &globals{jsonOut: asJSON}, "J1", res, nil); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	text := render(false)
	for _, want := range []string{"converted:    1", "absorbed:     1", "split off:    1"} {
		if !strings.Contains(text, want) {
			t.Errorf("scan text lacks %q:\n%s", want, text)
		}
	}
	var env struct {
		Data struct {
			Converted []string          `json:"converted"`
			Absorbed  map[string]string `json:"absorbed"`
			Created   map[string]string `json:"created"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(render(true)), &env); err != nil || len(env.Data.Converted) != 1 ||
		env.Data.Absorbed["T2"] != "BOOK" || env.Data.Created["T9"] != "OLD" {
		t.Errorf("scan json = %+v (err %v)", env.Data, err)
	}
}
