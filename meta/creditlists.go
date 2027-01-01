package meta

import (
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
)

// This file holds the lists a file keeps beside its artist and album artist credits: the
// MusicBrainz ids of the people credited, and their names one by one. Whoever reads the file
// pairs them with the credit by position, so a write of the credit has to take them along.

// creditTags are the tags a file states one of the two credits in: the credit, its ids and its
// list of names.
var creditTags = map[string]struct{ credit, ids, each tag.Key }{
	"artist":       {tag.Artist, tag.MBArtistID, tag.Key(model.CreditListTagKey("artist"))},
	"album_artist": {tag.AlbumArtist, tag.MBAlbumArtistID, tag.Key(model.CreditListTagKey("album_artist"))},
}

// CreditIDsKey is the tag of the MusicBrainz ids beside a credit, "artist" or "album_artist".
func CreditIDsKey(field string) string { return string(creditTags[field].ids) }

// Credited is whom an edit has a file credit. Its Edit goes beside the edit of the credit's own
// tag and brings the lists along with it.
//
// A credit still naming the people it did keeps its ids, and takes the ones given them where the file
// has none. Where it names others, each takes the
// id given the artist, else the one the file has beside that name in either credit, else
// the one an earlier write took off the file, and the ids go in for everybody or not at all. The list of
// names comes to give the ones the credit does, and is not made where the file has none. A name
// of the credit that the file tells apart ("Alpha & Beta" beside two ids, or two names in
// ARTISTS) is those people in both lists.
type Credited struct {
	Field   string // "artist" or "album_artist"
	Artists []model.CreditArtist
	Book    bool // the file is a book's, whose authors are split as a scan splits them
	// Taken is what earlier writes took off this credit's lists in the file, the last first, and
	// Beside what they took off the file's other credit.
	Taken, Beside []model.CreditLists
	// GaveUp are ids the catalog took back, which no list is to hold.
	GaveUp []string
	// KeepEach leaves the list of names as it is.
	KeepEach bool
	// Relist makes the ids of a credit the write leaves as it is again, where they lack one
	// that counts of an artist it names or hold one of GaveUp. Artists need not be all of the credit
	// then, but those whose id changed.
	Relist bool
	// FoundIDs has an id nobody confirmed count as a given one does.
	FoundIDs bool
	// Lookup finds the artist the catalog files a name under, for a name that Artists leaves
	// out and the file tells apart. Nil finds nobody.
	Lookup func(name string) (model.CreditArtist, error)
}

// Edit is the edit that brings the lists along.
func (c Credited) Edit() TagEdit {
	return TagEdit{Key: string(creditTags[c.Field].ids), credited: &c}
}

// statedCredit is a credit of a file, in its own values, with the lists beside it.
type statedCredit struct {
	model.CreditLists
	values []string
}

// creditIn reads one of a file's two artist credits.
func creditIn(doc *waxlabel.Document, field string, book bool) statedCredit {
	k := creditTags[field]
	held := func(key tag.Key) []string {
		values, _ := doc.Get(key)
		return trimAll(values)
	}
	s := statedCredit{values: held(k.credit)}
	s.Names, s.IDs, s.Each = creditNames(field, s.values, book), splitIDList(held(k.ids)), held(k.each)
	return s
}

// creditNames is the people a scan reads a credit of values as naming, a book's as its authors.
func creditNames(field string, values []string, book bool) []string {
	if book {
		return identity.SplitCredits(joinValues(values))
	}
	return creditedIn(creditTags[field].credit, values)
}

// oneText is the text of a credit made of a single value, "" for several.
func oneText(values []string) string {
	if len(values) == 1 {
		return values[0]
	}
	return ""
}

// paired is the id beside each person of a credit, by match key.
func (s statedCredit) paired() map[string]string {
	return identity.CreditIDs(oneText(s.values), s.Names, s.Each, s.IDs)
}

// people is who the ids beside a credit are of, nil where they pair with nobody.
func (s statedCredit) people() []string {
	return identity.CreditPeople(oneText(s.values), s.Names, s.Each, len(s.IDs))
}

// isOf reports whether a credit is one of artists, or of the people text names, in that order.
func (s statedCredit) isOf(artists []model.CreditArtist, text string) bool {
	if len(artists) > 0 && slices.EqualFunc(s.Names, artists, func(name string, a model.CreditArtist) bool {
		key := identity.NameKey(name)
		return key == identity.NameKey(a.Name) || slices.Contains(a.Keys, key)
	}) {
		return true
	}
	people := s.people()
	return people != nil && slices.EqualFunc(identity.NameSetOf(people).In(text), people, func(a, b string) bool {
		return identity.NameKey(a) == identity.NameKey(b)
	})
}

// source is a credit that says whose an id is, with its ids by match key.
type source struct {
	statedCredit
	ids  map[string]string
	sets []identity.NameSet // of its lists of names, made when one is wanted
}

// tells is the people of name where the source's own list of them tells it apart, nil where it
// does not.
func (s *source) tells(name string) []string {
	if s.sets == nil {
		s.sets = []identity.NameSet{identity.NameSetOf(s.Each), identity.NameSetOf(s.people()), identity.NameSetOf(s.Names)}
	}
	for _, set := range s.sets {
		if people := set.In(name); len(people) > 1 {
			return people
		}
	}
	return nil
}

// creditReader works out the lists beside one credit of a file.
type creditReader struct {
	Credited
	was     statedCredit
	from    []*source                     // the file's own word first, then what was taken off it
	artists map[string]model.CreditArtist // by match key
	gone    map[string]bool               // GaveUp, in lower case
}

// read is c's reader over the credit as the file has it, and beside, the file's other one.
func (c Credited) read(was, beside statedCredit) *creditReader {
	r := &creditReader{Credited: c, was: was, artists: map[string]model.CreditArtist{}, gone: map[string]bool{}}
	from := []statedCredit{was, beside}
	for _, t := range slices.Concat(c.Taken, c.Beside) {
		from = append(from, statedCredit{CreditLists: t, values: t.Names})
	}
	for _, s := range from {
		r.from = append(r.from, &source{statedCredit: s, ids: s.paired()})
	}
	for _, a := range c.Artists {
		for _, key := range append([]string{identity.NameKey(a.Name)}, a.Keys...) {
			if _, taken := r.artists[key]; !taken {
				r.artists[key] = a
			}
		}
	}
	for _, id := range c.GaveUp {
		r.gone[strings.ToLower(id)] = true
	}
	return r
}

// artist is who the catalog says name is.
func (r *creditReader) artist(name string) (model.CreditArtist, error) {
	key := identity.NameKey(name)
	a, known := r.artists[key]
	if known {
		return a, nil
	}
	a.Name = name
	if r.Lookup != nil {
		var err error
		if a, err = r.Lookup(name); err != nil {
			return a, err
		}
	}
	r.artists[key] = a
	return a, nil
}

// beside is the id a source has beside one of an artist's names, "" for none and for one the
// catalog gave up.
func (r *creditReader) beside(s *source, a model.CreditArtist) string {
	if id := s.ids[identity.NameKey(a.Name)]; id != "" && !r.gone[strings.ToLower(id)] {
		return id
	}
	for _, key := range a.Keys {
		if id := s.ids[key]; id != "" && !r.gone[strings.ToLower(id)] {
			return id
		}
	}
	return ""
}

// id is the one given the artist, or the first a source has beside them.
func (r *creditReader) id(a model.CreditArtist) string {
	if a.Given {
		return a.MBID
	}
	for _, s := range r.from {
		if id := r.beside(s, a); id != "" {
			return id
		}
	}
	if r.FoundIDs {
		return a.MBID
	}
	return ""
}

// listed is the people of a credit whose ids are being put together, and who has one.
type listed struct {
	ids, known, without, found []string
}

func (l *listed) add(name, id string, a model.CreditArtist) {
	l.ids = append(l.ids, id)
	switch {
	case id != "":
		l.known = append(l.known, name)
		return
	case a.Found:
		l.found = append(l.found, name)
	}
	l.without = append(l.without, name)
}

// apart is the people the file tells name to be, or told, nil where it is one.
func (r *creditReader) apart(name string) []string {
	if len(identity.CreditParts(name)) < 2 {
		return nil
	}
	for _, s := range r.from {
		if people := s.tells(name); people != nil {
			return people
		}
	}
	return nil
}

// stands reports whether a credit of the file, or one taken off it, is of the people credited
// now, whom its ids still pair with, and names them one by one, as many as there are ids.
func (r *creditReader) stands(s statedCredit, text string) (each []string, ok bool) {
	if !s.isOf(r.Artists, text) || slices.ContainsFunc(s.IDs, func(id string) bool { return r.gone[strings.ToLower(id)] }) {
		return nil, false
	}
	if len(s.IDs) == 0 && slices.ContainsFunc(r.Artists, func(a model.CreditArtist) bool { return a.Given && a.MBID != "" }) {
		return nil, false
	}
	names := make([]string, len(r.Artists))
	for i, a := range r.Artists {
		names[i] = a.Name
		if people := r.apart(a.Name); people != nil {
			each = append(each, people...)
		} else {
			each = append(each, a.Name)
		}
	}
	people := identity.CreditPeople(text, names, each, len(s.IDs))
	if people == nil {
		// An artist who was two people to the file ("Alpha & Beta") can come to be one ("Omega").
		return each, s.people() == nil
	}
	return people, true
}

// rewrite makes the lists for the credit once it reads values.
func (r *creditReader) rewrite(w *model.CreditWrite, values []string) error {
	w.Is.Names = creditNames(r.Field, values, r.Book)
	l, each, err := r.lists(oneText(values))
	if err != nil {
		return err
	}
	w.Is.IDs = l.ids
	if len(l.known) > 0 && len(l.without) > 0 {
		w.Lacks, w.Without, w.Found = l.known, l.without, l.found
	}
	listed := len(r.was.Each) > 0 || slices.ContainsFunc(r.Taken, func(t model.CreditLists) bool { return len(t.Each) > 0 })
	if listed && !r.KeepEach {
		w.Is.Each = each
	}
	return nil
}

// lists are the ids and the names one by one to go beside the credit, whose text is text.
func (r *creditReader) lists(text string) (l listed, each []string, err error) {
	if each, ok := r.stands(r.was, text); ok {
		return listed{ids: r.was.IDs}, each, nil
	}
	given := false
	for _, a := range r.Artists {
		id := r.id(a)
		given = given || a.Given
		var people []string
		if id == "" && !a.Given {
			people = r.apart(a.Name)
		}
		if people == nil {
			l.add(a.Name, id, a)
			each = append(each, a.Name)
			continue
		}
		for _, name := range people {
			one, err := r.artist(name)
			if err != nil {
				return listed{}, nil, err
			}
			l.add(name, r.id(one), one)
			each = append(each, name)
		}
	}
	if len(l.without) == 0 {
		return l, each, nil
	}
	if !given {
		for _, t := range r.Taken {
			if len(t.IDs) == 0 || slices.Contains(t.IDs, "") {
				continue
			}
			if each, ok := r.stands(statedCredit{CreditLists: t, values: t.Names}, text); ok {
				return listed{ids: t.IDs}, each, nil
			}
		}
	}
	l.ids = nil
	return l, each, nil
}

// relist makes a credit's ids again for the people the file has it name, where they lack one given
// or hold one the catalog gave up.
func (r *creditReader) relist(w *model.CreditWrite) error {
	w.Relisted = true
	names, text := r.was.people(), oneText(r.was.values)
	// The whole text can be one artist, whoever else the file takes it for.
	whole := text != "" && slices.ContainsFunc(r.Artists, func(a model.CreditArtist) bool {
		return identity.NameKey(text) == identity.NameKey(a.Name) || slices.Contains(a.Keys, identity.NameKey(text))
	})
	switch {
	case whole:
		names = []string{text}
	case names == nil:
		names = r.was.Names
	}
	var l listed
	var lacks []string
	for _, name := range names {
		a, err := r.artist(name)
		if err != nil {
			return err
		}
		if a.Given && a.MBID != "" && !strings.EqualFold(r.beside(r.from[0], a), a.MBID) {
			lacks = append(lacks, name)
		}
		l.add(name, r.id(a), a)
	}
	stale := slices.ContainsFunc(r.was.IDs, func(id string) bool { return r.gone[strings.ToLower(id)] })
	switch {
	case len(lacks) == 0 && !stale:
	case len(l.without) == 0:
		w.Is.IDs = l.ids
		if whole && len(r.was.Each) > 1 && !r.KeepEach {
			w.Is.Each = names
		}
	default:
		if stale {
			w.Is.IDs = nil
		}
		if len(lacks) > 0 {
			w.Lacks, w.Without, w.Found = lacks, l.without, l.found
		}
	}
	return nil
}

// apply records the edits of the lists beside a credit that was was and comes to be values, in a
// file whose other credit is beside.
func (c Credited) apply(ed *waxlabel.Editor, was, beside statedCredit, values []string) (model.CreditWrite, error) {
	k := creditTags[c.Field]
	w := model.CreditWrite{Field: c.Field, Was: was.CreditLists, Is: was.CreditLists}
	var err error
	switch {
	case !slices.Equal(values, was.values):
		err = c.read(was, beside).rewrite(&w, values)
	case c.Relist:
		err = c.read(was, beside).relist(&w)
	}
	if err != nil {
		return w, err
	}
	setList(ed, k.ids, was.IDs, w.Is.IDs)
	setList(ed, k.each, was.Each, w.Is.Each)
	return w, nil
}

func setList(ed *waxlabel.Editor, k tag.Key, was, is []string) {
	switch {
	case slices.Equal(was, is):
	case len(is) == 0:
		ed.Clear(k)
	default:
		ed.Set(k, is...)
	}
}

// splitIDList is the ids a file lists in values. An ID3v2.3 tag has no separator of its own,
// so taggers join a list with one ("/" in Picard and beets as they come, "; " as Picard's
// manual has it), which no MusicBrainz id holds. A value that is not ids joined stays whole.
func splitIDList(values []string) []string {
	var out []string
	for _, v := range trimAll(values) {
		parts := trimAll(strings.FieldsFunc(v, func(r rune) bool { return r == '/' || r == ';' }))
		if len(parts) == 0 || slices.ContainsFunc(parts, func(p string) bool { return !model.IsMBID(p) }) {
			parts = []string{v}
		}
		out = append(out, parts...)
	}
	return out
}
