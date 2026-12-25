package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/scan"
	"github.com/spf13/cobra"
)

// TestRebuildResultCarriesLinks: a rebuild's tally counts the links its scans did not
// follow, as the scan command's does.
func TestRebuildResultCarriesLinks(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(scanResultJSON(&waxbin.ScanResult{Total: scan.Result{Links: 2}}))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Links int `json:"links"`
	}
	if err := json.Unmarshal(b, &got); err != nil || got.Links != 2 {
		t.Errorf("rebuild json = %s (err %v), want links 2", b, err)
	}
}

// TestRebuildResultSaysWhyARootWasOutOfReach: a rebuild names a root it could not reach
// with the reason, and counts what the survival gate held, as the scan command does.
func TestRebuildResultSaysWhyARootWasOutOfReach(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(scanResultJSON(&waxbin.ScanResult{
		Total: scan.Result{RootUnreachable: true, MissingHeld: 3},
		Runs:  []scan.Result{{LibraryName: "/mnt/music", RootUnreachable: true, RootReason: model.RootEmpty, MissingHeld: 3}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		MissingHeld      int               `json:"missingHeld"`
		UnreachableRoots []unreachableRoot `json:"unreachableRoots"`
	}
	if err := json.Unmarshal(b, &got); err != nil || got.MissingHeld != 3 || len(got.UnreachableRoots) != 1 ||
		got.UnreachableRoots[0] != (unreachableRoot{"/mnt/music", "empty"}) {
		t.Errorf("rebuild json = %s (err %v), want the root named as empty and 3 held", b, err)
	}
}

// TestRebuildResultSaysWhatTheGateHeld: a rebuild's text counts what the survival gate
// held under a root, and says how to reconcile a root that stands empty, as a scan's does.
func TestRebuildResultSaysWhatTheGateHeld(t *testing.T) {
	t.Parallel()
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	res := &waxbin.ScanResult{Total: scan.Result{RootUnreachable: true, MissingHeld: 10}, Runs: []scan.Result{
		{LibraryPID: "L1", LibraryName: "/mnt/usb", RootUnreachable: true, RootReason: model.RootEmpty, MissingHeld: 3},
		{LibraryPID: "L2", LibraryName: "/srv/music", MissingHeld: 7},
	}}
	if err := renderRebuildResult(cmd, &globals{}, res); err != nil {
		t.Fatal(err)
	}
	text := buf.String()
	for _, want := range []string{"waxbin scan --library L1 --reconcile-deletions", "7 files under /srv/music", "waxbin scan --library L2 --reconcile-deletions"} {
		if !strings.Contains(text, want) {
			t.Errorf("rebuild text lacks %q:\n%s", want, text)
		}
	}
}
