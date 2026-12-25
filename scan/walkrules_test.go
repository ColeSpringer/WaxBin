package scan

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/waxerr"
)

// readRules answers PassedOver from WalkRules alone, as a client in another language does.
func readRules(r WalkRuleSet, name string, dir bool) bool {
	name = strings.ToLower(name)
	if slices.Contains(r.Litter, name) || slices.ContainsFunc(r.LitterPrefixes, func(p string) bool { return strings.HasPrefix(name, p) }) {
		return true
	}
	return dir && (name == r.Trash || slices.Contains(r.Folders, name) ||
		slices.ContainsFunc(r.FolderPatterns, func(p string) bool { return regexp.MustCompile(p).MatchString(name) }))
}

// TestWalkRulesReadAsPassedOver: the names a scan passes over, given as data for a host's
// folder picker, say of every name they list, in any case, and of the names a library uses
// what the scan's own rule says, as a folder and as a file.
func TestWalkRulesReadAsPassedOver(t *testing.T) {
	t.Parallel()
	rules := WalkRules()
	for _, c := range []struct {
		name         string
		folder, file bool // passed over as one
	}{
		{".DS_Store", true, true}, {"Thumbs.db", true, true}, {"@eaDir", true, true}, {".AppleDouble", true, true}, {"._01.mp3", true, true},
		{"#recycle", true, false}, {"$RECYCLE.BIN", true, false}, {".stversions", true, false}, {"lost+found", true, false},
		{".Trash-1000", true, false}, {".Trash-", false, false}, {".Trash-me", false, false}, {".Trash-1000-old", false, false},
		{".waxbin-trash", true, false}, {".WAXBIN-Trash", true, false},
		{"Album", false, false}, {"Recycle", false, false}, {"01.mp3", false, false}, {".hidden", false, false},
	} {
		if got := PassedOver(c.name, true); got != c.folder {
			t.Errorf("PassedOver(%q, folder) = %v, want %v", c.name, got, c.folder)
		}
		if got := PassedOver(c.name, false); got != c.file {
			t.Errorf("PassedOver(%q, file) = %v, want %v", c.name, got, c.file)
		}
		for _, dir := range []bool{true, false} {
			if got := readRules(rules, c.name, dir); got != PassedOver(c.name, dir) {
				t.Errorf("the rules say %v of %q (folder %v), the scan %v", got, c.name, dir, !got)
			}
		}
	}
	listed := slices.Concat(rules.Litter, rules.Folders, []string{rules.Trash})
	for _, p := range rules.LitterPrefixes {
		listed = append(listed, p+"x")
	}
	if len(rules.Litter) == 0 || len(rules.LitterPrefixes) == 0 || len(rules.Folders) == 0 || len(rules.FolderPatterns) == 0 || rules.Trash == "" {
		t.Fatalf("rules = %+v, want every list filled", rules)
	}
	for _, name := range listed {
		if name != strings.ToLower(name) {
			t.Errorf("%q is not in lower case, as a reader compares it", name)
		}
		for _, spelled := range []string{name, strings.ToUpper(name)} {
			for _, dir := range []bool{true, false} {
				if got := readRules(rules, spelled, dir); got != PassedOver(spelled, dir) || dir && !got {
					t.Errorf("the rules say %v of %q (folder %v), the scan %v", got, spelled, dir, PassedOver(spelled, dir))
				}
			}
		}
	}
	rules.Litter[0], rules.Folders[0] = "changed", "changed"
	if again := WalkRules(); again.Litter[0] == "changed" || again.Folders[0] == "changed" {
		t.Error("a caller's change reached the scan's own lists")
	}
}

// TestScanRefusesASubPathThatIsPassedOver: a sub-path that is, or lies below, a folder no walk
// goes into is refused by name. A walk starting there would never meet the skip, so what a
// NAS keeps of deleted songs would be cataloged until the next whole scan.
func TestScanRefusesASubPathThatIsPassedOver(t *testing.T) {
	t.Parallel()
	_, lib, sc, _, root := fastPathFixture(t)
	writeMP3(t, filepath.Join(root, "#recycle", "Album", "1.mp3"), "Deleted", 1)
	writeMP3(t, filepath.Join(root, "Album", "2.mp3"), "Kept", 2)
	for _, sub := range []string{"#recycle", filepath.Join("#recycle", "Album"), filepath.Join(root, "#Recycle", "Album"), filepath.Join("Album", "@eaDir")} {
		_, err := sc.Scan(context.Background(), Request{Library: lib, SubPath: sub}, nil)
		if !waxerr.Is(err, waxerr.CodeInvalid) || !strings.Contains(err.Error(), "passes over") {
			t.Errorf("scan of %s = %v, want CodeInvalid saying a scan passes it over", sub, err)
		}
	}
	if r := scanAll(t, sc, lib, false); r.ItemsCreated != 1 || r.Missing != 0 {
		t.Errorf("whole scan = %+v, want the one song outside the bin, and none it had taken from there", r)
	}
}
