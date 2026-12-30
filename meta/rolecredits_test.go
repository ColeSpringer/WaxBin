package meta

import (
	"bytes"
	"context"
	"maps"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
)

// everyCredit is a song's credits, one of each role and two producers, with a guitarist who sings.
var everyCredit = map[model.ContributorRole][]string{
	model.RoleLyricist:  {"Lyra Cist"},
	model.RoleWriter:    {"Wri Ter"},
	model.RoleArranger:  {"Arr Anger"},
	model.RoleConductor: {"Con Ductor"},
	model.RolePerformer: {"Gui Tarist (guitar, lead vocals)", "Drum Mer (drums (drum set))"},
	model.RoleProducer:  {"Pro Ducer", "Jimmy Jam & Terry Lewis"},
	model.RoleEngineer:  {"Engie Neer"},
	model.RoleMixer:     {"Mix Er"},
	model.RoleDJMixer:   {"Dee Jay"},
	model.RoleRemixer:   {"Remy Xer"},
}

func readFile(t *testing.T, path string) *FileMeta {
	t.Helper()
	fm, err := NewReader().Read(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	return fm
}

func wantCredits(t *testing.T, what string, got, want map[model.ContributorRole][]string) {
	t.Helper()
	if !maps.EqualFunc(got, want, func(a, b []string) bool { return slices.Equal(a, b) }) {
		t.Errorf("%s: credits\n got %q\nwant %q", what, got, want)
	}
}

// picardMP3 is a song as Picard tags an MP3 with the relationships of its recording.
func picardMP3() []byte {
	return testaudio.BuildMP3Lists(4, testaudio.DefaultAudio(),
		testaudio.ListFrame{ID: "TIT2", Values: []string{"Song"}},
		testaudio.ListFrame{ID: "TPE1", Values: []string{"The Band"}},
		testaudio.ListFrame{ID: "TEXT", Values: []string{"Lyra Cist"}},
		testaudio.ListFrame{ID: "TPE3", Values: []string{"Con Ductor"}},
		testaudio.ListFrame{ID: "TPE4", Values: []string{"Remy Xer"}},
		testaudio.ListFrame{ID: "TXXX", Values: []string{"Writer", "Wri Ter"}},
		testaudio.ListFrame{ID: "TIPL", Values: []string{"producer", "Pro Ducer", "producer", "Jimmy Jam & Terry Lewis",
			"engineer", "Engie Neer", "mix", "Mix Er", "arranger", "Arr Anger", "DJ-mix", "Dee Jay"}},
		testaudio.ListFrame{ID: "TMCL", Values: []string{"guitar", "Gui Tarist", "drums (drum set)", "Drum Mer", "lead vocals", "Gui Tarist"}})
}

// TestReadsTheCreditsAFileStates reads each role from the tag it has in the formats Picard writes,
// and from the ones a write-back puts it in.
func TestReadsTheCreditsAFileStates(t *testing.T) {
	t.Parallel()
	fm := readFile(t, writeTemp(t, "picard.mp3", picardMP3()))
	wantCredits(t, "ID3v2.4", fm.Tags.Credits, everyCredit)
	if len(fm.Tags.Custom) != 0 {
		t.Errorf("custom tags = %v, want none: the musicians are a credit", fm.Tags.Custom)
	}

	// Two of a role are one value in an ID3v2.3 tag, which has no separator of its own.
	fm = readFile(t, writeTemp(t, "v23.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Artist: "The Band",
		TXXX: []testaudio.TXXXFrame{{Desc: "Writer", Value: "Wri Ter/Second Writer"}, {Desc: "PRODUCER", Value: "-"}}})))
	wantCredits(t, "ID3v2.3", fm.Tags.Credits, map[model.ContributorRole][]string{model.RoleWriter: {"Wri Ter", "Second Writer"}})

	// beets joined its lyricists with commas until 2.9.
	fm = readFile(t, writeTemp(t, "beets.mp3", testaudio.BuildMP3Lists(4, testaudio.DefaultAudio(), testaudio.ListFrame{ID: "TPE1", Values: []string{"The Beatles"}},
		testaudio.ListFrame{ID: "TEXT", Values: []string{"John Lennon, Paul McCartney"}})))
	wantCredits(t, "beets", fm.Tags.Credits, map[model.ContributorRole][]string{model.RoleLyricist: {"John Lennon", "Paul McCartney"}})

	// A band that produced its own record is one name.
	fm = readFile(t, writeTemp(t, "band.mp3", testaudio.BuildMP3Lists(4, testaudio.DefaultAudio(), testaudio.ListFrame{ID: "TPE1", Values: []string{"AC/DC"}},
		testaudio.ListFrame{ID: "TIPL", Values: []string{"producer", "AC/DC", "engineer", "Tony Platt"}}, testaudio.ListFrame{ID: "TEXT", Values: []string{"Young/Scott"}})))
	wantCredits(t, "a band's own", fm.Tags.Credits, map[model.ContributorRole][]string{model.RoleProducer: {"AC/DC"}, model.RoleEngineer: {"Tony Platt"},
		model.RoleLyricist: {"Young", "Scott"}})

	if fm = readFile(t, writeTemp(t, "bare.mp3", testaudio.BuildMP3("Song", "The Band", "Record", 1))); fm.Tags.Credits != nil {
		t.Errorf("credits of a song that states none = %v", fm.Tags.Credits)
	}

	sig := testaudio.ReferenceSignal(8000, time.Second)
	for name, data := range map[string][]byte{
		"a.flac": testaudio.EncodeAs(t, "flac", "", 8000, sig),
		"a.mp3":  testaudio.EncodeAs(t, "mp3", "", 8000, sig),
		"a.m4a":  testaudio.Fixture(t, "sample.m4a"),
		"a.mpc":  testaudio.Fixture(t, "ref-2s-sv7.mpc"),
	} {
		path := writeTemp(t, name, data)
		creditFile(t, path, everyCredit)
		wantCredits(t, name, readFile(t, path).Tags.Credits, everyCredit)
	}
}

// TestCreditsTheTagLibraryLeavesInTheirSecondTag holds the second tags to what WaxLabel gives for the
// files Picard writes (docs/upstream-requests.md). Once it reads one of these under the role's own
// key, that second tag can go.
func TestCreditsTheTagLibraryLeavesInTheirSecondTag(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		what, name string
		data       []byte
		key        tag.Key
	}{
		{"the TMCL of ID3v2.4", "a.mp3", picardMP3(), tag.Performer},
		{"the IPLS of ID3v2.3", "b.mp3", testaudio.BuildMP3Lists(3, testaudio.DefaultAudio(), testaudio.ListFrame{ID: "TIT2", Values: []string{"Song"}},
			testaudio.ListFrame{ID: "IPLS", Values: []string{"producer", "Pro Ducer", "guitar", "Gui Tarist"}}), tag.Performer},
		{"the MixArtist of APEv2", "a.mpc", slices.Concat(testaudio.Fixture(t, "ref-2s-sv7.mpc"),
			testaudio.APEv2Tag(testaudio.APEv2Item("MixArtist", false, []byte("Remy Xer")))), tag.Remixer},
	} {
		doc, err := waxlabel.ParseFile(context.Background(), writeTemp(t, c.name, c.data))
		if err != nil {
			t.Fatalf("%s: %v", c.what, err)
		}
		if held, _ := doc.Get(c.key); len(held) != 0 {
			t.Errorf("%s: %s = %q, which WaxLabel used to leave out", c.what, c.key, held)
		}
		if producers, _ := doc.Get(tag.Producer); c.key == tag.Performer && !slices.Contains(producers, "Pro Ducer") {
			t.Errorf("%s: PRODUCER = %q, want the producer of the same tag", c.what, producers)
		}
	}
}

// creditFile writes credits into a file as a credit edit does.
func creditFile(t *testing.T, path string, credits map[model.ContributorRole][]string) *WriteResult {
	t.Helper()
	var edits []TagEdit
	for role, names := range credits {
		key, ok := RoleTagKey(role)
		if !ok {
			t.Fatalf("no tag for %s", role)
		}
		edits = append(edits, CreditEdit(key, names))
	}
	res, err := NewWriter().Apply(context.Background(), path, edits)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range res.Warnings {
		if w.Unrepresented {
			t.Errorf("%s: %+v", path, w)
		}
	}
	return res
}

// TestReadsTheRemixerPicardGivesAnAPETag: Picard names a remixer MixArtist in the APEv2 tag of a
// Musepack, WavPack or Monkey's Audio file. The credit is in one place once it is written.
func TestReadsTheRemixerPicardGivesAnAPETag(t *testing.T) {
	t.Parallel()
	path := writeTemp(t, "a.mpc", slices.Concat(testaudio.Fixture(t, "ref-2s-sv7.mpc"),
		testaudio.APEv2Tag(testaudio.APEv2Item("Title", false, []byte("Song")), testaudio.APEv2Item("MixArtist", false, []byte("Remy Xer")))))
	fm := readFile(t, path)
	wantCredits(t, "MixArtist", fm.Tags.Credits, map[model.ContributorRole][]string{model.RoleRemixer: {"Remy Xer"}})
	if len(fm.Tags.Custom) != 0 {
		t.Errorf("custom tags = %v, want none", fm.Tags.Custom)
	}
	if res := creditFile(t, path, map[model.ContributorRole][]string{model.RoleRemixer: {"Remy Xer"}}); res.Changed {
		t.Error("a credit the file states was written again")
	}
	creditFile(t, path, map[model.ContributorRole][]string{model.RoleRemixer: {"Else"}})
	if got, want := keysHeld(t, path, tag.Remixer, mixArtistKey), []tag.Key{tag.Remixer}; !slices.Equal(got, want) {
		t.Errorf("the remixer is in %v, want %v", got, want)
	}
	wantCredits(t, "after an edit", readFile(t, path).Tags.Credits, map[model.ContributorRole][]string{model.RoleRemixer: {"Else"}})
}

// keysHeld is which of keys a file holds a value under.
func keysHeld(t *testing.T, path string, keys ...tag.Key) []tag.Key {
	t.Helper()
	doc, err := waxlabel.ParseFile(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(keys, func(k tag.Key) bool { v, _ := doc.Get(k); return len(v) == 0 })
}

// TestAnMP3TaggedAPEv2AloneNamesItsCrew: the tag foobar2000 can write an MP3, which is no ID3 tag,
// fills the credits as it does the composer.
func TestAnMP3TaggedAPEv2AloneNamesItsCrew(t *testing.T) {
	t.Parallel()
	fm := readFile(t, writeTemp(t, "a.mp3", slices.Concat(testaudio.DefaultAudio(),
		testaudio.APEv2Tag(testaudio.APEv2Item("Title", false, []byte("Song")), testaudio.APEv2Item("Producer", false, []byte("Pro Ducer"))))))
	wantCredits(t, "APEv2", fm.Tags.Credits, map[model.ContributorRole][]string{model.RoleProducer: {"Pro Ducer"}})
	if d := findDiag(fm, model.DiagLegacyOnlyTags); d == nil {
		t.Error("nothing says the producer came of a legacy tag")
	}
}

// TestAPerformerEditKeepsTheMusiciansWhereTheyAre: the performers of a file go back in the tag it
// keeps them in, one to an instrument, and a save of the same ones leaves the file as it is.
func TestAPerformerEditKeepsTheMusiciansWhereTheyAre(t *testing.T) {
	t.Parallel()
	performers := func(names ...string) map[model.ContributorRole][]string {
		return map[model.ContributorRole][]string{model.RolePerformer: names}
	}
	mp3 := writeTemp(t, "a.mp3", picardMP3())
	// foobar2000 writes performers of its own beside the ones Picard left.
	both := writeTemp(t, "b.mp3", testaudio.BuildMP3Lists(4, testaudio.DefaultAudio(), testaudio.ListFrame{ID: "TMCL", Values: []string{"guitar", "Else"}},
		testaudio.ListFrame{ID: "TXXX", Values: []string{"PERFORMER", "Gui Tarist (guitar, lead vocals)", "Drum Mer (drums (drum set))"}}))
	flac := writeTemp(t, "a.flac", testaudio.EncodeAs(t, "flac", "", 8000, testaudio.ReferenceSignal(8000, time.Second)))
	if _, err := NewWriter().Apply(context.Background(), flac, []TagEdit{{Key: "PERFORMER",
		Values: []string{"Gui Tarist (guitar)", "Drum Mer (drums (drum set))", "Gui Tarist (lead vocals)"}}}); err != nil {
		t.Fatal(err)
	}
	// ffmpeg makes a comment of the first word of the list in a FLAC it converts an MP3 to.
	converted := writeTemp(t, "converted.flac", testaudio.EncodeAs(t, "flac", "", 8000, testaudio.ReferenceSignal(8000, time.Second)))
	if _, err := NewWriter().Apply(context.Background(), converted, []TagEdit{{Key: "TMCL", Values: []string{"guitar"}},
		{Key: "PERFORMER", Values: []string{"Gui Tarist (guitar)", "Drum Mer (drums (drum set))", "Gui Tarist (lead vocals)"}}}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path string
		in   tag.Key
		want []string // the values once somebody who plays nothing named is added
	}{
		{mp3, musiciansKey, []string{"guitar", "Gui Tarist", "lead vocals", "Gui Tarist", "drums (drum set)", "Drum Mer", "performer", "New Comer"}},
		{both, musiciansKey, []string{"guitar", "Gui Tarist", "lead vocals", "Gui Tarist", "drums (drum set)", "Drum Mer", "performer", "New Comer"}},
		{flac, tag.Performer, []string{"Gui Tarist (guitar)", "Gui Tarist (lead vocals)", "Drum Mer (drums (drum set))", "New Comer"}},
		{converted, tag.Performer, []string{"Gui Tarist (guitar)", "Gui Tarist (lead vocals)", "Drum Mer (drums (drum set))", "New Comer"}},
	} {
		was, err := os.ReadFile(c.path)
		if err != nil {
			t.Fatal(err)
		}
		held := everyCredit[model.RolePerformer]
		if res := creditFile(t, c.path, performers(held...)); res.Changed {
			t.Errorf("%s: the same performers were written again", c.path)
		}
		if is, err := os.ReadFile(c.path); err != nil || !bytes.Equal(was, is) {
			t.Errorf("%s: the file changed (err %v)", c.path, err)
		}
		creditFile(t, c.path, performers(append(slices.Clone(held), "New Comer")...))
		doc, err := waxlabel.ParseFile(context.Background(), c.path)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := doc.Get(c.in); !slices.Equal(got, c.want) {
			t.Errorf("%s: %s = %q, want %q", c.path, c.in, got, c.want)
		}
		if got := keysHeld(t, c.path, tag.Performer, musiciansKey); !slices.Equal(got, []tag.Key{c.in}) {
			t.Errorf("%s: the performers are in %v, want %s alone", c.path, got, c.in)
		}
		creditFile(t, c.path, performers())
		if got := keysHeld(t, c.path, tag.Performer, musiciansKey); len(got) != 0 {
			t.Errorf("%s: a cleared credit is still in %v", c.path, got)
		}
	}
	// Nothing else of the MP3's went with them.
	want := maps.Clone(everyCredit)
	delete(want, model.RolePerformer)
	wantCredits(t, "after the clear", readFile(t, mp3).Tags.Credits, want)
}
