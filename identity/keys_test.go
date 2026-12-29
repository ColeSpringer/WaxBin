package identity

import (
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMatchKey(t *testing.T) {
	cases := map[string]string{
		"Hip-Hop":        "hip hop",
		"hip hop":        "hip hop",
		"  R&B  ":        "r b",
		"AC/DC":          "ac dc",
		"The Beatles":    "the beatles", // article-stripping is a sort-key concern, not match
		"Drum & Bass":    "drum bass",
		"":               "",
		"!!!":            "",
		"Multiple   Spc": "multiple spc",
		// Diacritics are stripped to match the FTS tokenizer (remove_diacritics).
		"Sigur Rós":    "sigur ros",
		"Café del Mar": "cafe del mar",
		"Naïve-Remix":  "naive remix", // accent stripped, punctuation folds to space
		// Non-ASCII punctuation/separators fold to spaces while CJK letters stay:
		// fullwidth/CJK punctuation (（ ） ，) and an ideographic space.
		"東京（Live）": "東京 live",
		"夏，秋":      "夏 秋",
		"日本語":      "日本語",
	}
	for in, want := range cases {
		if got := MatchKey(in); got != want {
			t.Errorf("MatchKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNameKey(t *testing.T) {
	for in, want := range map[string]string{
		"Mike + The Mechanics":          "mike the mechanics",
		"Mike & The Mechanics":          "mike the mechanics",
		"Beyonc\u00e9":                  "beyonce",
		"(What's the Story) The Verve?": "what s the story the verve",
		"[Untitled]":                    "untitled",
		"+44":                           "44",

		"!!!":               "!!!",
		"! ! !":             "!!!",
		"!!! (Chk Chk Chk)": "chk chk chk",
		"+/-":               "+/-",
		"\u00a5$":           "\u00a5$",
		"\u00f7":            "\u00f7",
		"\u2764\ufe0f":      "\u2764",
		"( )":               "()",
		"()":                "()",
		":(":                ":(",
		":)":                ":)",

		"":          "",
		"  ":        "",
		"-":         "",
		"--":        "",
		"\u2013":    "",
		"_":         "",
		" - / - ":   "",
		"...":       "",
		"- (Queen)": "queen",

		// A tag saved in a character set its letters are not in.
		"?":            "",
		"????":         "",
		"???? & ????":  "",
		"?? (????)":    "",
		"\ufffd\ufffd": "",
	} {
		if got := NameKey(in); got != want {
			t.Errorf("NameKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// A title is a name, but for one of dashes alone, which is Ed Sheeran's fifth album.
func TestTitleKey(t *testing.T) {
	for in, want := range map[string]string{
		"OK Computer":        "ok computer",
		"\u00f7":             "\u00f7",
		"\u00d7 (Deluxe)":    "\u00d7 deluxe",
		"( )":                "()",
		"-":                  "-",
		"\u2010":             "-",
		"\u2212":             "-",
		"- (Deluxe)":         "- deluxe",
		"+ [Deluxe Edition]": "+ deluxe edition",
		"\u00f7 (2017)":      "\u00f7 2017",
		"( ) (Remastered)":   "() remastered",
		"(Deluxe)":           "deluxe",
		"[Untitled]":         "untitled",
		":)":                 ":)",
		"?":                  "?",
		// How the title is read.
		"\u2605 (Blackstar)": "blackstar",
		"\u00f7 (Divide)":    "divide",
		// What fills an empty field, and letters saved in a character set without them.
		"--":         "",
		"_":          "",
		"...":        "",
		"????? ????": "",
		"":           "",
		" ":          "",
	} {
		if got := TitleKey(in); got != want {
			t.Errorf("TitleKey(%q) = %q, want %q", in, got, want)
		}
	}
	artist := NameKey("Ed Sheeran")
	keys := map[string]string{}
	for _, title := range []string{"+", "\u00d7", "\u00f7", "=", "-", "+ (Deluxe)", "\u00d7 (Deluxe)", "\u00f7 (Deluxe)", "- (Deluxe)"} {
		k := ReleaseGroupKey("", artist, title)
		if other, taken := keys[k]; k == "" || taken {
			t.Errorf("%q and %q have one release group key, %q", title, other, k)
		}
		keys[k] = title
		if got := KeyTitle(AlbumKey("", k, 0, "/music/x")); got != TitleKey(title) {
			t.Errorf("KeyTitle of the album %q = %q, want %q", title, got, TitleKey(title))
		}
	}
}

func TestPerformerNames(t *testing.T) {
	for _, c := range []struct {
		name        string
		raw         string
		stated, ids []string
		want        []string
	}{
		{"split", "A feat. B", nil, nil, []string{"A", "B"}},
		{"an id each", "A feat. B", nil, []string{"1", "2"}, []string{"A", "B"}},
		{"one id for the whole", " A feat. B ", nil, []string{"1"}, []string{"A feat. B"}},
		{"a blank id", "A feat. B", nil, []string{" "}, []string{"A", "B"}},
		{"stated", "A feat. B, C", []string{"A feat. B", "C"}, []string{"1"}, []string{"A feat. B", "C"}},
		{"nobody", "-", nil, nil, nil},
	} {
		if got := PerformerNames(c.raw, c.stated, c.ids); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: PerformerNames = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestAlbumAnchor(t *testing.T) {
	for _, c := range []struct {
		name        string
		albumArtist string
		stated      []string
		compilation bool
		performers  []string
		want        string
	}{
		{"the first performer", "", nil, false, []string{"A", "B"}, "A"},
		{"a stated album artist", "A feat. B", nil, false, []string{"C"}, "A feat. B"},
		{"a filler for one", "-", nil, false, []string{"C"}, "C"},
		{"a filler on a compilation", "-", nil, true, []string{"C"}, VariousArtists},
		{"the first of several stated", "A, B", []string{"A", "B"}, false, []string{"C"}, "A"},
		{"a compilation", " ", nil, true, []string{"A"}, VariousArtists},
		{"a compilation with an album artist", "A", nil, true, []string{"B"}, "A"},
		{"nobody", "", nil, false, nil, ""},
	} {
		if got := AlbumAnchor(c.albumArtist, c.stated, c.compilation, c.performers); got != c.want {
			t.Errorf("%s: AlbumAnchor = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestMatchKeyFoldsToSameKey(t *testing.T) {
	// Different display casings/punctuation must collapse to one dedup key.
	for _, v := range []string{"Hip-Hop", "Hip Hop", "hip  hop", "HIP/HOP"} {
		if got := MatchKey(v); got != "hip hop" {
			t.Errorf("MatchKey(%q) = %q, want hip hop", v, got)
		}
	}
}

func TestMatchKeyFoldsDiacritics(t *testing.T) {
	// Accented and unaccented spellings of one name must resolve to one key, both
	// for precomposed and combining-mark forms, so they don't fragment into two
	// entities while the FTS (remove_diacritics) indexes them as one.
	precomposed := "Beyonc\u00e9" // é as a single rune
	combining := "Beyonce\u0301"  // e + combining acute accent
	for _, v := range []string{precomposed, combining, "BEYONCE", "beyonce"} {
		if got := MatchKey(v); got != "beyonce" {
			t.Errorf("MatchKey(%q) = %q, want beyonce", v, got)
		}
	}
}

func TestSplitGenres(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"Rock", []string{"Rock"}},
		{"Rock; Pop / Indie", []string{"Rock", "Pop", "Indie"}},
		{"Rock;Rock; rock", []string{"Rock"}}, // dedup by match key, keep first display
		{"  ", nil},
		{"Hip-Hop\\Rap", []string{"Hip-Hop", "Rap"}},
	}
	for _, c := range cases {
		got := SplitGenres(c.in)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("SplitGenres(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestSplitPerformerCredit(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"plain", "Jay-Z", []string{"Jay-Z"}},
		{"feat with a period", "Jay-Z feat. Alicia Keys", []string{"Jay-Z", "Alicia Keys"}},
		{"feat without one", "Jay-Z feat Alicia Keys", []string{"Jay-Z", "Alicia Keys"}},
		{"ft", "Jay-Z ft. Alicia Keys", []string{"Jay-Z", "Alicia Keys"}},
		{"featuring", "Jay-Z Featuring Alicia Keys", []string{"Jay-Z", "Alicia Keys"}},
		{"vs", "Run-D.M.C. vs. Jason Nevins", []string{"Run-D.M.C.", "Jason Nevins"}},
		{"semicolon", "A; B", []string{"A", "B"}},
		{"spaced slash", "A / B", []string{"A", "B"}},
		{"markers compose", "A; B feat. C", []string{"A", "B", "C"}},
		{"dedup keeps the first casing", "Jay-Z feat. JAY-Z", []string{"Jay-Z"}},
		{"blank", "   ", nil},

		// Band names are full of the separators SplitCredits uses for book authors, so
		// none of them splits here. A wrong split creates artist rows nothing removes;
		// a missed one leaves a coarse credit the user can fix with `credit`.
		{"slash inside a name", "AC/DC", []string{"AC/DC"}},
		{"ampersand band", "Hall & Oates", []string{"Hall & Oates"}},
		{"ampersand band 2", "Simon & Garfunkel", []string{"Simon & Garfunkel"}},
		{"ampersand band 3", "Sly & the Family Stone", []string{"Sly & the Family Stone"}},
		{"comma and ampersand", "Earth, Wind & Fire", []string{"Earth, Wind & Fire"}},
		// The cost of the rule above: a real joint credit joined by "&" stays whole.
		{"joint credit joined by an ampersand", "Jay-Z & Alicia Keys", []string{"Jay-Z & Alicia Keys"}},

		{"comma alone", "Crosby, Stills, Nash", []string{"Crosby, Stills, Nash"}},
		{"with", "Tom Petty with the Heartbreakers", []string{"Tom Petty with the Heartbreakers"}},
		{"bare x", "Skrillex x Diplo", []string{"Skrillex x Diplo"}},
		{"marker inside a word", "Ftera Vsevolod", []string{"Ftera Vsevolod"}},

		{"guest in brackets", "Santana (feat. Rob Thomas)", []string{"Santana", "Rob Thomas"}},
		{"square brackets", "Santana [ft. Rob Thomas]", []string{"Santana", "Rob Thomas"}},
		{"brackets without a space", "Santana (feat.Rob Thomas)", []string{"Santana", "Rob Thomas"}},
		{"fullwidth brackets", "Santana\uff08feat. Rob Thomas\uff09", []string{"Santana", "Rob Thomas"}},
		{"several guests in brackets", "Santana (feat. Rob Thomas; Dave Matthews)", []string{"Santana", "Rob Thomas", "Dave Matthews"}},
		{"a guest's own brackets", "Santana (feat. Seal (UK))", []string{"Santana", "Seal (UK)"}},
		{"brackets of a guest named bare", "Santana feat. Seal (UK)", []string{"Santana", "Seal (UK)"}},
		{"brackets cut off", "Santana (feat. Rob Thomas", []string{"Santana", "Rob Thomas"}},
		{"another after the brackets", "Santana (feat. Rob Thomas) & Seal", []string{"Santana", "Rob Thomas", "Seal"}},
		{"another by a word", "Santana (feat. Rob Thomas) and Seal", []string{"Santana", "Rob Thomas", "Seal"}},
		{"another by an x", "Santana (feat. Rob Thomas) x Seal", []string{"Santana", "Rob Thomas", "Seal"}},
		{"a word that begins alike", "Santana (feat. Rob Thomas), Andy", []string{"Santana", "Rob Thomas", "Andy"}},
		{"brackets behind a guest's", "Santana (feat. Rob Thomas) [Seal Remix] (Live)", []string{"Santana", "Rob Thomas"}},
		{"a guest behind those", "Santana (feat. Rob Thomas) [Remix] (feat. Seal)", []string{"Santana", "Rob Thomas", "Seal"}},
		{"brackets that name nobody new", "Nirvana (UK)", []string{"Nirvana (UK)"}},
		{"a word in brackets", "Fit (Featherweight)", []string{"Fit (Featherweight)"}},

		{"symbols", "!!!", []string{"!!!"}},
		{"symbols with a guest", "!!! feat. Mates of State", []string{"!!!", "Mates of State"}},
		{"a dash", "-", nil},
		{"a dash for a guest", "Queen; -", []string{"Queen"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := SplitPerformerCredit(c.in); !reflect.DeepEqual(got, c.want) {
				t.Errorf("SplitPerformerCredit(%q) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}

func TestArtistKeyMBIDFirst(t *testing.T) {
	withMBID := ArtistKey("ABC-123", "Some Name")
	if withMBID != "mbid:abc-123" {
		t.Errorf("ArtistKey with mbid = %q", withMBID)
	}
	if k := ArtistKey("", "The Beatles"); k != "name:the beatles" {
		t.Errorf("ArtistKey without mbid = %q", k)
	}
}

func TestReleaseGroupKey(t *testing.T) {
	amk := MatchKey("Radiohead")
	a := ReleaseGroupKey("", amk, "OK Computer")
	b := ReleaseGroupKey("", amk, "ok computer") // same RG by normalization
	if a != b {
		t.Errorf("release-group key not stable across casing: %q vs %q", a, b)
	}
	if ReleaseGroupKey("", amk, "") != "" {
		t.Error("a titleless release group should not be keyed (non-album single)")
	}
	if got := ReleaseGroupKey("mb-rg-1", amk, "OK Computer"); got != "mbid:mb-rg-1" {
		t.Errorf("mbid release-group key = %q", got)
	}
}

func TestAlbumKeyDisambiguatesByFolder(t *testing.T) {
	rg := ReleaseGroupKey("", MatchKey("Artist"), "Greatest Hits")
	a := AlbumKey("", rg, 0, "/music/Artist/GH-1999")
	b := AlbumKey("", rg, 0, "/music/Artist/GH-remaster")
	if a == b {
		t.Error("same-titled editions in different folders should get distinct album keys")
	}
	if AlbumKey("", "", 0, "/x") != "" {
		t.Error("an album with no release-group key should not be keyed")
	}
}

// TestAlbumKeyKeepsTheEmptyYearSlot: the key no longer names a year, and the segment the
// year held stays empty, so an album whose members never carried a year keeps the key a
// catalog already stores for it.
func TestAlbumKeyKeepsTheEmptyYearSlot(t *testing.T) {
	rg := ReleaseGroupKey("", MatchKey("Anderson .Paak"), "Malibu")
	want := "al:rg:anderson paak\x1fmalibu\x1f\x1f\x1fmusic anderson paak malibu"
	if got := AlbumKey("", rg, 0, "/music/Anderson .Paak/Malibu"); got != want {
		t.Errorf("AlbumKey = %q, want %q", got, want)
	}
	if got := AlbumKey("", rg, 2, "/music/Anderson .Paak/Malibu"); got != "al:rg:anderson paak\x1fmalibu\x1f\x1f2\x1fmusic anderson paak malibu" {
		t.Errorf("AlbumKey with a disc total = %q, want the total in its own segment", got)
	}
}

// TestAlbumFolder: a disc subfolder keys its album by the folder above it, and any other
// folder keys it by itself.
func TestAlbumFolder(t *testing.T) {
	for path, want := range map[string]string{
		filepath.Join("music", "Floyd", "The Wall", "CD1", "01.flac"):       filepath.Join("music", "Floyd", "The Wall"),
		filepath.Join("music", "Floyd", "The Wall", "Disc 2", "01.flac"):    filepath.Join("music", "Floyd", "The Wall"),
		filepath.Join("music", "Floyd", "The Wall", "disk03", "01.flac"):    filepath.Join("music", "Floyd", "The Wall"),
		filepath.Join("music", "Floyd", "The Wall", "Bonus", "01.flac"):     filepath.Join("music", "Floyd", "The Wall", "Bonus"),
		filepath.Join("music", "Floyd", "The Wall", "01.flac"):              filepath.Join("music", "Floyd", "The Wall"),
		filepath.Join("music", "Floyd", "CD Singles", "01.flac"):            filepath.Join("music", "Floyd", "CD Singles"),
		filepath.Join("music", "Floyd", "The Wall", "Disc 2 Live", "x.mp3"): filepath.Join("music", "Floyd", "The Wall", "Disc 2 Live"),
	} {
		if got := AlbumFolder("music", path); got != want {
			t.Errorf("AlbumFolder(%q) = %q, want %q", path, got, want)
		}
	}
}

// TestDiscFoldersStopAtTheLibraryRoot: a library root is the edge of the folders that can
// name a disc, however it is spelled, while a disc folder inside it still does, and a root
// that is not known leaves every folder to be judged by its name.
func TestDiscFoldersStopAtTheLibraryRoot(t *testing.T) {
	root := filepath.Join("rips", "CD1")
	loose := filepath.Join(root, "01.flac")
	inside := filepath.Join(root, "CD2", "01.flac")
	nested := filepath.Join(root, "Album", "Disc 2", "01.flac")
	for _, tc := range []struct {
		root, path, album string
		disc              int
	}{
		{root, loose, root, 0},
		{root, inside, root, 2},
		{root, nested, filepath.Join(root, "Album"), 2},
		{"", loose, "rips", 1},
		{filepath.Join("rips", "Other"), loose, "rips", 1},
	} {
		if got := AlbumFolder(tc.root, tc.path); got != tc.album {
			t.Errorf("AlbumFolder(%q, %q) = %q, want %q", tc.root, tc.path, got, tc.album)
		}
		disc, ok := FolderDisc(tc.root, tc.path)
		if disc != tc.disc || ok != (tc.disc > 0) {
			t.Errorf("FolderDisc(%q, %q) = %d, %v, want disc %d", tc.root, tc.path, disc, ok, tc.disc)
		}
	}
}

func TestBookKey(t *testing.T) {
	// ASIN wins over everything; ISBN next; then author+title+edition.
	if got := BookKey("B00X", "978-0-13-468599-1", "Tolkien", "The Hobbit", "Unabridged"); got != "asin:b00x" {
		t.Errorf("ASIN key = %q, want asin:b00x", got)
	}
	if got := BookKey("", "978-0-13-468599-1", "Tolkien", "The Hobbit", ""); got != "isbn:9780134685991" {
		t.Errorf("ISBN key = %q, want isbn:9780134685991 (separators stripped)", got)
	}
	// Edition distinguishes an abridged release from the unabridged one.
	un := BookKey("", "", "Tolkien", "The Hobbit", "Unabridged")
	ab := BookKey("", "", "Tolkien", "The Hobbit", "Abridged")
	if un == ab {
		t.Errorf("abridged and unabridged keyed the same: %q", un)
	}
	// Same author+title with no edition is stable across calls.
	if BookKey("", "", "Tolkien", "The Hobbit", "") != BookKey("", "", "tolkien", "the  hobbit", "") {
		t.Error("author/title key is not normalization-stable")
	}
	// No id and no title: ungrouped.
	if got := BookKey("", "", "Tolkien", "", ""); got != "" {
		t.Errorf("titleless book key = %q, want empty", got)
	}
}

func TestSeriesKey(t *testing.T) {
	if got := SeriesKey("mb-1", "Anything"); got != "mbid:mb-1" {
		t.Errorf("series MBID key = %q, want mbid:mb-1", got)
	}
	if SeriesKey("", "The Stormlight Archive") != SeriesKey("", "the stormlight archive") {
		t.Error("series name key is not normalization-stable")
	}
	if got := SeriesKey("", ""); got != "" {
		t.Errorf("empty series key = %q, want empty", got)
	}
}

// TestCreditDisplay: a credit splits into the people it names and joins back into the
// display stored beside them; a comma is not a separator, and text naming nobody gives
// neither names nor a display.
func TestCreditDisplay(t *testing.T) {
	for raw, want := range map[string]struct {
		names   []string
		display string
	}{
		"Terry Pratchett & Neil Gaiman": {[]string{"Terry Pratchett", "Neil Gaiman"}, "Terry Pratchett, Neil Gaiman"},
		"Le Guin, Ursula K.":            {[]string{"Le Guin, Ursula K."}, "Le Guin, Ursula K."},
		" / ":                           {nil, ""},
		"":                              {nil, ""},
	} {
		names, display := CreditDisplay(raw)
		if len(names) == 0 {
			names = nil
		}
		if !reflect.DeepEqual(names, want.names) || display != want.display {
			t.Errorf("CreditDisplay(%q) = (%v, %q), want (%v, %q)", raw, names, display, want.names, want.display)
		}
	}
	if got := JoinCredits(nil); got != "" {
		t.Errorf("JoinCredits(nil) = %q, want empty", got)
	}
}

// TestRekeyArtist: a release-group or album key anchored on one artist reads as the key the
// same title and folder make under another, and a key built on an id has no artist to move.
func TestRekeyArtist(t *testing.T) {
	names := []string{"The X", "X", "AC/DC", "Beyoncé", "日本語", "A feat. B"}
	for _, title := range []string{"One", "Rg: Two", "日本語"} {
		for _, from := range names {
			for _, to := range names {
				group := ReleaseGroupKey("", MatchKey(from), title)
				wantGroup := ReleaseGroupKey("", MatchKey(to), title)
				folder := filepath.Join("/lib", from, title)
				for _, k := range []struct{ key, want string }{
					{group, wantGroup},
					{AlbumKey("", group, 0, folder), AlbumKey("", wantGroup, 0, folder)},
					{AlbumKey("", group, 2, folder), AlbumKey("", wantGroup, 2, folder)},
				} {
					if artist, ok := KeyArtist(k.key); !ok || artist != MatchKey(from) {
						t.Errorf("KeyArtist(%q) = %q, %v, want %q", k.key, artist, ok, MatchKey(from))
					}
					if got := KeyTitle(k.key); got != MatchKey(title) {
						t.Errorf("KeyTitle(%q) = %q, want %q", k.key, got, MatchKey(title))
					}
					if got := RekeyArtist(k.key, MatchKey(to)); got != k.want {
						t.Errorf("RekeyArtist(%q) = %q, want %q", k.key, got, k.want)
					}
				}
			}
		}
	}
	const id = "12121212-1212-1212-1212-121212121212"
	for _, key := range []string{"", "beatles", "genre:hip hop", ReleaseGroupKey(id, "x", "One"), AlbumKey(id, "", 0, ""),
		AlbumKey("", ReleaseGroupKey(id, "x", "One"), 0, "/lib/One")} {
		if artist, ok := KeyArtist(key); ok {
			t.Errorf("KeyArtist(%q) = %q, want none", key, artist)
		}
		if title := KeyTitle(key); title != "" {
			t.Errorf("KeyTitle(%q) = %q, want none", key, title)
		}
		if got := RekeyArtist(key, "y"); got != key {
			t.Errorf("RekeyArtist(%q) = %q, want it unchanged", key, got)
		}
	}
}

// TestPerformerCreditSpans: each name of a credit comes with the bytes it stands on, a
// repeated one each time, and the names are the ones the splitter gives.
func TestPerformerCreditSpans(t *testing.T) {
	for _, c := range []struct {
		credit string
		want   []CreditSpan
	}{
		{"", nil},
		{"  ", nil},
		{"Alpha", []CreditSpan{{"Alpha", 0, 5}}},
		{" Alpha feat. Beta ", []CreditSpan{{"Alpha", 1, 6}, {"Beta", 13, 17}}},
		{"Alpha;Beta ; -; Gamma", []CreditSpan{{"Alpha", 0, 5}, {"Beta", 6, 10}, {"Gamma", 16, 21}}},
		{"Alpha; !!!", []CreditSpan{{"Alpha", 0, 5}, {"!!!", 7, 10}}},
		{"Alpha; ????", []CreditSpan{{"Alpha", 0, 5}}},
		{"Alpha (feat. Beta)", []CreditSpan{{"Alpha", 0, 5}, {"Beta", 13, 17}}},
		{"Alpha [ ft Beta (UK) ] & Gamma", []CreditSpan{{"Alpha", 0, 5}, {"Beta (UK)", 11, 20}, {"Gamma", 25, 30}}},
		{"AC/DC FT Beyoncé vs. ac/dc", []CreditSpan{{"AC/DC", 0, 5}, {"Beyoncé", 9, 17}, {"ac/dc", 22, 27}}},
		{"; feat. Alpha", []CreditSpan{{"feat. Alpha", 2, 13}}},
	} {
		if got := PerformerCreditSpans(c.credit); !reflect.DeepEqual(got, c.want) {
			t.Errorf("PerformerCreditSpans(%q) = %+v, want %+v", c.credit, got, c.want)
		}
	}
	// Every join of names by every separator reads back as the splitter's own expression
	// divides it.
	names := []string{"Alpha", "AC/DC", "Beyoncé", "日本語", "Vsevolod", "Ftera", "alpha", "!!!", "feat", "A & B", "Earth, Wind & Fire", "-", ""}
	seps := []string{" feat. ", " FT ", " featuring ", " vs. ", ";", " ; ", " / ", "  feat  ", " & ", ", ", "/"}
	for _, a := range names {
		for _, b := range names {
			for _, s1 := range seps {
				for _, s2 := range seps {
					credit := a + s1 + b + s2 + "Omega"
					var want, unique []string
					for _, part := range performerSplitRe.Split(credit, -1) {
						name := strings.TrimSpace(part)
						if NameKey(name) == "" {
							continue
						}
						want = append(want, name)
						if !slices.ContainsFunc(unique, func(u string) bool { return NameKey(u) == NameKey(name) }) {
							unique = append(unique, name)
						}
					}
					var got []string
					end := 0
					for _, sp := range PerformerCreditSpans(credit) {
						if sp.Start < end || credit[sp.Start:sp.End] != sp.Name {
							t.Fatalf("span %+v of %q does not stand on its name after byte %d", sp, credit, end)
						}
						got, end = append(got, sp.Name), sp.End
					}
					if !slices.Equal(got, want) || !slices.Equal(SplitPerformerCredit(credit), unique) {
						t.Fatalf("%q: spans %q and split %q, want %q and %q", credit, got, SplitPerformerCredit(credit), want, unique)
					}
				}
			}
		}
	}
}

// TestCreditNameSpans: a name already known to be credited is found where it stands whole
// between the marks a display joins people with, and not inside another name.
func TestCreditNameSpans(t *testing.T) {
	is := func(names ...string) map[string]bool {
		keys := map[string]bool{}
		for _, n := range names {
			keys[NameKey(n)] = true
		}
		return keys
	}
	for _, c := range []struct {
		display string
		is      map[string]bool
		want    []string
	}{
		{"Simon & Garfunkel", is("Simon"), []string{"Simon"}},
		{"Alpha, Beta", is("Beta"), []string{"Beta"}},
		{"Tyler, The Creator, Kali Uchis", is("Tyler, The Creator"), []string{"Tyler, The Creator"}},
		{"Earth, Wind & Fire with Alpha", is("Earth Wind & Fire"), []string{"Earth, Wind & Fire"}},
		{"Beta, Crosby, Stills, Nash and Young", is("Crosby, Stills, Nash & Young", "Crosby, Stills, Nash and Young"), []string{"Crosby, Stills, Nash and Young"}},
		{"The X, Beta", is("X"), nil},
		{"The X, Beta", is("X", "The X"), []string{"The X"}},
		{"X x The X", is("X", "The X"), []string{"X", "The X"}},
		{"Malcolm X & Beta", is("Malcolm X"), []string{"Malcolm X"}},
		{"Alphaville + Beta", is("Alpha"), nil},
		{"!!!, Beta", is("Beta"), []string{"Beta"}},
		{"Beta & !!!", is("!!!"), []string{"!!!"}},
		{"Alpha (feat. Beta)", is("Alpha", "Beta"), []string{"Alpha", "Beta"}},
		{"Alpha (feat. Beta)", is("Alpha feat. Beta"), []string{"Alpha (feat. Beta)"}},
		{"Gamma, Alpha (feat. Beta (UK)) & Delta", is("Alpha feat. Beta UK"), []string{"Alpha (feat. Beta (UK))"}},
		{"Alpha (feat. Beta [ft. Gamma])", is("Alpha feat. Beta ft. Gamma"), []string{"Alpha (feat. Beta [ft. Gamma])"}},
		{"Alpha (feat. Beta [ft. Gamma])", is("Beta ft. Gamma"), []string{"Beta [ft. Gamma]"}},
		{"Alpha (feat. Beta & Gamma)", is("Beta & Gamma"), []string{"Beta & Gamma"}},
		{"", is("Alpha"), nil},
	} {
		var got []string
		for _, sp := range CreditNameSpans(c.display, c.is) {
			if c.display[sp.Start:sp.End] != sp.Name {
				t.Errorf("span %+v of %q does not stand on its name", sp, c.display)
			}
			got = append(got, sp.Name)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("CreditNameSpans(%q) = %q, want %q", c.display, got, c.want)
		}
	}
}

// TestCreditNameSpansOfALongCredit: a file can credit an artist to a value, hundreds of them,
// and a rename looks for one among them with the catalog's writer held.
func TestCreditNameSpansOfALongCredit(t *testing.T) {
	names := make([]string, 1000)
	for i := range names {
		names[i] = "First Last" + strconv.Itoa(i)
	}
	names[700] = "Tyler, The Creator"
	start := time.Now()
	got := CreditNameSpans(strings.Join(names, ", "), map[string]bool{"tyler the creator": true, "tyler": true})
	if len(got) != 1 || got[0].Name != "Tyler, The Creator" {
		t.Errorf("spans = %+v, want the one name, whole", got)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("a credit of %d names took %s", len(names), took)
	}
}

// TestSpelledCredit: a display of several artists comes apart into their names as it spells
// them, under any of the keys each goes by, and not where it names anybody else, too few of
// them, or them in another order.
func TestSpelledCredit(t *testing.T) {
	if got, want := SpelledCredit("!!!, Mates of State", [][]string{{"!!!"}, {"mates of state"}}), []string{"!!!", "Mates of State"}; !slices.Equal(got, want) {
		t.Errorf("SpelledCredit of a name of symbols = %q, want %q", got, want)
	}
	artists := [][]string{{"alpha", "the alpha"}, {"tyler the creator"}, {"beta"}}
	for display, want := range map[string][]string{
		"Alpha, Tyler, The Creator, Beta":            {"Alpha", "Tyler, The Creator", "Beta"},
		"The Alpha, Tyler, The Creator, Alpha, BETA": {"The Alpha", "Tyler, The Creator", "Alpha", "BETA"},
		"Tyler, The Creator, Alpha, Beta":            nil,
		"Alpha, Tyler, The Creator":                  nil,
		"Alpha, Tyler, The Creator, Beta, Gamma":     nil,
		"Alpha & Beta":                               nil,
		"":                                           nil,
	} {
		if got := SpelledCredit(display, artists); !slices.Equal(got, want) {
			t.Errorf("SpelledCredit(%q) = %q, want %q", display, got, want)
		}
	}
}

// TestEditedCredit: a list of people is shown joined with commas. Text that still names one of
// them edits the list, what stands beside them being names of their own; other text is a
// credit of its own.
func TestEditedCredit(t *testing.T) {
	names := []string{"Alpha", "Tyler, The Creator", "Beta"}
	for _, c := range []struct {
		text string
		want []string
	}{
		{"Gamma, Tyler, The Creator, Beta", []string{"Gamma", "Tyler, The Creator", "Beta"}},
		{"Alpha, Tyler, The Creator, Beta, Gamma", []string{"Alpha", "Tyler, The Creator", "Beta", "Gamma"}},
		{"Alpha, Earth, Wind & Fire", []string{"Alpha", "Earth, Wind & Fire"}},
		{"Gamma feat. Delta, Beta", []string{"Gamma", "Delta", "Beta"}},
		{"beta, Alpha", []string{"beta", "Alpha"}},
		{"Alpha", []string{"Alpha"}},
		{"Gamma", nil},
		{"Alpha & Beta", nil},
		{"Alphaville, Betamax", nil},
		{"", nil},
	} {
		if got := EditedCredit(c.text, names, SplitPerformerCredit); !slices.Equal(got, c.want) {
			t.Errorf("EditedCredit(%q) = %q, want %q", c.text, got, c.want)
		}
	}
	// A band split at its marks and written whole again is one artist, while a book by the
	// same three has three authors.
	band := []string{"Earth", "Wind", "Fire"}
	if got := EditedCredit("Earth, Wind & Fire", band, SplitPerformerCredit); got != nil {
		t.Errorf("the band written whole = %q, want none", got)
	}
	if got := EditedCredit("Earth & Wind, Fire", band, SplitPerformerCredit); !slices.Equal(got, []string{"Earth & Wind", "Fire"}) {
		t.Errorf("two of the three made one = %q, want the two and the third", got)
	}
	if got := EditedCredit("Earth, Wind & Fire", band, SplitCredits); !slices.Equal(got, band) {
		t.Errorf("three authors = %q, want %q", got, band)
	}
	if got := EditedCredit("Alpha, Beta", []string{"Alpha"}, SplitPerformerCredit); got != nil {
		t.Errorf("EditedCredit beside one name = %q, want none: its text was no list", got)
	}
}

// TestEditedCreditOfALongName: a tag naming an artist of three thousand commas is edited as
// fast as any other.
func TestEditedCreditOfALongName(t *testing.T) {
	long := strings.Repeat("a, ", 3000) + "a"
	start := time.Now()
	for _, names := range [][]string{{long, "Beta"}, {"Beta", long}} {
		changed := []string{names[0], names[1]}
		for i := range changed {
			if changed[i] == long {
				changed[i] = "b" + long
			}
		}
		if got := EditedCredit(JoinCredits(changed), names, SplitPerformerCredit); !slices.Contains(got, "Beta") {
			t.Errorf("an edit beside Beta gave %d names, want Beta among them", len(got))
		}
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("two edits took %v", d)
	}
}

// TestNameSetIn: a list of names gives the people of a credit's text where the text names some of
// them and nobody else, whatever marks stand between them, each as the text spells it.
func TestNameSetIn(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		text  string
		names []string
		want  []string
	}{
		{"Alpha & Beta", []string{"Alpha", "Beta"}, []string{"Alpha", "Beta"}},
		{"Alpha, Beta and Gamma", []string{"Alpha", "Beta", "Gamma"}, []string{"Alpha", "Beta", "Gamma"}},
		{"Beta feat. Alpha", []string{"Alpha", "Beta"}, []string{"Beta", "Alpha"}},
		{"Beyoncé", []string{"Beyonce", "Jay-Z"}, []string{"Beyoncé"}},
		{"Tyler, The Creator & Beta", []string{"Tyler, The Creator", "Beta"}, []string{"Tyler, The Creator", "Beta"}},
		{"Earth, Wind & Fire", []string{"Earth, Wind & Fire", "Earth"}, []string{"Earth, Wind & Fire"}},
		{"Florence and the Machine", []string{"Florence and the Machine"}, []string{"Florence and the Machine"}},
		{"!!! & Beta", []string{"!!!", "Beta"}, []string{"!!!", "Beta"}},
		{"Alpha (feat. Beta & Gamma)", []string{"Alpha", "Beta", "Gamma"}, []string{"Alpha", "Beta", "Gamma"}},
		{"Alpha & Delta", []string{"Alpha", "Beta"}, nil},
		{"Gamma", []string{"Alpha"}, nil},
		{"", []string{"Alpha"}, nil},
		{"Alpha", nil, nil},
	} {
		if got := NameSetOf(c.names).In(c.text); !slices.Equal(got, c.want) {
			t.Errorf("%q in %q = %q, want %q", c.names, c.text, got, c.want)
		}
	}
}

// TestCreditParts divides a credit at every mark a display puts between people.
func TestCreditParts(t *testing.T) {
	t.Parallel()
	for text, want := range map[string][]string{
		"Alpha & Beta":            {"Alpha", "Beta"},
		"Alpha, Beta feat. Gamma": {"Alpha", "Beta", "Gamma"},
		"Alpha":                   {"Alpha"},
		"":                        nil,
	} {
		if got := CreditParts(text); !slices.Equal(got, want) {
			t.Errorf("CreditParts(%q) = %q, want %q", text, got, want)
		}
	}
}

// TestCreditIDs: a file lists an id for each person of a credit in its order, and they are
// paired with whatever names as many: the credit as read, the whole text for a single id, the
// names one by one, or the parts of the text. Ids that nothing matches in number pair with nobody.
func TestCreditIDs(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name             string
		text             string
		names, each, ids []string
		want             map[string]string
	}{
		{"one each", "Alpha feat. Beta", []string{"Alpha", "Beta"}, nil, []string{"a", "b"}, map[string]string{"alpha": "a", "beta": "b"}},
		{"one for a text read as two", "AC / DC", []string{"AC", "DC"}, nil, []string{"a"}, map[string]string{"ac dc": "a"}},
		{"the names one by one", "Alpha presents Beta", []string{"Alpha presents Beta"}, []string{"Alpha", "Beta"}, []string{"a", "b"}, map[string]string{"alpha": "a", "beta": "b"}},
		{"the parts of the text", "Alpha & Beta", []string{"Alpha & Beta"}, nil, []string{"a", "b"}, map[string]string{"alpha": "a", "beta": "b"}},
		{"one given up", "Alpha feat. Beta", []string{"Alpha", "Beta"}, nil, []string{"", "b"}, map[string]string{"beta": "b"}},
		{"too many", "Alpha", []string{"Alpha"}, nil, []string{"a", "b"}, nil},
		{"none", "Alpha", []string{"Alpha"}, nil, nil, nil},
		{"no credit", "", nil, nil, []string{"a"}, nil},
	} {
		if got := CreditIDs(c.text, c.names, c.each, c.ids); !maps.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A tag can be as long as whoever wrote it likes, and brackets nest as deep.
func TestBracketsAreReadOnce(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("(feat. ", 200_000)
	if got := SplitPerformerCredit("Alpha " + long + "Beta"); !slices.Equal(got, []string{"Alpha", "Beta"}) {
		t.Errorf("split into %d names", len(got))
	}
	if got := NameKey(strings.Repeat("(", 500_000) + strings.Repeat(")", 500_000)); len(got) != 1_000_000 {
		t.Errorf("a key of %d bytes", len(got))
	}
}

// TestCreditReadings: a text alone may be one artist, a credit with a guest, or one a person parted
// at its other marks. Whoever it credits, it begins with one of its firsts.
func TestCreditReadings(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		text   string
		want   [][]string
		firsts []string
	}{
		{"", nil, nil},
		{" - ", nil, nil},
		{"Queen", [][]string{{"Queen"}}, []string{"Queen"}},
		{"Queen feat. David Bowie", [][]string{{"Queen feat. David Bowie"}, {"Queen", "David Bowie"}}, []string{"Queen", "Queen feat. David Bowie"}},
		{"A; B", [][]string{{"A; B"}, {"A", "B"}}, []string{"A", "A; B"}},
		{"Simon & Garfunkel", [][]string{{"Simon & Garfunkel"}, {"Simon", "Garfunkel"}}, []string{"Simon", "Simon & Garfunkel"}},
		{"Alpha, Beta feat. Gamma", [][]string{{"Alpha, Beta feat. Gamma"}, {"Alpha, Beta", "Gamma"}, {"Alpha", "Beta", "Gamma"}},
			[]string{"Alpha", "Alpha, Beta", "Alpha, Beta feat. Gamma"}},
		{"Tyler, The Creator", [][]string{{"Tyler, The Creator"}, {"Tyler", "The Creator"}}, []string{"Tyler", "Tyler, The Creator"}},
	} {
		if got := CreditReadings(c.text); !reflect.DeepEqual(got, c.want) {
			t.Errorf("CreditReadings(%q) = %q, want %q", c.text, got, c.want)
		}
		if got := CreditFirsts(c.text); !reflect.DeepEqual(got, c.firsts) {
			t.Errorf("CreditFirsts(%q) = %q, want %q", c.text, got, c.firsts)
		}
	}
}
