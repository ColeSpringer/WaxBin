package meta

import (
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
)

// This file reads and writes the credits a track's file states in a tag for each role, a producer's
// or a lyricist's (model.CreditRoles), beside those of its artists (creditlists.go).

// Two roles have a second tag in one format, which is where Picard puts them. A performer's is the
// musician credits list of ID3v2.4, an instrument and a name by turns, and a remixer's is an APEv2
// item. Each is read where the role's own tag says nothing.
const (
	musiciansKey = tag.Key("TMCL")
	mixArtistKey = tag.Key("MIXARTIST")
)

// noInstrument stands in the musician credits list for a performer credited with none.
const noInstrument = "performer"

var (
	// creditKeys are the tags of the credit roles.
	creditKeys = func() map[tag.Key]bool {
		out := map[tag.Key]bool{}
		for _, role := range model.CreditRoles() {
			out[tag.Key(roleTagKeys[role])] = true
		}
		return out
	}()
	// secondKeys is the second tag of those that have one.
	secondKeys = map[tag.Key]tag.Key{tag.Performer: musiciansKey, tag.Remixer: mixArtistKey}
)

// readCredits fills the credits a file states, which stay nil for none.
func readCredits(t *model.Tags, doc *waxlabel.Document) {
	for _, role := range model.CreditRoles() {
		if values := creditValues(doc, tag.Key(roleTagKeys[role])); len(values) > 0 {
			addCredit(t, role, values, artistsIn(doc))
		}
	}
}

// artistsIn is whom a file's song and its album are by, each as the file spells them.
func artistsIn(doc *waxlabel.Document) []string {
	var out []string
	for _, c := range creditTags {
		for _, k := range []tag.Key{c.credit, c.each} {
			held, _ := doc.Get(k)
			out = append(out, held...)
		}
	}
	return out
}

// addCredit credits a role with the people values name, behind a song by artists.
func addCredit(t *model.Tags, role model.ContributorRole, values, artists []string) {
	names := creditNamesOf(tag.Key(roleTagKeys[role]), values, artists)
	if len(names) == 0 {
		return
	}
	if t.Credits == nil {
		t.Credits = map[model.ContributorRole][]string{}
	}
	t.Credits[role] = names
	if len(values) == 1 && len(names) > 1 {
		if t.CreditText == nil {
			t.CreditText = map[model.ContributorRole]string{}
		}
		t.CreditText[role] = values[0]
	}
}

// creditNamesOf is the people the values under a credit role's tag name, behind a song by artists.
func creditNamesOf(k tag.Key, values, artists []string) []string {
	names := identity.CrewNames(values, artists...)
	if k == tag.Performer {
		return identity.Performers(names)
	}
	return names
}

// creditValues is what a file holds under a credit role's tag, or under its second one where that
// holds nothing.
func creditValues(doc *waxlabel.Document, k tag.Key) []string {
	held, _ := doc.Get(k)
	if held = trimAll(held); len(held) > 0 {
		return held
	}
	if k != tag.Performer {
		held, _ = doc.Get(secondKeys[k])
		return trimAll(held)
	}
	var out []string
	for pair := range slices.Chunk(musiciansIn(doc), 2) {
		if len(pair) < 2 {
			break
		}
		instrument, name := strings.TrimSpace(pair[0]), strings.TrimSpace(pair[1])
		if strings.EqualFold(instrument, noInstrument) {
			instrument = ""
		}
		if name != "" {
			out = append(out, identity.JoinPerformer(name, instrument))
		}
	}
	return out
}

// musiciansIn is the musician credits list of a file's ID3v2 tag. In any other tag the key is a plain
// comment no player reads, which ffmpeg leaves in a FLAC or an Opus it makes of an MP3, with the
// first instrument of the list alone.
func musiciansIn(doc *waxlabel.Document) []string {
	if _, has := doc.Get(musiciansKey); !has {
		return nil
	}
	for _, f := range doc.Families() {
		if f.Key == musiciansKey && f.Family == waxlabel.FamilyID3v2 && !f.Legacy {
			return f.Values
		}
	}
	return nil
}

// creditTagValues is one value for each person, and for a performer one for each instrument, as
// Picard writes both.
func creditTagValues(k tag.Key, names []string) []string {
	if k != tag.Performer {
		return names
	}
	var out []string
	for _, n := range names {
		name, instruments := identity.SplitPerformer(n)
		each := identity.Instruments(instruments)
		if len(each) == 0 {
			each = []string{""}
		}
		for _, i := range each {
			out = append(out, identity.JoinPerformer(name, i))
		}
	}
	return out
}

// putCredit writes values under a credit role's tag, none clearing it. The credit is kept in one
// place, so a second tag goes, but for an ID3v2 list of musicians, which the performers go back in.
func putCredit(doc *waxlabel.Document, k tag.Key, values []string, set func(tag.Key, ...string), clear func(tag.Key)) {
	second := secondKeys[k]
	if _, has := doc.Get(second); has {
		if len(values) > 0 && len(musiciansIn(doc)) > 0 {
			var list []string
			for _, v := range values {
				name, instrument := identity.SplitPerformer(v)
				if instrument == "" {
					instrument = noInstrument
				}
				list = append(list, instrument, name)
			}
			set(second, list...)
			clear(k)
			return
		}
		clear(second)
	}
	if len(values) == 0 {
		clear(k)
		return
	}
	set(k, values...)
}
