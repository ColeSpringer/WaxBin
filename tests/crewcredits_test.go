package tests

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
)

// creditedAs lists an item's credits as an edit names them, "role: Name (instrument)".
func creditedAs(t *testing.T, ctx context.Context, lib *waxbin.Library, pid model.PID) []string {
	t.Helper()
	credits, err := lib.Credits(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range credits {
		out = append(out, string(c.Role)+": "+c.Credited())
	}
	return out
}

// picardSong is an MP3 with the relationships of its recording, as Picard tags one.
func picardSong(title string, seed byte) []byte {
	return testaudio.BuildMP3Lists(4, testaudio.AudioWithSeed(seed),
		testaudio.ListFrame{ID: "TIT2", Values: []string{title}},
		testaudio.ListFrame{ID: "TPE1", Values: []string{"The Band"}},
		testaudio.ListFrame{ID: "TALB", Values: []string{"Record"}},
		testaudio.ListFrame{ID: "TCOM", Values: []string{"Com Poser"}},
		testaudio.ListFrame{ID: "TIPL", Values: []string{"producer", "Pro Ducer", "producer", "Jimmy Jam & Terry Lewis", "engineer", "Engie Neer"}},
		testaudio.ListFrame{ID: "TMCL", Values: []string{"guitar", "Gui Tarist", "lead vocals", "Gui Tarist", "drums", "Drum Mer"}})
}

// TestAHostFillsOnlyTheCreditsAFileLeavesOpen: whoever a file names behind its song is credited by
// the scan, on the file's word, so a host that fills in what is missing sees what is not. What it
// fills stays until the file says who it was.
func TestAHostFillsOnlyTheCreditsAFileLeavesOpen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "The Band", "Record", "1.mp3")
	writeFile(t, path, picardSong("Song", 1))
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "Song")
	stated := []string{"artist: The Band", "composer: Com Poser", "engineer: Engie Neer", "performer: Gui Tarist (guitar, lead vocals)",
		"performer: Drum Mer (drums)", "producer: Pro Ducer", "producer: Jimmy Jam & Terry Lewis"}
	want := func(when string, credits ...string) {
		t.Helper()
		if got := creditedAs(t, ctx, lib, pid); !slices.Equal(got, credits) {
			t.Errorf("%s: credits\n got %q\nwant %q", when, got, credits)
		}
		verifyClean(t, ctx, lib)
	}
	want("scanned", stated...)
	if prov, err := lib.Provenance(ctx, pid); err != nil || len(prov) != 0 {
		t.Errorf("provenance = %+v (err %v), want none: every credit is the file's word", prov, err)
	}

	credits, err := lib.Credits(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	for role, names := range map[model.ContributorRole][]string{model.RoleProducer: {"Somebody Else"}, model.RoleLyricist: {"Lyra Cist"}} {
		if slices.ContainsFunc(credits, func(c model.Contributor) bool { return c.Role == role }) {
			continue
		}
		if _, _, err := lib.SetCredits(ctx, pid, role, names, waxbin.CreditEditOptions{Source: model.SourceEnrichment, Provider: "host", Lock: model.LockUnchanged}); err != nil {
			t.Fatal(err)
		}
	}
	filled := slices.Insert(slices.Clone(stated), 3, "lyricist: Lyra Cist")
	want("filled in", filled...)

	// A scan that reads the file again changes nothing, and announces nothing.
	seq, err := lib.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatal(err)
	}
	want("read again", filled...)
	changes, err := lib.Changes(ctx, seq)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range changes {
		if c.EntityType != "job" {
			t.Errorf("a forced scan of the same file announced %+v", c)
		}
	}

	tagFile(t, ctx, path, [][]string{{"LYRICIST", "The Real One"}, {"ENGINEER"}})
	scanLib(t, ctx, lib)
	retagged := slices.DeleteFunc(slices.Clone(stated), func(c string) bool { return c == "engineer: Engie Neer" })
	want("retagged", slices.Insert(retagged, 2, "lyricist: The Real One")...)

	n, err := lib.Count(ctx, query.New(query.EntityTracks).Where("producer", query.OpIs, "jimmy jam & terry lewis").Build(), "")
	if err != nil || n != 1 {
		t.Errorf("a rule on the producer counts %d (err %v), want the song", n, err)
	}
	res, err := lib.Search(ctx, "gui tar", read.SearchOptions{})
	if err != nil || len(res.Artists) == 0 || res.Artists[0].Title != "Gui Tarist" || len(res.Tracks) != 1 {
		t.Errorf("a search for the guitarist = %+v (err %v), want them and the song", res, err)
	}
}

// TestACreditSetBackLeavesTheFileAsItWas: a review credits a song to other people with write-back
// and is undone, each credit set back to what it was. The file's tags are those it came with,
// whichever tag of its format they were in.
func TestACreditSetBackLeavesTheFileAsItWas(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, name := range []string{"picard.mp3", "song.flac", "song.m4a"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var l creditedLibrary
			if name == "picard.mp3" {
				root := t.TempDir()
				l = creditedLibrary{db: filepath.Join(t.TempDir(), "catalog.db"), path: filepath.Join(root, "song", name)}
				writeFile(t, l.path, picardSong("Song", 1))
				tagFile(t, ctx, l.path, [][]string{{"CONDUCTOR", "Con Ductor", "Second Baton"}, {"REMIXER", "Remy Xer", "Ree Mix"}})
				l.lib = openManaged(t, ctx, l.db, root)
				scanLib(t, ctx, l.lib)
				l.item = itemPIDByTitle(t, ctx, l.lib, "Song")
			} else {
				l = newCreditedLibrary(t, ctx, name, [][]string{{"ARTIST", "The Band"}, {"COMPOSER", "Com Poser"}, {"ENGINEER", "Engie Neer"},
					{"CONDUCTOR", "Con Ductor", "Second Baton"}, {"REMIXER", "Remy Xer", "Ree Mix"},
					{"PRODUCER", "Pro Ducer", "Jimmy Jam & Terry Lewis"}, {"PERFORMER", "Gui Tarist (guitar)", "Gui Tarist (lead vocals)", "Drum Mer (drums)"}})
			}
			before, credited := allTags(t, ctx, l.path), creditedAs(t, ctx, l.lib, l.item)
			was := map[model.ContributorRole][]string{}
			credits, err := l.lib.Credits(ctx, l.item)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range credits {
				was[c.Role] = append(was[c.Role], c.Credited())
			}
			opts := waxbin.CreditEditOptions{WriteBack: true, Lock: model.LockUnchanged}
			set := func(role model.ContributorRole, names ...string) {
				t.Helper()
				if _, _, err := l.lib.SetCredits(ctx, l.item, role, names, opts); err != nil {
					t.Fatal(err)
				}
			}
			unchanged := func(when string) {
				t.Helper()
				if after := allTags(t, ctx, l.path); !reflect.DeepEqual(after, before) {
					t.Errorf("%s: tags\n  are %q\n were %q", when, after, before)
				}
				if got := creditedAs(t, ctx, l.lib, l.item); !slices.Equal(got, credited) {
					t.Errorf("%s: credits\n  are %q\n were %q", when, got, credited)
				}
				if owed := owedFields(t, ctx, l.db, l.item); owed != "" {
					t.Errorf("%s: the file is owed %s", when, owed)
				}
				verifyClean(t, ctx, l.lib)
			}
			roles := []model.ContributorRole{model.RoleProducer, model.RoleEngineer, model.RoleConductor, model.RoleRemixer, model.RolePerformer}
			for _, role := range roles {
				set(role, "Else (bass)")
			}
			if got := fileTags(t, ctx, l.path).Credits[model.RolePerformer]; !slices.Equal(got, []string{"Else (bass)"}) {
				t.Errorf("performers on disk = %q", got)
			}
			for _, role := range roles {
				set(role, was[role]...)
			}
			unchanged("credited back")
			set(model.RolePerformer, was[model.RolePerformer][0], "Drum Mer (drums, bells)")
			set(model.RolePerformer, was[model.RolePerformer]...)
			unchanged("an instrument taken off again")
		})
	}
}

// TestANameWithASlashGivenByHandStands: a tag of one value with a slash in it reads as two people, and
// somebody who credits the song to the one it is has that stand, with the file owing nothing, for as
// long as the file says the name.
func TestANameWithASlashGivenByHandStands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, lock := range []model.LockChange{model.LockUnchanged, model.LockOn} {
		l := newCreditedLibrary(t, ctx, "song.flac", [][]string{{"ARTIST", "The Band"}, {"WRITER", "Lennon/McCartney"}})
		want := func(when, owed string, credits ...string) {
			t.Helper()
			if got := creditedAs(t, ctx, l.lib, l.item); !slices.Equal(got, credits) {
				t.Errorf("%v, %s: credits %q, want %q", lock, when, got, credits)
			}
			if got := owedFields(t, ctx, l.db, l.item); got != owed {
				t.Errorf("%v, %s: the file is owed %q, want %q", lock, when, got, owed)
			}
		}
		want("scanned", "", "artist: The Band", "writer: Lennon", "writer: McCartney")
		opts := waxbin.CreditEditOptions{WriteBack: true, Lock: lock}
		for role, names := range map[model.ContributorRole][]string{model.RoleWriter: {"Lennon/McCartney"}, model.RoleConductor: {"AC/DC", "Bob"}} {
			if _, _, err := l.lib.SetCredits(ctx, l.item, role, names, opts); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := l.lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
			t.Fatal(err)
		}
		want("read again", "", "artist: The Band", "conductor: AC/DC", "conductor: Bob", "writer: Lennon/McCartney")

		tagFile(t, ctx, l.path, [][]string{{"WRITER"}}) // an edit to the two alone leaves the file, which names them
		tagFile(t, ctx, l.path, [][]string{{"WRITER", "Lennon", "McCartney"}})
		scanLib(t, ctx, l.lib)
		if lock == model.LockOn {
			want("two in the file", "credit.writer", "artist: The Band", "conductor: AC/DC", "conductor: Bob", "writer: Lennon/McCartney")
		} else {
			want("two in the file", "", "artist: The Band", "conductor: AC/DC", "conductor: Bob", "writer: Lennon", "writer: McCartney")
		}
		verifyClean(t, ctx, l.lib)
	}
}

// TestADeletedSongComesBackWithItsCredits: a song in the trash keeps whom it credits.
func TestADeletedSongComesBackWithItsCredits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "1.mp3"), picardSong("Song", 1))
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "Song")
	if _, _, err := lib.SetCredits(ctx, pid, model.RoleMixer, []string{"By Hand"}, waxbin.CreditEditOptions{Lock: model.LockOn}); err != nil {
		t.Fatal(err)
	}
	was := creditedAs(t, ctx, lib, pid)
	trashOne(t, ctx, lib, pid, model.DeleteTrash)
	entries, err := lib.Trash(ctx, false, 0)
	if err != nil || len(entries) != 1 {
		t.Fatalf("trash = %+v (err %v), want the song", entries, err)
	}
	if err := lib.RestoreTrash(ctx, entries[0].PID); err != nil {
		t.Fatal(err)
	}
	if got := creditedAs(t, ctx, lib, pid); !slices.Equal(got, was) || !slices.Contains(was, "mixer: By Hand") {
		t.Errorf("credits\n  are %q\n were %q", got, was)
	}
	verifyClean(t, ctx, lib)
}
