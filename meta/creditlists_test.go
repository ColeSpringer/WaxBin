package meta

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
)

const (
	alphaID = "a1a1a1a1-a1a1-a1a1-a1a1-a1a1a1a1a1a1"
	betaID  = "b2b2b2b2-b2b2-b2b2-b2b2-b2b2b2b2b2b2"
	gammaID = "c3c3c3c3-c3c3-c3c3-c3c3-c3c3c3c3c3c3"
	deltaID = "d4d4d4d4-d4d4-d4d4-d4d4-d4d4d4d4d4d4"
)

// TestReadsArtistIDsJoinedInOneValue: an ID3v2.3 tag has no separator of its own, so Picard
// and beets put a joint credit's ids in one value with a mark between them. Each is read as
// the id it is. A value that is no list of ids stays as the file has it.
func TestReadsArtistIDsJoinedInOneValue(t *testing.T) {
	t.Parallel()
	for value, want := range map[string][]string{
		alphaID + "/" + betaID:                   {alphaID, betaID},
		alphaID + "; " + betaID:                  {alphaID, betaID},
		alphaID + " / " + betaID + ";" + gammaID: {alphaID, betaID, gammaID},
		alphaID:                                  {alphaID},
		"local/42":                               {"local/42"},
	} {
		path := writeTemp(t, "song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Artist: "Alpha feat. Beta", AlbumArtist: "Alpha",
			TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Artist Id", Value: value}, {Desc: "MusicBrainz Album Artist Id", Value: value}}}))
		fm, err := NewReader().Read(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fm.Tags.MBArtistIDs; !slices.Equal(got, want) {
			t.Errorf("artist ids of %q = %q, want %q", value, got, want)
		}
		if got := fm.Tags.MBAlbumArtistIDs; !slices.Equal(got, want) {
			t.Errorf("album artist ids of %q = %q, want %q", value, got, want)
		}
	}
}

// creditedFile writes a song stating a credit under one of the two artist fields.
func creditedFile(t *testing.T, field string, names, ids, each []string) string {
	t.Helper()
	path := writeTemp(t, "song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Artist: "Guest", Album: "One"}))
	k := creditTags[field]
	edits := []TagEdit{{Key: string(k.credit), Values: names}, {Key: string(k.ids), Values: ids}, {Key: string(k.each), Values: each}}
	if _, err := NewWriter().Apply(context.Background(), path, edits); err != nil {
		t.Fatal(err)
	}
	return path
}

// known is the artists of a credit by name, none with an id a person gave.
func known(names ...string) []model.CreditArtist {
	out := make([]model.CreditArtist, len(names))
	for i, n := range names {
		out[i] = model.CreditArtist{Name: n}
	}
	return out
}

// catalog is a Lookup of artists, which answers for anyone else as for a name no artist has.
func catalog(artists ...model.CreditArtist) func(string) (model.CreditArtist, error) {
	return func(name string) (model.CreditArtist, error) {
		for _, a := range artists {
			if a.Name == name {
				return a, nil
			}
		}
		return model.CreditArtist{Name: name}, nil
	}
}

// TestACreditsListsFollowThePeopleItNames: a file's ids and its list of names go with the
// people beside them when an edit credits others. Whoever stays keeps their id, a new name
// takes the one a person gave the artist or an earlier write took off, and an id for each of
// them goes in or none.
func TestACreditsListsFollowThePeopleItNames(t *testing.T) {
	t.Parallel()
	given := func(name, id string) model.CreditArtist { return model.CreditArtist{Name: name, MBID: id, Given: true} }
	alphaBeta := model.CreditLists{Names: []string{"Alpha", "Beta"}, IDs: []string{alphaID, betaID}, Each: []string{"Alpha", "Beta"}}
	idsOnly := model.CreditLists{Names: alphaBeta.Names, IDs: alphaBeta.IDs}
	joint := model.CreditLists{Names: []string{"Alpha & Beta"}, IDs: []string{alphaID, betaID}, Each: []string{"Alpha", "Beta"}}
	trio := model.CreditLists{Names: []string{"Alpha & Beta feat. Gamma"}, IDs: []string{alphaID, betaID, gammaID}, Each: []string{"Alpha", "Beta", "Gamma"}}
	for _, c := range []struct {
		name              string
		was               model.CreditLists
		to                []string // the ARTIST values written
		artists           []model.CreditArtist
		taken             []model.CreditLists
		gaveUp            []string
		wantIDs, wantEach []string
		catalog           []model.CreditArtist // whom the names a file tells apart are
	}{
		{"other people", alphaBeta, []string{"Gamma"}, known("Gamma"), nil, nil, nil, []string{"Gamma"}, nil},
		{"nobody", alphaBeta, nil, nil, nil, nil, nil, nil, nil},
		{"a guest dropped", alphaBeta, []string{"Alpha"}, known("Alpha"), nil, nil, []string{alphaID}, []string{"Alpha"}, nil},
		{"another order", alphaBeta, []string{"Beta feat. Alpha"}, known("Beta", "Alpha"), nil, nil, []string{betaID, alphaID}, []string{"Beta", "Alpha"}, nil},
		{"a guest with no id added", alphaBeta, []string{"Alpha feat. Gamma"}, known("Alpha", "Gamma"), nil, nil, nil, []string{"Alpha", "Gamma"}, nil},
		{"a guest given an id added", alphaBeta, []string{"Alpha feat. Gamma"}, []model.CreditArtist{{Name: "Alpha"}, given("Gamma", gammaID)}, nil, nil,
			[]string{alphaID, gammaID}, []string{"Alpha", "Gamma"}, nil},
		{"a given id over the file's", alphaBeta, []string{"Alpha"}, []model.CreditArtist{given("Alpha", gammaID)}, nil, nil, []string{gammaID}, []string{"Alpha"}, nil},
		{"an artist held without one", alphaBeta, []string{"Alpha"}, []model.CreditArtist{given("Alpha", "")}, nil, nil, nil, []string{"Alpha"}, nil},
		{"an id the catalog gave up", alphaBeta, []string{"Alpha"}, known("Alpha"), nil, []string{alphaID}, nil, []string{"Alpha"}, nil},
		{"another spelling", model.CreditLists{Names: []string{"Beyonce"}, IDs: []string{alphaID}, Each: []string{"Beyonce"}}, []string{"Beyoncé"},
			known("Beyoncé"), nil, nil, []string{alphaID}, []string{"Beyoncé"}, nil},
		{"another spelling of an artist given another id", model.CreditLists{Names: []string{"Beyonce"}, IDs: []string{alphaID}}, []string{"BEYONCE"},
			[]model.CreditArtist{given("BEYONCE", gammaID)}, nil, nil, []string{alphaID}, nil, nil},
		{"another spelling beside ids that pair with nobody", model.CreditLists{Names: []string{"Beyonce"}, IDs: []string{alphaID, betaID}}, []string{"BEYONCE"},
			known("BEYONCE"), nil, nil, []string{alphaID, betaID}, nil, nil},
		{"another spelling beside an id given up", model.CreditLists{Names: []string{"Beyonce"}, IDs: []string{alphaID}}, []string{"BEYONCE"},
			known("BEYONCE"), nil, []string{alphaID}, nil, nil, nil},
		{"a name merged into another", model.CreditLists{Names: []string{"The X", "Beta"}, IDs: []string{alphaID, betaID}, Each: []string{"The X", "Beta"}},
			[]string{"X"}, []model.CreditArtist{{Name: "X", Keys: []string{"x", "the x"}}}, nil, nil, []string{alphaID}, []string{"X"}, nil},
		{"no list of names", model.CreditLists{Names: []string{"Alpha"}, IDs: []string{alphaID}}, []string{"Gamma"}, known("Gamma"), nil, nil, nil, nil, nil},

		{"what was taken off comes back", model.CreditLists{Names: []string{"Gamma"}, Each: []string{"Gamma"}}, []string{"Alpha feat. Beta"},
			known("Alpha", "Beta"), []model.CreditLists{alphaBeta}, nil, []string{alphaID, betaID}, []string{"Alpha", "Beta"}, nil},
		{"to one of the people it names", model.CreditLists{Names: []string{"Gamma"}, Each: []string{"Gamma"}}, []string{"Beta"},
			known("Beta"), []model.CreditLists{alphaBeta}, nil, []string{betaID}, []string{"Beta"}, nil},
		{"the file's word before what was taken", model.CreditLists{Names: []string{"Alpha"}, IDs: []string{gammaID}}, []string{"Alpha feat. Beta"},
			known("Alpha", "Beta"), []model.CreditLists{idsOnly}, nil, []string{gammaID, betaID}, nil, nil},
		{"a given id before what was taken", model.CreditLists{Names: []string{"Gamma"}}, []string{"Alpha feat. Beta"},
			[]model.CreditArtist{{Name: "Alpha"}, given("Beta", gammaID)}, []model.CreditLists{idsOnly}, nil, []string{alphaID, gammaID}, nil, nil},
		{"a credit cleared and given again", model.CreditLists{}, []string{"Alpha feat. Beta"}, known("Alpha", "Beta"),
			[]model.CreditLists{alphaBeta}, nil, []string{alphaID, betaID}, []string{"Alpha", "Beta"}, nil},
		{"an id given up since", model.CreditLists{Names: []string{"Gamma"}}, []string{"Alpha feat. Beta"}, known("Alpha", "Beta"),
			[]model.CreditLists{{Names: []string{"Alpha", "Beta"}, IDs: []string{alphaID, ""}}}, nil, nil, nil, nil},

		{"two ids beside a joint credit come back", model.CreditLists{Names: []string{"Gamma"}, Each: []string{"Gamma"}}, []string{"Alpha & Beta"},
			known("Alpha & Beta"), []model.CreditLists{joint}, nil, []string{alphaID, betaID}, []string{"Alpha", "Beta"}, nil},
		{"not over an id given the joint credit", model.CreditLists{Names: []string{"Gamma"}, Each: []string{"Gamma"}}, []string{"Alpha & Beta"},
			[]model.CreditArtist{given("Alpha & Beta", gammaID)}, []model.CreditLists{joint}, nil, []string{gammaID}, []string{"Alpha & Beta"}, nil},
		{"nor over a joint credit held without one", model.CreditLists{Names: []string{"Gamma"}, Each: []string{"Gamma"}}, []string{"Alpha & Beta"},
			[]model.CreditArtist{given("Alpha & Beta", "")}, []model.CreditLists{joint}, nil, nil, []string{"Alpha & Beta"}, nil},
		{"one id for a text read as two, one of them given another", model.CreditLists{Names: []string{"Gamma"}}, []string{"AC / DC"},
			[]model.CreditArtist{{Name: "AC"}, given("DC", gammaID)}, []model.CreditLists{{Names: []string{"AC", "DC"}, IDs: []string{alphaID}}}, nil, nil, nil, nil},
		{"a joint credit told apart", joint, []string{"Alpha", "Beta"}, known("Alpha", "Beta"), nil, nil, []string{alphaID, betaID}, []string{"Alpha", "Beta"}, nil},
		{"a joint credit told apart by its marks", model.CreditLists{Names: []string{"Alpha & Beta"}, IDs: []string{alphaID, betaID}}, []string{"Beta", "Alpha"},
			known("Beta", "Alpha"), nil, nil, []string{betaID, alphaID}, nil, nil},
		{"the same people under another mark", joint, []string{"Alpha, Beta"}, known("Alpha, Beta"), nil, nil, []string{alphaID, betaID}, []string{"Alpha", "Beta"}, nil},
		{"the same people under another mark, told apart by the marks alone", model.CreditLists{Names: []string{"Alpha & Beta"}, IDs: []string{alphaID, betaID}},
			[]string{"Alpha and Beta"}, known("Alpha and Beta"), nil, nil, []string{alphaID, betaID}, nil, nil},
		{"a joint artist renamed to one name", joint, []string{"Omega"}, []model.CreditArtist{{Name: "Omega", Keys: []string{"omega", "alpha beta"}}},
			nil, nil, nil, []string{"Omega"}, nil},
		{"a joint artist renamed to a name for each", joint, []string{"Alfa & Beta"}, []model.CreditArtist{{Name: "Alfa & Beta", Keys: []string{"alfa beta", "alpha beta"}}},
			nil, nil, []string{alphaID, betaID}, []string{"Alfa", "Beta"}, nil},
		{"a guest renamed beside a joint credit", trio, []string{"Alpha & Beta feat. Delta"}, []model.CreditArtist{{Name: "Alpha & Beta"}, {Name: "Delta", Keys: []string{"delta", "gamma"}}},
			nil, nil, []string{alphaID, betaID, gammaID}, []string{"Alpha", "Beta", "Delta"}, nil},
		{"another guest beside a joint credit", trio, []string{"Alpha & Beta feat. Delta"}, known("Alpha & Beta", "Delta"),
			nil, nil, nil, []string{"Alpha", "Beta", "Delta"}, nil},
		{"another guest given an id beside a joint credit", trio, []string{"Alpha & Beta feat. Delta"}, []model.CreditArtist{{Name: "Alpha & Beta"}, given("Delta", deltaID)},
			nil, nil, []string{alphaID, betaID, deltaID}, []string{"Alpha", "Beta", "Delta"}, nil},
		{"one of a joint credit given another id since", model.CreditLists{Names: []string{"Gamma"}}, []string{"Alpha & Beta"}, known("Alpha & Beta"),
			[]model.CreditLists{{Names: []string{"Alpha & Beta"}, IDs: []string{"", betaID}, Each: []string{"Alpha", "Beta"}}}, nil,
			[]string{gammaID, betaID}, []string{"Alpha", "Beta"}, []model.CreditArtist{given("Alpha", gammaID)}},
		{"two ids taken off a joint artist now of one name", model.CreditLists{Names: []string{"Gamma"}}, []string{"Omega"},
			[]model.CreditArtist{{Name: "Omega", Keys: []string{"omega", "alpha beta"}}}, []model.CreditLists{joint}, nil, nil, []string{"Omega"}, nil},
		{"one id and one name for a text read as two, spelled otherwise", model.CreditLists{Names: []string{"AC / DC"}, IDs: []string{alphaID}, Each: []string{"AC / DC"}},
			[]string{"Ac / Dc"}, known("Ac", "Dc"), nil, nil, []string{alphaID}, []string{"Ac / Dc"}, nil},
		{"a joint credit with one of three dropped", model.CreditLists{Names: []string{"Alpha, Beta & Gamma"}, IDs: []string{alphaID, betaID, gammaID},
			Each: []string{"Alpha", "Beta", "Gamma"}}, []string{"Alpha & Gamma"}, known("Alpha & Gamma"), nil, nil, []string{alphaID, gammaID}, []string{"Alpha", "Gamma"}, nil},
		{"one id for a text read as two comes back", model.CreditLists{Names: []string{"Gamma"}}, []string{"AC / DC"}, known("AC", "DC"),
			[]model.CreditLists{{Names: []string{"AC", "DC"}, IDs: []string{alphaID}}}, nil, []string{alphaID}, nil, nil},
		{"not once it was given up", model.CreditLists{Names: []string{"Gamma"}}, []string{"AC / DC"}, known("AC", "DC"),
			[]model.CreditLists{{Names: []string{"AC", "DC"}, IDs: []string{alphaID}}}, []string{alphaID}, nil, nil, nil},
		{"a joint credit with one of them left", joint, []string{"Beta"}, known("Beta"), nil, nil, []string{betaID}, []string{"Beta"}, nil},
		{"one id says the text is one artist", model.CreditLists{Names: []string{"AC / DC"}, IDs: []string{alphaID}}, []string{"AC / DC", "Beta"},
			[]model.CreditArtist{{Name: "AC / DC"}, given("Beta", betaID)}, nil, nil, []string{alphaID, betaID}, nil, nil},
	} {
		for _, field := range []string{"artist", "album_artist"} {
			t.Run(field+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				path := creditedFile(t, field, c.was.Names, c.was.IDs, c.was.Each)
				k := creditTags[field]
				res, err := NewWriter().Apply(ctx, path, []TagEdit{{Key: string(k.credit), Values: c.to},
					Credited{Field: field, Artists: c.artists, Taken: c.taken, GaveUp: c.gaveUp, Lookup: catalog(c.catalog...)}.Edit()})
				if err != nil {
					t.Fatal(err)
				}
				if got := heldTag(t, path, k.ids); !slices.Equal(got, c.wantIDs) {
					t.Errorf("ids = %q, want %q", got, c.wantIDs)
				}
				if got := heldTag(t, path, k.each); !slices.Equal(got, c.wantEach) {
					t.Errorf("%s = %q, want %q", k.each, got, c.wantEach)
				}
				if len(res.Credits) != 1 || res.Credits[0].Field != field {
					t.Fatalf("credits reported = %+v, want the one of %s", res.Credits, field)
				}
				read, err := waxlabel.ParseFile(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
				is, found := res.Credits[0].Is, creditIn(read, field, false)
				if !slices.Equal(is.Names, found.Names) || !slices.Equal(is.IDs, found.IDs) || !slices.Equal(is.Each, found.Each) {
					t.Errorf("reported as %+v, want what a read of the file finds, %+v", is, found.CreditLists)
				}
				if was := res.Credits[0].Was; !slices.Equal(was.IDs, c.was.IDs) || !slices.Equal(was.Each, c.was.Each) {
					t.Errorf("reported to have been %+v, want %+v", was, c.was)
				}
			})
		}
	}
}

// heldTag reads the values a file holds under k.
func heldTag(t *testing.T, path string, k tag.Key) []string {
	t.Helper()
	doc, err := waxlabel.ParseFile(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	values, _ := doc.Get(k)
	return values
}

// TestAnArtistsIDGoesInBesideTheirName: an id a person gave an artist goes into a file's list
// where it credits them, with an id for everybody else it credits or not at all, and one taken
// back comes off with the list it was in.
func TestAnArtistsIDGoesInBesideTheirName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	alpha := model.CreditArtist{Name: "Alpha", Keys: []string{"alpha", "the alpha"}, MBID: gammaID, Given: true}
	none := model.CreditArtist{Name: "Alpha", Keys: []string{"alpha"}, Given: true}
	both := []string{alphaID, betaID}
	for _, c := range []struct {
		name            string
		names, ids      []string
		artist          model.CreditArtist
		taken           []model.CreditLists
		gaveUp          []string
		want, wantLacks []string
		catalog         []model.CreditArtist
	}{
		{"alone", []string{"Alpha"}, nil, alpha, nil, nil, []string{gammaID}, nil, nil},
		{"in place of another", []string{"Alpha"}, []string{alphaID}, alpha, nil, []string{alphaID}, []string{gammaID}, nil, nil},
		{"beside a guest's", []string{"Alpha", "Beta"}, both, alpha, nil, nil, []string{gammaID, betaID}, nil, nil},
		{"beside a guest's, joined in one value", []string{"Alpha feat. Beta"}, []string{alphaID + "/" + betaID}, alpha, nil, nil, []string{gammaID, betaID}, nil, nil},
		{"under another name of theirs", []string{"The Alpha"}, nil, alpha, nil, nil, []string{gammaID}, nil, nil},
		{"beside a guest with none", []string{"Alpha feat. Beta"}, nil, alpha, nil, nil, nil, []string{"Beta"}, nil},
		{"beside a guest whose own was taken off", []string{"Alpha feat. Beta"}, nil, alpha,
			[]model.CreditLists{{Names: []string{"Beta"}, IDs: []string{betaID}}}, nil, []string{gammaID, betaID}, nil, nil},
		{"where it is already", []string{"Alpha"}, []string{gammaID}, alpha, nil, nil, []string{gammaID}, nil, nil},
		{"on a file crediting somebody else", []string{"Beta"}, []string{betaID}, alpha, nil, nil, []string{betaID}, nil, nil},
		{"on a file crediting somebody else, whose own was taken off", []string{"Beta"}, nil, alpha,
			[]model.CreditLists{{Names: []string{"Beta"}, IDs: []string{betaID}}}, nil, nil, nil, nil},
		{"in a text that names them with another", []string{"Alpha & Beta"}, both, alpha, nil, []string{alphaID}, []string{gammaID, betaID}, nil, nil},
		{"taken back in a text that names them with another", []string{"Alpha & Beta"}, both, none, nil, []string{alphaID}, nil, nil, nil},
		{"in a text that names them with another given one too", []string{"Alpha & Beta"}, both, alpha, nil, both, []string{gammaID, deltaID}, nil,
			[]model.CreditArtist{{Name: "Beta", MBID: deltaID, Given: true}}},
		{"in a text that names them with another left with none", []string{"Alpha & Beta"}, both, alpha, nil, both, nil, []string{"Beta"}, nil},
		{"beside a guest given one", []string{"Alpha feat. Beta"}, nil, alpha, nil, nil, []string{gammaID, deltaID}, nil,
			[]model.CreditArtist{{Name: "Beta", MBID: deltaID, Given: true}}},
		{"on a text of two people the catalog says is one artist", []string{"Alpha & Beta"}, both,
			model.CreditArtist{Name: "Alpha & Beta", MBID: gammaID, Given: true}, nil, nil, []string{gammaID}, nil, nil},
		{"on text one artist owns", []string{"AC / DC"}, nil, model.CreditArtist{Name: "AC / DC", MBID: gammaID, Given: true}, nil, nil, []string{gammaID}, nil, nil},
		{"taken back", []string{"Alpha"}, []string{alphaID}, none, nil, []string{alphaID}, nil, nil, nil},
		{"taken back beside a guest's", []string{"Alpha", "Beta"}, both, none, nil, []string{alphaID}, nil, nil, nil},
		{"taken back where another is", []string{"Alpha"}, []string{betaID}, none, nil, []string{alphaID}, []string{betaID}, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			path := creditedFile(t, "artist", c.names, c.ids, []string{"kept"})
			before := heldTag(t, path, creditTags["artist"].ids)
			res, err := NewWriter().Apply(ctx, path, []TagEdit{Credited{Field: "artist", Artists: []model.CreditArtist{c.artist},
				Taken: c.taken, GaveUp: c.gaveUp, Relist: true, Lookup: catalog(c.catalog...)}.Edit()})
			if err != nil {
				t.Fatal(err)
			}
			got := heldTag(t, path, creditTags["artist"].ids)
			if !slices.Equal(got, c.want) || res.Changed != !slices.Equal(got, before) {
				t.Errorf("ids = %q (rewritten %v), want %q", got, res.Changed, c.want)
			}
			if w := res.Credits[0]; !slices.Equal(w.Is.IDs, c.want) || !slices.Equal(w.Without, c.wantLacks) {
				t.Errorf("reported %+v, want ids %q and none known for %q", w, c.want, c.wantLacks)
			}
			if got := heldTag(t, path, creditTags["artist"].each); !slices.Equal(got, []string{"kept"}) {
				t.Errorf("ARTISTS = %q, want it left alone", got)
			}
		})
	}
}

// TestAnUnchangedCreditLeavesItsLists: a credit sent back as the file has it changes neither
// list, though the list of names says otherwise, and reports what stands there.
func TestAnUnchangedCreditLeavesItsLists(t *testing.T) {
	t.Parallel()
	path := creditedFile(t, "artist", []string{"Alpha"}, []string{alphaID}, []string{"Someone Else"})
	res, err := NewWriter().Apply(context.Background(), path, []TagEdit{{Key: "ARTIST", Values: []string{"Alpha"}},
		Credited{Field: "artist", Artists: []model.CreditArtist{{Name: "Alpha", MBID: gammaID, Given: true}}}.Edit()})
	if err != nil {
		t.Fatal(err)
	}
	if res.Changed || len(res.Credits) != 1 || !slices.Equal(res.Credits[0].Is.IDs, []string{alphaID}) {
		t.Errorf("result = %+v, want no rewrite and the file's id reported", res)
	}
}

// TestAHeldListOfNamesStays: the list of names is left where the catalog holds it as a tag of
// its own, and the ids go with the credit all the same.
func TestAHeldListOfNamesStays(t *testing.T) {
	t.Parallel()
	path := creditedFile(t, "artist", []string{"Alpha"}, []string{alphaID}, []string{"Alpha"})
	if _, err := NewWriter().Apply(context.Background(), path, []TagEdit{{Key: "ARTIST", Values: []string{"Gamma"}},
		Credited{Field: "artist", Artists: known("Gamma"), KeepEach: true}.Edit()}); err != nil {
		t.Fatal(err)
	}
	if got := heldTag(t, path, "ARTISTS"); !slices.Equal(got, []string{"Alpha"}) {
		t.Errorf("ARTISTS = %q, want it left alone", got)
	}
	if got := heldTag(t, path, creditTags["artist"].ids); got != nil {
		t.Errorf("ids = %q, want none", got)
	}
}

// TestABooksAuthorsKeepTheirIDs: a book's authors are split at "&", so each has the id beside
// their name and one who stays keeps it.
func TestABooksAuthorsKeepTheirIDs(t *testing.T) {
	t.Parallel()
	path := creditedFile(t, "album_artist", []string{"Alpha & Beta"}, []string{alphaID, betaID}, nil)
	res, err := NewWriter().Apply(context.Background(), path, []TagEdit{{Key: "ALBUMARTIST", Values: []string{"Beta"}, Book: true},
		Credited{Field: "album_artist", Artists: known("Beta"), Book: true}.Edit()})
	if err != nil {
		t.Fatal(err)
	}
	if got := heldTag(t, path, creditTags["album_artist"].ids); !slices.Equal(got, []string{betaID}) {
		t.Errorf("ids = %q, want Beta's", got)
	}
	if was := res.Credits[0].Was.Names; !slices.Equal(was, []string{"Alpha", "Beta"}) {
		t.Errorf("the credit was reported as %q, want both authors", was)
	}
}

// TestAnIDForTheWholeCreditTakesItsNamesTogether: a file tells the two of "Alpha & Beta" apart,
// and a person gives the artist of that name one id. The list of names comes to be the one name
// the id is for, unless the catalog holds it as a tag of its own.
func TestAnIDForTheWholeCreditTakesItsNamesTogether(t *testing.T) {
	t.Parallel()
	for _, keep := range []bool{false, true} {
		path := creditedFile(t, "artist", []string{"Alpha & Beta"}, []string{alphaID, betaID}, []string{"Alpha", "Beta"})
		if _, err := NewWriter().Apply(context.Background(), path, []TagEdit{Credited{Field: "artist", KeepEach: keep, Relist: true,
			Artists: []model.CreditArtist{{Name: "Alpha & Beta", MBID: gammaID, Given: true}}}.Edit()}); err != nil {
			t.Fatal(err)
		}
		want := []string{"Alpha & Beta"}
		if keep {
			want = []string{"Alpha", "Beta"}
		}
		if ids, each := heldTag(t, path, creditTags["artist"].ids), heldTag(t, path, "ARTISTS"); !slices.Equal(ids, []string{gammaID}) || !slices.Equal(each, want) {
			t.Errorf("kept %v: ids %q beside ARTISTS %q, want the one id beside %q", keep, ids, each, want)
		}
	}
}

// TestACreditTakesTheIDTheFileHasBesideTheOther: a name in both of a file's credits is one
// artist, so the id beside it in one goes in beside it in the other, and so does one an earlier
// write took off that other one. The credit's own word goes first, and an id the catalog gave up
// goes nowhere.
func TestACreditTakesTheIDTheFileHasBesideTheOther(t *testing.T) {
	t.Parallel()
	took := []model.CreditLists{{Names: []string{"Alpha", "Beta"}, IDs: []string{alphaID, betaID}}}
	for _, c := range []struct {
		name   string
		beside []string // the file's artist, with an id
		taken  []model.CreditLists
		other  []model.CreditLists
		gaveUp []string
		want   []string
	}{
		{"in the other credit", []string{"Alpha", alphaID}, nil, nil, nil, []string{alphaID}},
		{"taken off the other credit", []string{"Zeta", alphaID}, nil, took, nil, []string{alphaID}},
		{"with one of its own taken off", []string{"Alpha", alphaID}, []model.CreditLists{{Names: []string{"Alpha"}, IDs: []string{gammaID}}}, nil, nil, []string{alphaID}},
		{"with one of its own taken off before the other's", []string{"Zeta", alphaID}, []model.CreditLists{{Names: []string{"Alpha"}, IDs: []string{gammaID}}}, took, nil, []string{gammaID}},
		{"given up", []string{"Alpha", alphaID}, nil, took, []string{alphaID}, nil},
	} {
		path := creditedFile(t, "artist", c.beside[:1], c.beside[1:], nil)
		if _, err := NewWriter().Apply(context.Background(), path, []TagEdit{{Key: "ALBUMARTIST", Values: []string{"Various Artists"}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := NewWriter().Apply(context.Background(), path, []TagEdit{{Key: "ALBUMARTIST", Values: []string{"Alpha"}},
			Credited{Field: "album_artist", Artists: known("Alpha"), Taken: c.taken, Beside: c.other, GaveUp: c.gaveUp}.Edit()}); err != nil {
			t.Fatal(err)
		}
		if got := heldTag(t, path, creditTags["album_artist"].ids); !slices.Equal(got, c.want) {
			t.Errorf("%s: ids = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestABooksAuthorTakesTheIDBesideItsArtist: a book's file with no album artist states its author
// as the artist. An edit of the author writes the album artist, which takes the id along.
func TestABooksAuthorTakesTheIDBesideItsArtist(t *testing.T) {
	t.Parallel()
	path := creditedFile(t, "artist", []string{"Alpha"}, []string{alphaID}, nil)
	for _, c := range []struct {
		to   string
		want []string
	}{{"Gamma", nil}, {"Alpha", []string{alphaID}}} {
		if _, err := NewWriter().Apply(context.Background(), path, []TagEdit{{Key: "ALBUMARTIST", Values: []string{c.to}, Book: true},
			Credited{Field: "album_artist", Artists: known(c.to), Book: true}.Edit()}); err != nil {
			t.Fatal(err)
		}
		if got := heldTag(t, path, creditTags["album_artist"].ids); !slices.Equal(got, c.want) {
			t.Errorf("credited to %s: ids = %q, want %q", c.to, got, c.want)
		}
	}
}

// TestALookupThatFailsWritesNothing: whom a file's people are has to be known before their ids
// are written, so a catalog that cannot say leaves the file alone.
func TestALookupThatFailsWritesNothing(t *testing.T) {
	t.Parallel()
	path := creditedFile(t, "artist", []string{"Alpha & Beta"}, []string{alphaID, betaID}, []string{"Alpha", "Beta"})
	down := errors.New("the catalog is gone")
	_, err := NewWriter().Apply(context.Background(), path, []TagEdit{{Key: "TITLE", Values: []string{"Other"}}, Credited{Field: "artist", Relist: true,
		GaveUp: []string{alphaID}, Artists: []model.CreditArtist{{Name: "Alpha", MBID: gammaID, Given: true}},
		Lookup: func(string) (model.CreditArtist, error) { return model.CreditArtist{}, down }}.Edit()})
	if !errors.Is(err, down) {
		t.Errorf("Apply = %v, want the lookup's failure", err)
	}
	if ids, title := heldTag(t, path, creditTags["artist"].ids), heldTag(t, path, tag.Title); !slices.Equal(ids, []string{alphaID, betaID}) || !slices.Equal(title, []string{"Song"}) {
		t.Errorf("the file has ids %q and title %q, want it as it was", ids, title)
	}
}

// TestCreditListsStayLinear: a file can state thousands of artists, so what a write does for each
// may not grow with how many there are. It counts allocations, which no other test may run beside.
func TestCreditListsStayLinear(t *testing.T) {
	work := func(n int) float64 {
		var was statedCredit
		artists := make([]model.CreditArtist, n)
		for i := range n {
			name := fmt.Sprintf("Artist %d & Guest", i)
			was.values, was.Names, was.Each = append(was.values, name), append(was.Names, name), append(was.Each, name)
			was.IDs = append(was.IDs, fmt.Sprintf("%08x-0000-4000-8000-000000000000", i))
			artists[n-1-i] = model.CreditArtist{Name: name + " II", Keys: []string{identity.MatchKey(name)}}
		}
		c := Credited{Field: "artist", Artists: artists, GaveUp: was.IDs[:1]}
		return testing.AllocsPerRun(1, func() {
			var w model.CreditWrite
			if err := c.read(was, statedCredit{}).rewrite(&w, []string{"x", "y"}); err != nil {
				t.Fatal(err)
			}
			c := Credited{Field: "artist", Artists: artists[:1], GaveUp: c.GaveUp, Relist: true}
			if err := c.read(was, statedCredit{}).relist(&w); err != nil {
				t.Fatal(err)
			}
		})
	}
	if small, large := work(200), work(1600); large > 12*small {
		t.Errorf("200 artists took %.0f allocations and 1,600 took %.0f, want about eight times as many", small, large)
	}
}

// TestAWriteNamesWhoKeepsTheIDsOut: a credit changed so that somebody in it has an id and somebody has
// none takes no list, and the result says who and whether an id was found for them that nobody confirmed.
// A respelled artist with no id in the file takes the one a person gave. An edit that carries ids makes the
// list of an unchanged credit too.
func TestAWriteNamesWhoKeepsTheIDsOut(t *testing.T) {
	t.Parallel()
	given := func(name, id string) model.CreditArtist { return model.CreditArtist{Name: name, MBID: id, Given: true} }
	found := func(name, id string) model.CreditArtist { return model.CreditArtist{Name: name, MBID: id, Found: true} }
	for _, c := range []struct {
		name                      string
		names, ids                []string
		to                        []string
		artists                   []model.CreditArtist
		relist, foundIDs          bool
		want                      []string
		lacks, without, foundOnes []string
	}{
		{"a respelled artist given an id", []string{"Beyonce"}, nil, []string{"Beyoncé"}, []model.CreditArtist{given("Beyoncé", gammaID)}, false, false,
			[]string{gammaID}, nil, nil, nil},
		{"a respelled artist with one found", []string{"Beyonce"}, nil, []string{"Beyoncé"}, []model.CreditArtist{found("Beyoncé", gammaID)}, false, false, nil, nil, nil, nil},
		{"a guest with none beside an id in the file", []string{"Alpha"}, []string{alphaID}, []string{"Alpha feat. Delta"}, known("Alpha", "Delta"), false, false,
			nil, []string{"Alpha"}, []string{"Delta"}, nil},
		{"a guest with one found", []string{"Alpha"}, []string{alphaID}, []string{"Alpha feat. Delta"}, []model.CreditArtist{{Name: "Alpha"}, found("Delta", deltaID)}, false, false,
			nil, []string{"Alpha"}, []string{"Delta"}, []string{"Delta"}},
		{"a guest with one found, which counts", []string{"Alpha"}, []string{alphaID}, []string{"Alpha feat. Delta"}, []model.CreditArtist{{Name: "Alpha"}, found("Delta", deltaID)}, false, true,
			[]string{alphaID, deltaID}, nil, nil, nil},
		{"other people altogether", []string{"Alpha"}, []string{alphaID}, []string{"Gamma"}, known("Gamma"), false, false, nil, nil, nil, nil},
		{"a changed credit that carries ids", []string{"Alpha"}, nil, []string{"Gamma feat. Delta"}, []model.CreditArtist{given("Gamma", gammaID), given("Delta", deltaID)}, true, false,
			[]string{gammaID, deltaID}, nil, nil, nil},
		{"an unchanged credit that carries ids", []string{"Gamma feat. Delta"}, nil, []string{"Gamma feat. Delta"}, []model.CreditArtist{given("Gamma", gammaID), given("Delta", deltaID)}, true, false,
			[]string{gammaID, deltaID}, nil, nil, nil},
		{"one id of the two", []string{"Gamma feat. Delta"}, nil, []string{"Gamma feat. Delta"}, []model.CreditArtist{given("Gamma", gammaID), found("Delta", deltaID)}, true, false,
			nil, []string{"Gamma"}, []string{"Delta"}, []string{"Delta"}},
		{"the whole text one artist, not the first credited", []string{"Alpha & Beta"}, []string{alphaID, betaID}, []string{"Alpha & Beta"},
			[]model.CreditArtist{given("Gamma", gammaID), given("Alpha & Beta", deltaID)}, true, false, []string{deltaID}, nil, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			path := creditedFile(t, "artist", c.names, c.ids, nil)
			res, err := NewWriter().Apply(context.Background(), path, []TagEdit{{Key: "ARTIST", Values: c.to},
				Credited{Field: "artist", Artists: c.artists, Relist: c.relist, FoundIDs: c.foundIDs}.Edit()})
			if err != nil {
				t.Fatal(err)
			}
			if got := heldTag(t, path, creditTags["artist"].ids); !slices.Equal(got, c.want) {
				t.Errorf("ids = %q, want %q", got, c.want)
			}
			if w := res.Credits[0]; !slices.Equal(w.Lacks, c.lacks) || !slices.Equal(w.Without, c.without) || !slices.Equal(w.Found, c.foundOnes) {
				t.Errorf("lacks %q without %q, found %q; want %q, %q and %q", w.Lacks, w.Without, w.Found, c.lacks, c.without, c.foundOnes)
			}
		})
	}
}
