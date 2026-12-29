package model

import (
	"strconv"
	"strings"
)

// This file holds the external-identifier normalizers (ISRC, ISBN, ASIN,
// barcode) behind the edit surfaces. Validation is an edit-surface contract:
// the normalizers run where a user or a provider hands WaxBin an identifier
// (item field edits, entity edits, enrichment apply), never at scan time. A
// scan stays faithful to what a file's tags say, malformed or not, because
// rewriting scanned values would put the catalog out of step with the file it
// claims to mirror.
// So album.barcode can read back with the spaces it was tagged with, and a value an
// edit would reject can still arrive from a file. Normalize before comparing, and
// validate before interpolating a stored identifier into anything with its own syntax.
//
// Each normalizer follows the ParseBoolValue shape: (normalized, ok). An empty
// input is a clear and always normalizes to ("", true). A non-empty input
// either normalizes to the canonical stored form or is rejected; nothing
// malformed is ever stored as a "best effort".
//
// One deliberate non-feature: NormalizeISBN performs no ISBN-10 to ISBN-13
// conversion. The edit surface stays faithful to the form the user supplied,
// because the stored value is also what write-back puts in the file's tags.
// The identity key layer has its own ISBN folding for matching.

// NormalizeISRC normalizes an International Standard Recording Code: separators
// (hyphens, spaces) are stripped and the rest uppercased, then validated as the
// 12-character CC-XXX-YY-NNNNN shape (country letters, alphanumeric registrant,
// seven digits for year and designation).
func NormalizeISRC(value string) (string, bool) {
	s, ok := stripIdentifier(value)
	if !ok || s == "" {
		return s, ok
	}
	s = strings.ToUpper(s)
	if len(s) != 12 {
		return "", false
	}
	for i, r := range s {
		switch {
		case i < 2:
			if r < 'A' || r > 'Z' {
				return "", false
			}
		case i < 5:
			if !((r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
				return "", false
			}
		default:
			if r < '0' || r > '9' {
				return "", false
			}
		}
	}
	return s, true
}

// NormalizeISBN normalizes an ISBN: separators are stripped, a check character
// x is uppercased, and the result is validated as either an ISBN-10 (mod-11
// checksum, X allowed only as the check digit) or an ISBN-13 (a 978/979
// Bookland EAN with a valid mod-10 checksum). The prefix requirement is what
// keeps a plain product barcode out of an isbn field: every EAN-13 on a CD
// case is checksum-valid, and only the Bookland prefixes mark the number as an
// ISBN at all. The 10 and 13 digit forms are both kept as given; see the file
// header for why there is no 10-to-13 conversion.
func NormalizeISBN(value string) (string, bool) {
	s, ok := stripIdentifier(value)
	if !ok || s == "" {
		return s, ok
	}
	s = strings.ToUpper(s)
	switch len(s) {
	case 10:
		sum := 0
		for i, r := range s {
			var d int
			switch {
			case r >= '0' && r <= '9':
				d = int(r - '0')
			case r == 'X' && i == 9:
				d = 10
			default:
				return "", false
			}
			sum += d * (10 - i)
		}
		if sum%11 != 0 {
			return "", false
		}
	case 13:
		if !strings.HasPrefix(s, "978") && !strings.HasPrefix(s, "979") {
			return "", false
		}
		if !gtinChecksumOK(s) {
			return "", false
		}
	default:
		return "", false
	}
	return s, true
}

// NormalizeASIN normalizes an Amazon Standard Identification Number: uppercased
// and validated as exactly ten alphanumeric characters. ASINs carry no
// separators, so none are stripped; a hyphenated value is malformed.
func NormalizeASIN(value string) (string, bool) {
	if value == "" {
		return "", true
	}
	s := strings.ToUpper(value)
	if len(s) != 10 {
		return "", false
	}
	for _, r := range s {
		if !((r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return "", false
		}
	}
	return s, true
}

// NormalizeBarcode normalizes a release barcode: separators are stripped and
// the digits validated as an EAN-8, UPC-A (12), or EAN-13 code with a correct
// GTIN mod-10 check digit.
func NormalizeBarcode(value string) (string, bool) {
	s, ok := stripIdentifier(value)
	if !ok || s == "" {
		return s, ok
	}
	switch len(s) {
	case 8, 12, 13:
	default:
		return "", false
	}
	if !gtinChecksumOK(s) {
		return "", false
	}
	return s, true
}

// countryAliases folds the country spellings a tagger writes onto the ISO 3166-1 alpha-2
// code MusicBrainz stores. Two kinds live here: alpha-3 codes, and UK, which ISO reserves
// for the United Kingdom while the standard (and MusicBrainz) code is GB. UK is the
// load-bearing entry: without it a UK-tagged album excludes its own GB release.
//
// Hand-written on purpose: golang.org/x/text/language.ParseRegion would cover alpha-3
// completely and WaxBin already depends on the module, but that subpackage carries the
// CLDR tables and this is an edge case. Widen freely.
var countryAliases = map[string]string{
	"UK": "GB",

	"USA": "US", "GBR": "GB", "DEU": "DE", "JPN": "JP", "FRA": "FR", "CAN": "CA",
	"AUS": "AU", "ITA": "IT", "ESP": "ES", "NLD": "NL", "SWE": "SE", "BRA": "BR",
	"NZL": "NZ", "MEX": "MX", "RUS": "RU", "CHE": "CH", "AUT": "AT", "BEL": "BE",
	"DNK": "DK", "NOR": "NO", "FIN": "FI", "IRL": "IE", "POL": "PL", "PRT": "PT",
	"KOR": "KR", "CHN": "CN", "IND": "IN", "ARG": "AR", "ZAF": "ZA", "GRC": "GR",
	"ISL": "IS", "ISR": "IL", "IRN": "IR", "UKR": "UA", "TUR": "TR", "THA": "TH",
	"PHL": "PH", "IDN": "ID", "MYS": "MY", "SGP": "SG", "VNM": "VN", "TWN": "TW",
	"HKG": "HK", "CZE": "CZ", "SVK": "SK", "HUN": "HU", "ROU": "RO", "BGR": "BG",
	"HRV": "HR", "SRB": "RS", "SVN": "SI", "EST": "EE", "LVA": "LV", "LTU": "LT",
	"CHL": "CL", "COL": "CO", "PER": "PE", "URY": "UY", "VEN": "VE", "CRI": "CR",
	"EGY": "EG", "MAR": "MA", "NGA": "NG", "KEN": "KE", "GHA": "GH", "SAU": "SA",
	"ARE": "AE", "PAK": "PK", "BGD": "BD", "LKA": "LK", "LUX": "LU", "MLT": "MT",
	"CYP": "CY", "JAM": "JM", "CUB": "CU", "PRI": "PR", "DOM": "DO", "PAN": "PA",
}

// CountryAlias returns a country spelling's canonical alpha-2 form and whether the table
// knows it. Exported for the enrichment matcher, which offers it alongside the tagged
// form rather than in place of it.
func CountryAlias(code string) (string, bool) {
	v, ok := countryAliases[code]
	return v, ok
}

// NormalizeCountry normalizes a release country for the edit surface: two ASCII letters,
// the supra-national XW/XE MusicBrainz uses, or a spelling countryAliases folds (an
// alpha-3 code, or UK). Anything else, a multi-value list included, is rejected.
//
// An edit is a deliberate single-value assertion, so it is stricter than the column: a
// scan stores whatever the tag said, so `entity info` will show a "US & Europe" this
// refuses. Same asymmetry barcode has; the matcher's own folding copes with the rest.
func NormalizeCountry(value string) (string, bool) {
	s := strings.ToUpper(strings.TrimSpace(value))
	if s == "" {
		return "", true
	}
	if s == "XW" || s == "XE" {
		return s, true
	}
	for _, r := range s {
		if r < 'A' || r > 'Z' {
			return "", false
		}
	}
	// An alias first, so an edit stores the code MusicBrainz uses (UK becomes GB).
	if v, ok := countryAliases[s]; ok {
		return v, true
	}
	if len(s) == 2 {
		return s, true
	}
	return "", false
}

// CreditMBIDs pairs a split credit's artist names with the ids the file listed for
// it, positionally, returning one id per name. A file writes one MUSICBRAINZ_ARTISTID
// per credited artist in credited order, so position is the pairing and arity is the
// evidence that the pairing is real.
//
// When the counts disagree the file and the split describe different things, and
// every id is dropped rather than guessed at: leaving an artist unidentified is
// recoverable, while a wrong id is not, because every writer of an entity MBID fills
// only when empty. At one name and one id it reduces to taking that id, which is what
// the whole credit used to get.
//
// The returned slice is always len(names), with "" where there is no id to pair.
func CreditMBIDs(names, ids []string) []string {
	out := make([]string, len(names))
	clean := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			clean = append(clean, id)
		}
	}
	if len(clean) != len(names) {
		return out
	}
	copy(out, clean)
	return out
}

// IsMBID reports whether s is a canonical 8-4-4-4-12 hex UUID, the form every
// MusicBrainz id takes. It is a shape check rather than a normalizer: an mbid has
// nothing to strip and no checksum, so a value either is one or is not.
//
// It matters wherever a stored mbid is interpolated into something with its own
// syntax. A scan stores identifiers verbatim (see the file header), so an mbid column
// holds whatever a tag said, and a malformed one concatenated into a query produces
// garbage rather than a clean miss.
func IsMBID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
				return false
			}
		}
	}
	return true
}

// NormalizeIdentifierField dispatches a field edit's value to the matching
// identifier normalizer. A field without an identifier format passes its value
// through unchanged (ok is always true for it), but for a number of 0, which is none
// and clears it, so callers can run every edited field through one call. mbid is not here; it is a shape check rather than a
// normalizer, so the edit sites call IsMBID.
func NormalizeIdentifierField(field, value string) (string, bool) {
	switch field {
	case "isrc":
		return NormalizeISRC(value)
	case "isbn":
		return NormalizeISBN(value)
	case "asin":
		return NormalizeASIN(value)
	case "barcode":
		return NormalizeBarcode(value)
	case "country":
		return NormalizeCountry(value)
	case "label", "catalog_number":
		return JoinEditionValues([]string{value}), true
	case "date", "original_date":
		return value, value == "" || ValidPartialDate(value)
	case "year", "track_no", "track_total", "disc_no", "disc_total", "bpm":
		if n, err := strconv.Atoi(value); err == nil && n == 0 {
			return "", true
		}
		return value, true
	default:
		return value, true
	}
}

// stripIdentifier removes the separators (hyphens and spaces) an identifier is
// commonly written with. An empty input is a clear, ("", true); a non-empty
// input that is nothing but separators is malformed rather than a silent clear.
func stripIdentifier(value string) (string, bool) {
	if value == "" {
		return "", true
	}
	var b strings.Builder
	for _, r := range value {
		if r == '-' || r == ' ' {
			continue
		}
		b.WriteRune(r)
	}
	if b.Len() == 0 {
		return "", false
	}
	return b.String(), true
}

// gtinChecksumOK validates a GTIN-family digit string (EAN-8, UPC-A, EAN-13,
// and the ISBN-13 that is an EAN-13): every character must be an ASCII digit,
// and the mod-10 check digit must hold (counting from the right, the check
// digit weighs 1 and the remaining digits alternate 3, 1). The digit check
// lives here, not with the callers, because checksum arithmetic over an
// ASCII-converted letter can pass by accident ('E' minus '0' is 21, and
// "978013468599E" sums to a clean 150), so a caller that skips its own
// pre-validation must still get a refusal rather than a lucky acceptance.
func gtinChecksumOK(digits string) bool {
	sum := 0
	triple := false
	for i := len(digits) - 1; i >= 0; i-- {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
		d := int(digits[i] - '0')
		if triple {
			d *= 3
		}
		sum += d
		triple = !triple
	}
	return sum%10 == 0
}
