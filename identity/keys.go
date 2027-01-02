package identity

import (
	"iter"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/colespringer/waxbin/internal/pathx"
)

// MatchKey normalizes a display string into a dedup key: lowercased, diacritics
// stripped, punctuation/separators folded to single spaces, and surrounding
// space trimmed. It is the join key behind normalized entities (genre, artist,
// release_group), so "Hip-Hop"/"hip hop" and "Beyoncé"/"Beyonce" each resolve to
// one row. Stripping diacritics matches the FTS tokenizer (unicode61
// remove_diacritics 2), so an entity and its search index fold the same way. It
// is deliberately lossy and must never be shown to users; the canonical display
// name is stored alongside.
func MatchKey(s string) string {
	// NFD decomposes accented letters into a base letter plus combining marks, so
	// the marks can be dropped uniformly (precomposed "é" -> "e" + U+0301 -> "e").
	s = norm.NFD.String(strings.ToLower(s))
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true // leading-space suppression
	for _, r := range s {
		switch {
		case unicode.IsMark(r):
			continue // drop combining marks (diacritics) entirely, no space
		case isWordRune(r):
			b.WriteRune(r)
			lastSpace = false
		default:
			// Punctuation, symbols, separators (any script, incl. fullwidth/CJK)
			// fold to a single space: "AC/DC" -> "ac dc", "東京（Live）" -> "東京 live".
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
		}
	}
	return strings.TrimRight(b.String(), " ")
}

// isWordRune reports whether r is kept verbatim in a match key: an ASCII letter
// or digit, or any non-ASCII Unicode letter or digit (CJK, Greek, Cyrillic, ...).
// Combining marks are handled (dropped) by the caller before this is consulted.
func isWordRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		return true
	case r > 0x7f:
		return unicode.IsLetter(r) || unicode.IsDigit(r)
	default:
		return false
	}
}

// VariousArtists is who a compilation naming no album artist is filed under.
const VariousArtists = "Various Artists"

// NameKey is the key an artist's name files under. It is the name's MatchKey, or for a name of
// symbols alone ("!!!", "+/-"), which that folds to nothing, those symbols. One of dashes and other
// separators is nobody's, since taggers fill an empty artist with one, and so is one with a
// question mark: "????" is what is left of any name saved in a character set without its letters.
func NameKey(name string) string {
	if key := MatchKey(name); key != "" {
		return key
	}
	symbols := symbolsOf(name)
	if strings.Trim(symbols, separators) == "" || strings.ContainsAny(symbols, "?\ufffd") {
		return ""
	}
	return symbols
}

// TitleKey is NameKey for the title of an album or a release group. A dash is a title, as Ed
// Sheeran's "-" is (AlbumTitle says when), and so is one question mark. Symbols stand beside the
// words of an edition, so "+ (Deluxe)" and "= (Deluxe)" are two titles.
func TitleKey(title string) string {
	outside, held := cutBrackets(title)
	if !namesEdition(held) || MatchKey(outside) != "" {
		if key := MatchKey(title); key != "" {
			return key
		}
		outside, held = title, ""
	}
	symbols := symbolsOf(outside)
	if symbols != "-" && strings.Trim(symbols, separators+"?\ufffd") == "" && symbols != "?" {
		symbols = ""
	}
	return strings.TrimSpace(symbols + " " + held)
}

// AlbumTitle is the title of a track's album, "" for none. A lone dash is one only on a track that
// states an album artist (StatedAlbumArtist), as a store's files do: it is also what fills the
// field of a radio rip.
func AlbumTitle(title, albumArtist string) string {
	if albumArtist == "" && TitleKey(title) == "-" {
		return ""
	}
	return title
}

// separators are the marks that name nothing on their own. Every sort of dash is read as "-".
const separators = "-_.,;:/\\|\u00b7\u2022\u2026"

// symbolsOf is a name of symbols as its keys hold it.
func symbolsOf(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r), unicode.IsMark(r), unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		case unicode.Is(unicode.Dash, r):
			return '-'
		}
		return r
	}, norm.NFC.String(strings.ToLower(s)))
}

// editionWords are what the brackets behind a title say of an edition of it.
var editionWords = map[string]bool{
	"deluxe": true, "edition": true, "version": true, "remaster": true, "remastered": true, "remixes": true,
	"expanded": true, "extended": true, "bonus": true, "anniversary": true, "special": true, "limited": true,
	"collector": true, "collectors": true, "complete": true, "explicit": true, "clean": true, "live": true,
	"acoustic": true, "instrumental": true, "instrumentals": true, "tour": true, "ep": true, "single": true,
}

// namesEdition reports whether key, of a title's brackets, is about an edition: a word for one, or
// a year.
func namesEdition(key string) bool {
	for w := range strings.FieldsSeq(key) {
		if _, err := strconv.Atoi(w); err == nil || editionWords[w] {
			return true
		}
	}
	return false
}

// cutBrackets takes the brackets that hold a letter or a digit out of s, and returns what is
// left and the match key of what they held.
func cutBrackets(s string) (outside, held string) {
	closes := bracketPairs(s)
	var out, in strings.Builder
	end, read := 0, 0
	for i := range s {
		at, ok := closes[i]
		if i < read || !ok {
			continue
		}
		_, size := utf8.DecodeRuneInString(s[at:])
		read = at + size
		if inside := s[i:read]; MatchKey(inside) != "" {
			out.WriteString(s[end:i])
			in.WriteString(inside)
			end = read
		}
	}
	out.WriteString(s[end:])
	return out.String(), MatchKey(in.String())
}

// bracketPairs maps where each bracket of s opens to where it closes. One never closed is a
// symbol like any other, and is left out.
func bracketPairs(s string) map[int]int {
	pairs := map[int]int{}
	var open []int
	for i, r := range s {
		switch {
		case unicode.Is(unicode.Ps, r):
			open = append(open, i)
		case unicode.Is(unicode.Pe, r) && len(open) > 0:
			pairs[open[len(open)-1]] = i
			open = open[:len(open)-1]
		}
	}
	return pairs
}

// genreSplit are the in-tag genre separators. A multi-genre tag like
// "Rock; Pop / Indie" splits into three before normalization.
const genreSplit = ";/\\"

// SplitGenres splits a raw genre tag into trimmed, de-duplicated display names.
// Duplicates are removed by match key, preserving the first-seen display casing.
func SplitGenres(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return strings.ContainsRune(genreSplit, r)
	})
	var out []string
	seen := make(map[string]bool, len(fields))
	for _, f := range fields {
		name := strings.TrimSpace(f)
		if name == "" {
			continue
		}
		mk := MatchKey(name)
		if mk == "" || seen[mk] {
			continue
		}
		seen[mk] = true
		out = append(out, name)
	}
	return out
}

// creditSplitRe are the UNAMBIGUOUS separators between credited people in one tag
// value: a semicolon, slash, or ampersand ("Gaiman & Pratchett", "A; B", "A / B").
// It deliberately does NOT split on a bare comma (also the "Last, First" name
// format) or the word "and" (common inside a single entity, e.g. a publisher), so a
// single credited person is not shattered into bogus contributor entities.
var creditSplitRe = regexp.MustCompile(`\s*[;/&]\s*`)

// SplitCredits splits a combined credit string (authors or narrators) into trimmed
// individual names, dropping empties. It is the canonical splitter shared by the
// metadata adapter, the scanner, and the field-edit path, so every path that turns a
// credit string into contributor entities splits it the same way.
func SplitCredits(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := creditSplitRe.Split(s, -1)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// CrewNames is the people the values of a role's tag name, a producer's or a lyricist's: a value
// each where the file states several, else one value taken apart. Each is named once and one that
// names nobody (NameKey) left out.
//
// One value is parted at its semicolons, or where it has none at its slashes, which are how an
// ID3v2.3 tag lists several, or at its commas where those can only be a list's (commaNames). It is
// not at an ampersand as SplitCredits does: each name makes an artist, and "Jimmy Jam & Terry Lewis"
// is the one MusicBrainz has. What stands in brackets is part of a name ("Ann (vocals/keys)"). A value
// that is one of artists, whom the song is by, is that one: "AC/DC" produced themselves.
func CrewNames(values []string, artists ...string) []string {
	if len(values) == 1 {
		one := values[0]
		own := func(credited string) bool {
			name, _ := SplitPerformer(credited)
			key := NameKey(name)
			return slices.ContainsFunc(artists, func(a string) bool { return NameKey(a) == key })
		}
		if !own(one) {
			if values = splitOutsideBrackets(one, ";"); len(values) == 1 {
				values = splitOutsideBrackets(one, "/")
			}
			if len(values) == 1 {
				values = commaNames(one, own)
			}
		}
	}
	var out []string
	seen := make(map[string]bool, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if key := NameKey(v); key != "" && !seen[key] {
			seen[key] = true
			out = append(out, v)
		}
	}
	return out
}

// commaNames parts a list of names joined with commas, as beets wrote lyricists, arrangers and
// remixers until 2.9, and gives s back whole where it can be one name: "Lennon, John", "Tyler, The
// Creator", "Harry Connick, Jr.", "Crosby, Stills, Nash & Young". It is a list where it names
// somebody the song is by (own), where each part has two words or more, or where there are three
// parts or more, one of two words and the last joined to nobody.
func commaNames(s string, own func(string) bool) []string {
	var parts []string
	for _, p := range splitOutsideBrackets(s, ",") {
		if key := NameKey(p); len(parts) > 0 && (!strings.HasPrefix(p, " ") || key == "jr" || key == "sr") {
			parts[len(parts)-1] += "," + p
		} else {
			parts = append(parts, p)
		}
	}
	var names []string
	list, long := false, 0
	for i := 0; i < len(parts); {
		end := len(parts) // of the longest name of the song's own that starts here, commas and all
		for end > i+1 && !own(strings.Join(parts[i:end], ",")) {
			end--
		}
		name := strings.TrimSpace(strings.Join(parts[i:end], ","))
		list = list || own(name)
		if len(strings.Fields(name)) > 1 {
			long++
		}
		names, i = append(names, name), end
	}
	joined := strings.Fields(strings.ToLower(names[len(names)-1]))
	if list || long == len(names) ||
		len(names) > 2 && long > 0 && !slices.Contains(joined, "&") && !slices.Contains(joined, "and") {
		return names
	}
	return []string{s}
}

// Performers is a performer credit's names, which say what each one played, "Ann (guitar)", with
// somebody named for several instruments named once for all of them, "Ann (guitar, lead vocals)",
// where they were named first.
func Performers(credited []string) []string {
	type performer struct{ name, instruments string }
	var out []performer
	at := map[string]int{}
	for _, c := range credited {
		name, instruments := SplitPerformer(c)
		key := NameKey(name)
		i, named := at[key]
		if !named {
			i = len(out)
			at[key], out = i, append(out, performer{name: name})
		}
		out[i].instruments = AddInstruments(out[i].instruments, instruments)
	}
	names := make([]string, len(out))
	for i, p := range out {
		names[i] = JoinPerformer(p.name, p.instruments)
	}
	return names
}

// SplitPerformer takes a performer apart into the name and what the brackets at its end say they
// played or sang, "" for none. An instrument can have brackets of its own ("drums (drum set)").
func SplitPerformer(s string) (name, instruments string) {
	s = strings.TrimSpace(s)
	for open, shut := range bracketPairs(s) {
		if s[open] == '(' && shut == len(s)-1 {
			name, instruments = strings.TrimSpace(s[:open]), AddInstruments("", s[open+1:shut])
		}
	}
	if NameKey(name) == "" || instruments == "" {
		return s, ""
	}
	return name, instruments
}

// JoinPerformer is the performer SplitPerformer takes apart.
func JoinPerformer(name, instruments string) string {
	if instruments == "" {
		return name
	}
	return name + " (" + instruments + ")"
}

// AddInstruments is what somebody plays who is said to play held and more, each once.
func AddInstruments(held, more string) string {
	out := Instruments(held)
	for _, m := range Instruments(more) {
		if !slices.ContainsFunc(out, func(h string) bool { return strings.EqualFold(h, m) }) {
			out = append(out, m)
		}
	}
	return strings.Join(out, ", ")
}

// Instruments is each of the instruments a performer is said to play.
func Instruments(text string) []string {
	var out []string
	for _, i := range splitOutsideBrackets(text, ",;") {
		if i = strings.TrimSpace(i); i != "" {
			out = append(out, i)
		}
	}
	return out
}

// splitOutsideBrackets splits s at each of marks that stands in no closed pair of brackets.
func splitOutsideBrackets(s, marks string) []string {
	pairs := bracketPairs(s)
	var out []string
	from, shut := 0, 0
	for i, r := range s {
		if end, opens := pairs[i]; opens {
			shut = max(shut, end)
		}
		if i >= shut && strings.ContainsRune(marks, r) {
			out, from = append(out, s[from:i]), i+utf8.RuneLen(r)
		}
	}
	return append(out, s[from:])
}

// JoinCredits is the display the catalog stores beside a split credit's contributor
// rows: the names joined with ", ", so a column names exactly the people linked. A
// comma is not a separator SplitCredits knows, so the display does not split back; an edit
// of it is read against the list it shows (EditedCredit).
func JoinCredits(names []string) string { return strings.Join(names, creditJoin) }

const creditJoin = ", "

// EditedCredit is the names a credit of several reads once its display (JoinCredits) was
// edited to text. A name the edit left standing is one still, and what stands beside it is
// split as any credit is, by split. It is nil for text that is a credit of its own: one
// naming none of them, or closing on several of them made one ("Earth, Wind & Fire").
func EditedCredit(text string, names []string, split func(string) []string) []string {
	if len(names) < 2 {
		return nil
	}
	held := make(map[string]bool, len(names))
	for _, n := range names {
		held[NameKey(n)] = true
	}
	var out []string
	from, stood := 0, false
	for _, sp := range divideCredit(text, listMarks).names(held) {
		out = append(out, split(strings.Trim(text[from:sp.Start], creditJoin))...)
		out = append(out, sp.Name)
		from, stood = sp.End, true
	}
	if !stood {
		return nil
	}
	last := split(strings.Trim(text[from:], creditJoin))
	if slices.ContainsFunc(last, func(n string) bool { return len(CreditNameSpans(n, held)) > 1 }) {
		return nil
	}
	return append(out, last...)
}

// SpelledCredit takes a credit's display (JoinCredits) apart into the names it joins, each as
// the display spells it. artists holds the match keys each artist of the credit goes by, in
// credited order; one the display names twice, as it does two a merge made one, is named
// twice. It is nil for a display that is not those names joined.
func SpelledCredit(display string, artists [][]string) []string {
	who := make(map[string]int, len(artists))
	for i, keys := range artists {
		for _, k := range keys {
			who[k] = i
		}
	}
	c, sizes := divideCredit(display, listMarks), wordCounts(maps.Keys(who))
	var out []string
	due := 0 // how many of the artists were named so far
	for i := 0; i < len(c.parts); {
		at := 0
		end := c.name(i, sizes, func(key string) bool {
			a, ok := who[key]
			at = a
			return ok && a <= due
		})
		if end == i {
			return nil
		}
		out = append(out, c.span(i, end).Name)
		i, due = end, max(due, at+1)
	}
	if due < len(artists) {
		return nil
	}
	return out
}

// CreditDisplay splits a credit into the people it names (SplitCredits) and the display
// stored beside them (JoinCredits): "A & B" is two people shown as "A, B". Text naming
// nobody, empty or separators alone, gives neither, so it reads as no credit.
func CreditDisplay(raw string) (names []string, display string) {
	names = SplitCredits(raw)
	return names, JoinCredits(names)
}

// performerSplitRe are the separators between artists in a MUSIC credit: a featuring
// marker ("feat", "feat.", "ft", "ft.", "featuring", "vs", "vs.") standing as its own
// word so a name containing the letters survives ("Ftera", "Vsevolod"), a semicolon,
// or a slash with whitespace on both sides. A featuring marker can open brackets too
// (guestOpenRe).
var performerSplitRe = regexp.MustCompile(`(?i)(?:\s+(?:feat|ft|featuring|vs)\.?\s+|\s*;\s*|\s+/\s+)`)

// guestOpenRe opens the brackets of a guest, "A (feat. B)", and guestCloseRe closes them, with
// the mark or word before a name that follows. Both are marks between people and no part of a name.
var (
	guestOpenRe  = regexp.MustCompile(`(?i)\s*\p{Ps}\s*(?:feat|ft|featuring|vs)(?:\.\s*|\s+)`)
	guestCloseRe = regexp.MustCompile(`^\p{Pe}\s*(?:[,;/&+]\s*|(?:(?i:and|with)|x)\s+)?`)
)

// guest is the brackets around a guest: the mark that opens them, and where the bracket that
// closes them stands and ends and where a name after it can begin, all 0 for brackets never closed.
type guest struct {
	mark            []int
	shut, end, next int
}

// guestsIn returns the brackets around the guests of s, in the order they open.
func guestsIn(s string) []guest {
	marks := guestOpenRe.FindAllStringIndex(s, -1)
	if marks == nil {
		return nil
	}
	closes := bracketPairs(s)
	out := make([]guest, len(marks))
	opens := make(map[int]int, len(marks)) // the guest each bracket opens for
	for i, m := range marks {
		out[i].mark = m
		opens[m[0]+strings.IndexFunc(s[m[0]:], func(r rune) bool { return unicode.Is(unicode.Ps, r) })] = i
	}
	for open, i := range opens {
		if at, ok := closes[open]; ok {
			_, size := utf8.DecodeRuneInString(s[at:])
			out[i].shut, out[i].end = at, at+size
			out[i].next = at + guestCloseRe.FindStringIndex(s[at:])[1]
			// Other brackets behind the guest's, "[Remix]", name nobody.
			for {
				shut, ok := closes[out[i].next]
				if _, another := opens[out[i].next]; another || !ok {
					break
				}
				_, size := utf8.DecodeRuneInString(s[shut:])
				out[i].next = shut + size
				out[i].next += len(s[out[i].next:]) - len(strings.TrimLeftFunc(s[out[i].next:], unicode.IsSpace))
			}
		}
	}
	return out
}

// creditMarks finds the marks a credit is divided at: those of re, and with guests the brackets
// around a guest.
type creditMarks struct {
	re     *regexp.Regexp
	guests bool
}

var (
	performerMarks = creditMarks{performerSplitRe, true}
	displayMarks   = creditMarks{creditMarkRe, true}
	listMarks      = creditMarks{creditCommaRe, false}
)

// in returns where the marks of s stand, by where they begin. Two can overlap.
func (c creditMarks) in(s string) [][]int {
	marks := c.re.FindAllStringIndex(s, -1)
	if !c.guests {
		return marks
	}
	guests := guestsIn(s)
	if guests == nil {
		return marks
	}
	for _, g := range guests {
		marks = append(marks, g.mark)
		if g.end > 0 {
			marks = append(marks, []int{g.shut, g.next})
		}
	}
	slices.SortStableFunc(marks, func(a, b []int) int { return a[0] - b[0] })
	return marks
}

// SplitPerformerCredit splits a music artist credit into the individual artists it
// names, de-duplicated by NameKey keeping the first-seen casing, since these go
// straight into item_contributor with a gapless position per artist.
//
// It deliberately does NOT reuse SplitCredits, which books use. That splitter breaks
// on "&" and on a bare "/", and band names are full of both: "AC/DC", "Hall & Oates",
// "Simon & Garfunkel", "Sly & the Family Stone", "Earth, Wind & Fire" would each
// become two artists. A comma, "with", and a bare "x" are excluded for the same
// reason.
//
// The asymmetry is what decides every one of those: a wrong split creates artist rows
// no later pass removes, while a missed split only leaves a credit as coarse as it
// already was, which a user can fix with `credit --role artist`. So a real joint
// credit like "Jay-Z & Alicia Keys" stays whole, and that is the cheaper mistake.
func SplitPerformerCredit(s string) []string {
	var out []string
	seen := make(map[string]bool, 4)
	for _, sp := range PerformerCreditSpans(s) {
		mk := NameKey(sp.Name)
		if seen[mk] {
			continue
		}
		seen[mk] = true
		out = append(out, sp.Name)
	}
	return out
}

// CreditReadings returns the lists of artists text may be the credit of, for a caller who has the
// text alone: one artist, those SplitPerformerCredit finds in it, and those between all its marks
// (CreditParts), as a person parts "Simon & Garfunkel" or writes "Queen, David Bowie". It is nil for
// text naming nobody.
func CreditReadings(text string) [][]string {
	text = strings.TrimSpace(text)
	if NameKey(text) == "" {
		return nil
	}
	out := [][]string{{text}}
	for _, names := range [][]string{SplitPerformerCredit(text), CreditParts(text)} {
		if len(names) > 1 && !slices.ContainsFunc(out, func(o []string) bool { return slices.Equal(o, names) }) {
			out = append(out, names)
		}
	}
	return out
}

// CreditFirsts returns each name text can begin with, from its start to one of its marks or its end:
// whichever people it credits, the first is one of these ("Tyler", "Tyler, The Creator").
func CreditFirsts(text string) []string {
	var out []string
	for _, sp := range spansBetween(displayMarks, text) {
		if first := strings.TrimSpace(text[:sp.End]); NameKey(first) != "" {
			out = append(out, first)
		}
	}
	return out
}

// CreditBegins reports whether a credit's text begins with an artist filed under one of keys, alone or ahead
// of others: "Prince" and "Prince & The Revolution" do with Prince.
func CreditBegins(text string, keys map[string]bool) bool {
	return slices.ContainsFunc(CreditFirsts(text), func(first string) bool { return keys[NameKey(first)] })
}

// PerformerNames is the artists a music credit names: those stated one by one, else what
// SplitPerformerCredit makes of its text, else the whole text where that is several names and the
// file lists one id for them, which overrules the split ("Earth, Wind & Fire").
func PerformerNames(raw string, stated, ids []string) []string {
	if len(stated) > 0 {
		return stated
	}
	names := SplitPerformerCredit(raw)
	if len(names) > 1 && len(ids) == 1 && strings.TrimSpace(ids[0]) != "" {
		return []string{strings.TrimSpace(raw)}
	}
	return names
}

// StatedAlbumArtist is the album artist a file states: the text as it stands, one that names a
// guest included, or the first where a list of them is. It is "" where that names nobody (NameKey),
// as the dash does that fills an empty field.
func StatedAlbumArtist(albumArtist string, stated []string) string {
	if len(stated) > 0 {
		albumArtist = stated[0]
	}
	if NameKey(albumArtist) == "" {
		return ""
	}
	return albumArtist
}

// AlbumAnchor is the artist a track's album is filed under: the one it states (StatedAlbumArtist).
// A track stating none is filed under the first of its performers (PerformerNames), so that a guest
// on one song does not part it from the rest, and a compilation's under VariousArtists. iTunes flags
// one artist's best-of as a compilation too, which no song of it says alone: compilation is false for
// one the store found to be that artist's (model.Track.OwnCompilation).
func AlbumAnchor(albumArtist string, stated []string, compilation bool, performers []string) string {
	switch name := StatedAlbumArtist(albumArtist, stated); {
	case name != "":
		return name
	case compilation:
		return VariousArtists
	case len(performers) > 0:
		return performers[0]
	}
	return ""
}

// CreditSpan is one name of a credit and the bytes of the text it stands on.
type CreditSpan struct {
	Name       string
	Start, End int
}

// PerformerCreditSpans returns the names SplitPerformerCredit finds in a music artist
// credit with where each stands, a repeated name every time, so one name can be replaced
// and the rest of the text left as written.
func PerformerCreditSpans(s string) []CreditSpan {
	out := spansBetween(performerMarks, s)
	return slices.DeleteFunc(out, func(sp CreditSpan) bool { return NameKey(sp.Name) == "" })
}

// creditMarkRe are the marks and words a display puts between the people it credits. They
// are wider than what either splitter divides by, since they only bound a name already
// known to be credited (CreditNameSpans) and never make one.
var creditMarkRe = regexp.MustCompile(`(?i)\s*[,;/&+]\s*|\s+(?:feat|ft|featuring|vs|and|with|(?-i:x))\.?\s+`)

// CreditNameSpans returns the places in a credit's display where a name folding to one of
// keys stands whole, from one mark between people to another.
func CreditNameSpans(display string, keys map[string]bool) []CreditSpan {
	return divideCredit(display, displayMarks).names(keys)
}

// NameSet is a list of names to find in the text of credits.
type NameSet struct {
	keys  map[string]bool
	sizes []int
}

// NameSetOf is the set of names, by their keys (NameKey).
func NameSetOf(names []string) NameSet {
	keys := make(map[string]bool, len(names))
	for _, n := range names {
		keys[NameKey(n)] = true
	}
	return NameSet{keys, wordCounts(maps.Keys(keys))}
}

// In returns the people of a credit's text as it spells them, where it names some of the set and
// nobody else, and nil otherwise. It knows them by their keys, so any mark may stand
// between two of them, a comma or "&" included.
func (s NameSet) In(text string) []string {
	c := divideCredit(text, displayMarks)
	var out []string
	for i := 0; i < len(c.parts); {
		end := c.name(i, s.sizes, func(key string) bool { return s.keys[key] })
		if end == i {
			return nil
		}
		out = append(out, c.span(i, end).Name)
		i = end
	}
	return out
}

// CreditParts takes a credit's text apart at every mark that may stand between two people. It
// makes two of "Simon & Garfunkel", so it is only for a caller who knows how many there are.
func CreditParts(text string) []string {
	var out []string
	for _, sp := range spansBetween(displayMarks, text) {
		out = append(out, sp.Name)
	}
	return out
}

// CreditPeople is the people a file lists n ids for beside a credit. There is one for each of
// them in the credit's order, so they are whatever it says comes to as many: names, the credit
// as a scan reads it, text, the one artist a single id makes of it, each, the names one by one,
// or the parts of text ("Alpha & Beta" beside two). It is nil where nothing does.
func CreditPeople(text string, names, each []string, n int) []string {
	for _, people := range [][]string{names, {text}, each, CreditParts(text)} {
		if n > 0 && len(people) == n && !slices.Contains(people, "") {
			return people
		}
	}
	return nil
}

// CreditIDs pairs the ids a file lists beside a credit with its people (CreditPeople), by match
// key. An id of "" stands for none.
func CreditIDs(text string, names, each, ids []string) map[string]string {
	out := map[string]string{}
	for i, name := range CreditPeople(text, names, each, len(ids)) {
		if ids[i] != "" {
			out[NameKey(name)] = ids[i]
		}
	}
	return out
}

// creditCommaRe is the mark JoinCredits puts between names, with or without the space a
// person typing it leaves.
var creditCommaRe = regexp.MustCompile(`\s*,\s*`)

// dividedCredit is a credit's display taken apart at its marks, beside the words of its match
// key. A name can hold a mark itself ("Tyler, The Creator") and be longer than most credits,
// so names are looked for by their words, over as many parts as those take.
type dividedCredit struct {
	text    string
	parts   []CreditSpan
	symbols []string // the key of each part whose name is symbols, which no words make
	words   []string // every word of the text, its marks' own included
	from    []int    // where the words of each part begin and end
	to      []int
	guests  []guest // the brackets around guests that close, in the order they do
}

func divideCredit(text string, marks creditMarks) *dividedCredit {
	c := &dividedCredit{text: text, parts: spansBetween(marks, text)}
	if marks.guests {
		c.guests = slices.DeleteFunc(guestsIn(text), func(g guest) bool { return g.end == 0 })
		slices.SortFunc(c.guests, func(a, b guest) int { return a.shut - b.shut })
	}
	end := 0
	for _, p := range c.parts {
		c.words = append(c.words, strings.Fields(MatchKey(text[end:p.Start]))...)
		c.from = append(c.from, len(c.words))
		words, key := MatchKey(p.Name), NameKey(p.Name)
		if key == words {
			key = ""
		}
		c.symbols = append(c.symbols, key)
		c.words = append(c.words, strings.Fields(words)...)
		c.to = append(c.to, len(c.words))
		end = p.End
	}
	return c
}

// name returns the end of the longest name beginning at part i, or i for none. A name is a
// match key is accepts, of a number of words among sizes, which run from the greatest down.
func (c *dividedCredit) name(i int, sizes []int, is func(key string) bool) int {
	if key := c.symbols[i]; key != "" && is(key) {
		return i + 1
	}
	from := c.from[i]
	if from == c.to[i] {
		return i
	}
	for _, n := range sizes {
		if j, ok := slices.BinarySearch(c.to[i:], from+n); ok && is(strings.Join(c.words[from:from+n], " ")) {
			return i + j + 1
		}
	}
	return i
}

// span is the parts from i up to end as one, with the bracket that closes behind them where they
// hold the one that opens.
func (c *dividedCredit) span(i, end int) CreditSpan {
	from, to := c.parts[i].Start, c.parts[end-1].End
	at, _ := slices.BinarySearchFunc(c.guests, to, func(g guest, to int) int { return g.shut - to })
	for _, g := range c.guests[at:] {
		if g.mark[0] < from || strings.TrimSpace(c.text[to:g.shut]) != "" {
			break
		}
		to = g.end
	}
	return CreditSpan{c.text[from:to], from, to}
}

// names returns the places where a name of keys stands.
func (c *dividedCredit) names(keys map[string]bool) []CreditSpan {
	sizes := wordCounts(maps.Keys(keys))
	var out []CreditSpan
	for i := 0; i < len(c.parts); i++ {
		if end := c.name(i, sizes, func(key string) bool { return keys[key] }); end > i {
			out = append(out, c.span(i, end))
			i = end - 1
		}
	}
	return out
}

// wordCounts lists the numbers of words that keys have, the greatest first.
func wordCounts(keys iter.Seq[string]) []int {
	has := map[int]bool{}
	for k := range keys {
		has[len(strings.Fields(k))] = true
	}
	counts := slices.Sorted(maps.Keys(has))
	slices.Reverse(counts)
	return counts
}

// spansBetween returns the stretches of s between its marks, trimmed of space.
func spansBetween(marks creditMarks, s string) []CreditSpan {
	var out []CreditSpan
	start := 0
	for _, m := range append(marks.in(s), []int{len(s), len(s)}) {
		if m[0] < start {
			start = max(start, m[1])
			continue
		}
		part := s[start:m[0]]
		from := start + len(part) - len(strings.TrimLeftFunc(part, unicode.IsSpace))
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, CreditSpan{part, from, from + len(part)})
		}
		start = m[1]
	}
	return out
}

// ArtistKey is the entity-identity key for an artist: MBID when known, else the
// normalized name. Matches the track/release-group MBID-first convention.
// It has no callers, deliberately: see resolveArtist in store/sqlite/entities.go for
// why an artist is the one entity not keyed MBID-first.
func ArtistKey(mbid, name string) string {
	if m := strings.TrimSpace(mbid); m != "" {
		return "mbid:" + strings.ToLower(m)
	}
	return "name:" + NameKey(name)
}

// ReleaseGroupKey is the entity-identity key for a release group: MBID when
// known, else (primary-artist NameKey, the title's TitleKey). Returns "" when
// there is no title to key on (a non-album single is not grouped).
func ReleaseGroupKey(mbid, artistMatchKey, title string) string {
	if m := strings.TrimSpace(mbid); m != "" {
		return "mbid:" + strings.ToLower(m)
	}
	t := TitleKey(title)
	if t == "" {
		return ""
	}
	return "rg:" + artistMatchKey + "\x1f" + t
}

// AlbumKey is the entity-identity key for a specific release/edition: MBID when
// known, else (release-group key, disc total, folder). The folder keeps apart
// same-titled editions of one release group that sit in different folders. A track's
// year is no part of it, since the tracks of one release often disagree on it, so two
// same-titled records in one folder share a key unless an MBID or a title tells them
// apart. The segment the year once held stays empty, so a year-less album keeps the key
// it always had. Returns "" when the release-group key is empty.
func AlbumKey(mbid, releaseGroupKey string, discTotal int, folder string) string {
	if m := strings.TrimSpace(mbid); m != "" {
		return "mbid:" + strings.ToLower(m)
	}
	if releaseGroupKey == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("al:")
	b.WriteString(releaseGroupKey)
	b.WriteByte(0x1f)
	b.WriteByte(0x1f)
	b.WriteString(numOrEmpty(discTotal))
	b.WriteByte(0x1f)
	b.WriteString(MatchKey(folder))
	return b.String()
}

// KeyArtist returns the artist match key a release-group or album key is anchored on, and
// whether it is anchored on one: a key built on a MusicBrainz id is not.
func KeyArtist(key string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimPrefix(key, "al:"), "rg:")
	if !ok {
		return "", false
	}
	artist, _, ok := strings.Cut(rest, "\x1f")
	return artist, ok && artist != ""
}

// KeyTitle returns the match key of the title a release-group or album key names, empty for a
// key built on a MusicBrainz id.
func KeyTitle(key string) string {
	rest, ok := strings.CutPrefix(strings.TrimPrefix(key, "al:"), "rg:")
	if !ok {
		return ""
	}
	_, rest, _ = strings.Cut(rest, "\x1f")
	title, _, _ := strings.Cut(rest, "\x1f")
	return title
}

// RekeyArtist returns key, a release-group or album key, anchored on artistMatchKey: the
// key ReleaseGroupKey and AlbumKey make of the same title, disc total and folder under that
// artist. A key KeyArtist reads no artist in comes back as it is.
func RekeyArtist(key, artistMatchKey string) string {
	artist, ok := KeyArtist(key)
	if !ok {
		return key
	}
	return strings.Replace(key, "rg:"+artist+"\x1f", "rg:"+artistMatchKey+"\x1f", 1)
}

// discFolderRe matches a subfolder holding one disc of an album: "CD1", "Disc 2", "disk3".
var discFolderRe = regexp.MustCompile(`(?i)^(?:cd|disc|disk)\s*(\d{1,2})$`)

// AlbumFolder is the folder that keys the album of a file at path: the directory holding
// it, or the one above when that directory is a disc subfolder, since a disc folder names
// a disc rather than an edition and an album's discs in their own folders are one album.
// root is the library root holding the file, which is the edge of what the folders can
// name: a root called "CD1" is no disc folder. It is empty when the root is not known.
func AlbumFolder(root, path string) string {
	dir := filepath.Dir(path)
	if _, ok := folderDisc(root, dir); ok {
		return filepath.Dir(dir)
	}
	return dir
}

// FolderDisc reports the disc a file's folder names, when that folder is a disc
// subfolder inside root, the library root holding the file (empty when not known).
func FolderDisc(root, path string) (int, bool) {
	return folderDisc(root, filepath.Dir(path))
}

// folderDisc is DiscFolder for the directory dir, which names nothing when it is root.
func folderDisc(root, dir string) (int, bool) {
	if pathx.SamePath(root, dir) {
		return 0, false
	}
	return DiscFolder(filepath.Base(dir))
}

// DiscFolder reports whether a folder name is a disc subfolder, and the disc it names.
func DiscFolder(name string) (int, bool) {
	m := discFolderRe.FindStringSubmatch(name)
	if m == nil {
		return 0, false
	}
	n, _ := strconv.Atoi(m[1])
	return n, true
}

// numOrEmpty renders n for a key segment, treating 0 (an unknown disc count) as empty
// so it does not falsely distinguish two otherwise-equal keys.
func numOrEmpty(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}

// BookKey is the entity-identity key for an audiobook: ASIN when known, else
// ISBN, else (primary-author match key, normalized title, normalized edition).
// The edition segment keeps an abridged release distinct from the same title's
// unabridged one. It returns "" when there is no id and no title to key on, so a
// fully untitled book stays ungrouped (its files would otherwise all collapse
// together). Files sharing the key are the parts of one book.
func BookKey(asin, isbn, author, title, edition string) string {
	if a := strings.TrimSpace(asin); a != "" {
		return "asin:" + strings.ToLower(a)
	}
	if i := ISBNKey(isbn); i != "" {
		return "isbn:" + i
	}
	t := MatchKey(title)
	if t == "" {
		return ""
	}
	return "book:" + MatchKey(author) + "\x1f" + t + "\x1f" + MatchKey(edition)
}

// SeriesKey is the entity-identity key for a series: MBID when known, else the
// normalized name. Returns "" when there is no name.
func SeriesKey(mbid, name string) string {
	if m := strings.TrimSpace(mbid); m != "" {
		return "mbid:" + strings.ToLower(m)
	}
	n := MatchKey(name)
	if n == "" {
		return ""
	}
	return "series:" + n
}

// PodcastKey is the entity-identity key for a podcast feed: Podcasting 2.0
// <podcast:guid> when present, otherwise the normalized feed URL. The title is not
// part of identity, so a retitled show keeps its pid and episodes. Returns "" when
// neither input is usable.
func PodcastKey(guid, feedURL string) string {
	if g := strings.TrimSpace(guid); g != "" {
		return "pguid:" + strings.ToLower(g)
	}
	u := normalizeFeedURL(feedURL)
	if u == "" {
		return ""
	}
	return "feed:" + u
}

// EpisodeKey is the entity-identity key for one episode, scoped to its podcast so
// reused bare GUIDs cannot collide across feeds. Within a feed it prefers GUID,
// then enclosure URL, then title. Scoping by podcastKey keeps episode identity
// stable when a feed URL changes. Returns "" when there is nothing to key on.
func EpisodeKey(podcastKey, guid, enclosureURL, title string) string {
	if podcastKey == "" {
		return ""
	}
	var id string
	switch {
	case strings.TrimSpace(guid) != "":
		// A feed <guid> is opaque and case-sensitive per the RSS spec, so it is only
		// trimmed, not lowercased: two distinct case-differing guids must not merge.
		id = "g:" + strings.TrimSpace(guid)
	case normalizeFeedURL(enclosureURL) != "":
		id = "e:" + normalizeFeedURL(enclosureURL)
	default:
		t := MatchKey(title)
		if t == "" {
			return ""
		}
		id = "t:" + t
	}
	return "ep:" + podcastKey + "\x1f" + id
}

// normalizeFeedURL lowercases the scheme/host and trims a trailing slash so http
// and https, or a present/absent trailing slash, key the same. It preserves path
// and query case because paths can be case-sensitive and private-feed tokens can
// live in the query. Returns "" for a value with no usable characters.
func normalizeFeedURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	scheme := ""
	if i := strings.Index(s, "://"); i >= 0 {
		scheme = strings.ToLower(s[:i])
		s = s[i+3:]
	}
	// Lowercase the authority (host[:port]) up to the first path/query/fragment.
	rest := ""
	if j := strings.IndexAny(s, "/?#"); j >= 0 {
		s, rest = strings.ToLower(s[:j]), s[j:]
	} else {
		s = strings.ToLower(s)
	}
	// http and https share an identity (a feed served over both is one feed); other
	// schemes keep theirs.
	if scheme == "https" {
		scheme = "http"
	}
	out := s + rest
	if scheme != "" {
		out = scheme + "://" + out
	}
	return strings.TrimRight(out, "/")
}

// VirtualTrackKey is the entity-identity key for one virtual track carved out of a
// single-file album rip by a .cue sheet. It anchors on the backing file's essence
// hash plus the cue TRACK number and the track's start offset in CD frames,
// deliberately NOT its title, so retagging one track's name in the cue does not fork
// its identity across a rescan (offset-anchored, not title-anchored). The essence
// hash keeps two distinct rips from colliding, and the "vtrack:" namespace keeps a
// virtual track from ever sharing a key with a whole-file track keyed on the same
// essence.
func VirtualTrackKey(fileEssence string, trackNumber int, startFrames int64) string {
	return "vtrack:" + fileEssence + "\x1f" + strconv.Itoa(trackNumber) + "\x1f" + strconv.FormatInt(startFrames, 10)
}

// RekeyVirtualTrack returns key, a VirtualTrackKey of a rip whose file essence was prior,
// anchored on essence instead with its track number and start kept, and whether key was
// one of prior's.
func RekeyVirtualTrack(key, prior, essence string) (string, bool) {
	rest, ok := strings.CutPrefix(key, "vtrack:"+prior+"\x1f")
	if !ok {
		return key, false
	}
	return "vtrack:" + essence + "\x1f" + rest, true
}

// ISBNKey is the canonical form of an ISBN: the digits and the ISBN-10 check
// character 'X' (folded to lowercase) alone, so "978-0-13-468599-1" and
// "9780134685991" key the same, and so does a value carrying an "ISBN " prefix. It
// returns "" for a value with no usable characters.
//
// It is exported because the catalog stores it beside the raw value (book.isbn_key)
// and looks books up by it. The raw column keeps what the tag said, since that is what
// an on-disk write-back puts back; the key is what compares.
func ISBNKey(isbn string) string {
	var b strings.Builder
	for _, r := range isbn {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == 'x' || r == 'X':
			b.WriteByte('x')
		}
	}
	return b.String()
}
