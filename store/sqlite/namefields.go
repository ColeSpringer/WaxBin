package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
)

// A rule on a field that shows several names as one text (query.ListColumn) is asked of each name.
// The names are rows of their own, keyed as the catalog files them:
//
//   - genre: the item_genre rows of a track or a book.
//   - artist: a track's artist credit and a book's authors, in item_contributor.
//   - album_artist: a track's album artist credit and a book's authors. A track that states no
//     album artist goes by the one its album is filed under, as album_artist_pid and the
//     albumArtist facet have it, though the text is empty.
//   - composer: track_composer.
//   - each role behind a track, lyricist or producer (model.CreditRoles): its credit, in
//     item_contributor. Such a field has no text of its own, and reads as its names joined.
//
// An episode has its show's title for an artist and album artist, found by the title's key. A name
// merged into another finds that one's items, through its fold.

// nameRows is one table of names: its rows, aliased m, and how a name's key leads to them.
type nameRows struct {
	from string // the table and its alias m
	ref  string // the column a key resolves to
	only string // a condition on the rows that count, or ""
	// other selects the item's rows beside m, for a value of several names; its ref is o's. It is ""
	// for a table with one name for an item.
	other string
	// shown is the text the item of m shows the names as, where a value can be that text without
	// reading as the names (named says how it is found), or "".
	shown string
	// find is the SQL turning a key, itself SQL, into the ref, and names the (ref, name, key) rows a
	// substring is looked for in.
	find  func(key string) string
	names string
}

const artistNames = `SELECT a.id AS ref, a.name AS name, a.match_key AS key FROM artist a
	UNION ALL SELECT a.id, f.name, f.key FROM entity_fold f JOIN artist a ON a.pid = f.entity_pid WHERE f.entity_type = 'artist'`

func findArtist(key string) string {
	return `COALESCE((SELECT id FROM artist WHERE match_key = ` + key + `),
		(SELECT e.id FROM entity_fold f JOIN artist e ON e.pid = f.entity_pid WHERE f.entity_type = 'artist' AND f.key = ` + key + `))`
}

// creditRows is the item_contributor rows of a track's role and of a book's authors. The role is the
// column of its text too.
func creditRows(role string) nameRows {
	return nameRows{from: "item_contributor m", ref: "artist_id", only: "m.role IN ('" + role + "','author')",
		shown: "COALESCE((SELECT " + role + " FROM track WHERE item_id = m.item_id), (SELECT author FROM book WHERE item_id = m.item_id))",
		other: "item_contributor o WHERE o.item_id = m.item_id AND o.role = m.role", find: findArtist, names: artistNames}
}

// crewColumn is the field of a role behind a track that no column shows.
func crewColumn(role model.ContributorRole) query.Column {
	is := " = '" + string(role) + "'"
	return nameColumn(`COALESCE((SELECT GROUP_CONCAT(ca.name, '; ' ORDER BY cc.position) FROM item_contributor cc
			JOIN artist ca ON ca.id = cc.artist_id WHERE cc.item_id = pi.id AND cc.role`+is+`), '')`,
		crewWays, false,
		nameRows{from: "item_contributor m", ref: "artist_id", only: "m.role" + is,
			other: "item_contributor o WHERE o.item_id = m.item_id AND o.role = m.role", find: findArtist, names: artistNames})
}

var (
	// filedRows is the album artist a track's album is filed under, the first of its credit or, on a
	// track that states none, whoever stands in.
	filedRows = nameRows{from: "track m", ref: "album_artist_id", find: findArtist, names: artistNames}

	genreRows = nameRows{from: "item_genre m", ref: "genre_id", other: "item_genre o WHERE o.item_id = m.item_id",
		find: func(key string) string {
			return `COALESCE((SELECT id FROM genre WHERE facet = 'genre' AND match_key = ` + key + `),
		(SELECT e.id FROM entity_fold f JOIN genre e ON e.pid = f.entity_pid WHERE f.entity_type = 'genre' AND f.key = 'genre:' || ` + key + `))`
		},
		names: `SELECT g.id AS ref, g.name AS name, g.match_key AS key FROM genre g WHERE g.facet = 'genre'
	UNION ALL SELECT g.id, f.name, substr(f.key, 7) FROM entity_fold f JOIN genre g ON g.pid = f.entity_pid WHERE f.entity_type = 'genre' AND g.facet = 'genre'`}

	composerRows = nameRows{from: "track_composer m", ref: "match_key", other: "track_composer o WHERE o.item_id = m.item_id",
		find: func(key string) string { return key }}
)

// named selects the items with rows for every name of one of the lists bound as a JSON array of
// arrays of keys. The first name of a list seeks, and the rest are looked for on the item it finds.
func (r nameRows) named() string {
	return `SELECT m.item_id FROM json_each(?) v CROSS JOIN ` + r.from + ` WHERE m.` + r.ref + ` = ` + r.find(`json_extract(v.value, '$[0]')`) + r.and() +
		r.rest()
}

func (r nameRows) and() string {
	if r.only == "" {
		return ""
	}
	return ` AND ` + r.only
}

func (r nameRows) rest() string {
	if r.other == "" {
		return ` AND json_array_length(v.value) = 1`
	}
	return ` AND (json_array_length(v.value) = 1 OR NOT EXISTS (SELECT 1 FROM json_each(v.value) n WHERE n.key > 0
		AND NOT EXISTS (SELECT 1 FROM ` + r.other + ` AND o.` + r.ref + ` = ` + r.find("n.value") + `)))`
}

// asShown selects the items showing one of the texts bound as a JSON array of pairs, each a text
// behind the key of a name it can begin with (identity.CreditFirsts): the item credits one of those.
// A person can part a credit where no reading of its text does.
func (r nameRows) asShown() string {
	return `SELECT m.item_id FROM json_each(?) v CROSS JOIN ` + r.from + ` WHERE m.` + r.ref + ` = ` + r.find(`json_extract(v.value, '$[0]')`) + r.and() +
		` AND ` + r.shown + ` = json_extract(v.value, '$[1]')`
}

// like selects the items with a name a pattern finds, by the name or by its key (keyPattern).
func (r nameRows) like() string {
	if r.names == "" {
		return `SELECT m.item_id FROM ` + r.from + ` WHERE ` + likeName("m.name", "m.match_key")
	}
	return `SELECT m.item_id FROM (` + r.names + `) n CROSS JOIN ` + r.from + ` ON m.` + r.ref + ` = n.ref WHERE ` + likeName("n.name", "n.key") + r.and()
}

func likeName(name, key string) string {
	return `(` + name + ` LIKE ? ESCAPE '\' OR ' ' || ` + key + ` || ' ' LIKE ?)`
}

// keyPattern is the pattern that finds a value's whole words in a key with a space at either end, so
// that "hip hop" is found in Hip-Hop and "R&B" is not in Bar Blues. It is nil for a value of no words.
func keyPattern(op query.Op, value string) any {
	key := identity.MatchKey(value)
	if key == "" {
		return nil
	}
	switch op {
	case query.OpStartsWith:
		return " " + key + " %"
	case query.OpEndsWith:
		return "% " + key + " "
	}
	return "% " + key + " %"
}

// showsNamed and showsLike are the episodes of the shows with a title, by its keys or a pattern.
const (
	showsNamed = `SELECT ep.item_id FROM json_each(?) v CROSS JOIN podcast p ON p.title_joined_key = replace(v.value, ' ', '')
		CROSS JOIN episode ep ON ep.podcast_id = p.id WHERE wb_title_key(p.title) = v.value`
)

var showsLike = `SELECT ep.item_id FROM podcast p CROSS JOIN episode ep ON ep.podcast_id = p.id WHERE ` + likeName("p.title", "wb_title_key(p.title)")

// nameColumn is the field of a text naming several things: expr is the text, rows where the names
// are, and read how a value is, each way a list of names. credit says the names are people's: an
// episode has its show's title for one, and the text says more than the names do, as before a guest.
func nameColumn(expr string, read func(string) [][]string, credit bool, rows ...nameRows) query.Column {
	var named, like []string
	for _, r := range rows {
		named, like = append(named, r.named()), append(like, r.like())
	}
	if credit {
		named, like = append(named, rows[0].asShown(), showsNamed), append(like, showsLike)
	}
	isQ, likeQ := strings.Join(named, " UNION ALL "), strings.Join(like, " UNION ALL ")
	return query.Column{Expr: expr, Kind: query.KindText, List: &query.ListColumn{
		IDExpr: "pi.id",
		Named: func(values []string) (string, []any, []string) {
			var lists, shown [][]string
			var titles, rest []string
			for _, v := range values {
				ways := read(v)
				if len(ways) == 0 {
					rest = append(rest, v)
				}
				lists = append(lists, ways...)
				if credit {
					if firsts := identity.CreditFirsts(v); len(firsts) > 1 {
						for _, f := range firsts {
							shown = append(shown, []string{identity.NameKey(f), v})
						}
					}
					if title := identity.TitleKey(v); title != "" {
						titles = append(titles, title)
					}
				}
			}
			if len(lists)+len(titles) == 0 {
				return "", nil, rest
			}
			var args []any
			for range rows {
				args = append(args, jsonArg(lists))
			}
			if credit {
				args = append(args, jsonArg(shown), jsonArg(titles))
			}
			return isQ, args, rest
		},
		Like: func(op query.Op, value, pattern string) (string, []any, bool) {
			words := keyPattern(op, value)
			var args []any
			for range like {
				args = append(args, pattern, words)
			}
			// A value with no word in it can be of a name lost to its character set, which is nobody's,
			// and one of several names is in none of them.
			several := slices.ContainsFunc(read(value), func(keys []string) bool { return len(keys) > 1 })
			return likeQ, args, credit || words == nil || several
		},
	}}
}

// jsonArg is a list bound as one JSON array, which strings and lists of them always make.
func jsonArg[T any](list []T) string {
	if list == nil {
		return "[]"
	}
	b, _ := json.Marshal(list)
	return string(b)
}

// nameKeysOf folds names by key, each once, or is nil where one folds to nothing.
func nameKeysOf(names []string, key func(string) string) []string {
	var out []string
	for _, n := range names {
		k := key(n)
		if k == "" {
			return nil
		}
		if !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

// oneWay reads a value one way, with split and key.
func oneWay(split func(string) []string, key func(string) string) func(string) [][]string {
	return func(v string) [][]string {
		if keys := nameKeysOf(split(v), key); keys != nil {
			return [][]string{keys}
		}
		return nil
	}
}

// creditWays reads a value as each credit it may be the text of (identity.CreditReadings).
func creditWays(v string) [][]string {
	var out [][]string
	for _, names := range identity.CreditReadings(v) {
		if keys := nameKeysOf(names, identity.NameKey); keys != nil {
			out = append(out, keys)
		}
	}
	return out
}

// crewWays reads a value as somebody behind a track and as a file's tag is read, which parts "AC/DC".
func crewWays(v string) [][]string {
	var ways [][]string
	for _, names := range [][]string{{v}, identity.CrewNames([]string{v})} {
		keys := nameKeysOf(names, identity.NameKey)
		if keys != nil && !slices.ContainsFunc(ways, func(w []string) bool { return slices.Equal(w, keys) }) {
			ways = append(ways, keys)
		}
	}
	return ways
}

// composerNames is the people a composer text names, with the key of each, one that folds to
// nothing left out.
func composerNames(text string) (names, keys []string) {
	for _, n := range identity.SplitCredits(text) {
		if k := identity.NameKey(n); k != "" && !slices.Contains(keys, k) {
			names, keys = append(names, n), append(keys, k)
		}
	}
	return names, keys
}

// writeComposersTx keeps a track's track_composer rows to the text its composer was given.
func writeComposersTx(ctx context.Context, tx *sql.Tx, itemID int64, text string) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM track_composer WHERE item_id = ?", itemID); err != nil {
		return err
	}
	names, keys := composerNames(text)
	for i := range names {
		if _, err := tx.ExecContext(ctx, "INSERT INTO track_composer(item_id, position, name, match_key) VALUES (?,?,?,?)", itemID, i, names[i], keys[i]); err != nil {
			return err
		}
	}
	return nil
}

// composerMoves returns the tracks whose rows are not what their text names, with the text.
func composerMoves(ctx context.Context, q queryer) (map[int64]string, error) {
	out := map[int64]string{}
	err := queryEach(ctx, q, `SELECT t.item_id, t.composer, (SELECT json_group_array(json_array(name, match_key)) FROM (
				SELECT name, match_key FROM track_composer tc WHERE tc.item_id = t.item_id ORDER BY position))
			FROM track t WHERE t.composer <> '' OR EXISTS (SELECT 1 FROM track_composer tc WHERE tc.item_id = t.item_id)`, nil,
		func(scan func(...any) error) error {
			var id int64
			var text, rows string
			if err := scan(&id, &text, &rows); err != nil {
				return err
			}
			var have [][2]string
			if err := json.Unmarshal([]byte(rows), &have); err != nil {
				return err
			}
			names, keys := composerNames(text)
			want := make([][2]string, len(names))
			for i := range names {
				want[i] = [2]string{names[i], keys[i]}
			}
			if !slices.Equal(have, want) {
				out[id] = text
			}
			return nil
		})
	return out, err
}

// refreshAllComposersTx rewrites the rows of every track composerMoves names, returning how many.
func refreshAllComposersTx(ctx context.Context, tx *sql.Tx) (int, error) {
	moves, err := composerMoves(ctx, tx)
	if err != nil {
		return 0, err
	}
	for id, text := range moves {
		if err := writeComposersTx(ctx, tx, id, text); err != nil {
			return 0, err
		}
	}
	return len(moves), nil
}
