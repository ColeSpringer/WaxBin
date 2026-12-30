package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
)

// This file holds the credits of the people behind a track that no column of its own shows, its
// producer's or its lyricist's (model.CreditRoles). The item_contributor rows of such a role are all
// there is of the credit, and a scan reads it from the file as it reads a column, under the name its
// provenance goes by, credit.<role>.

// creditFields are the names of those credits.
var creditFields = func() []string {
	var out []string
	for _, r := range model.CreditRoles() {
		out = append(out, model.CreditField(r))
	}
	return out
}()

// crewRoles is the SQL list of the roles behind a track (model.CrewRoles), and byRole is true of a
// role an item is by: its artist's, its album artist's, and each of a book's.
var (
	crewRoles = func() string {
		roles := model.CrewRoles()
		slices.Sort(roles)
		quoted := make([]string, len(roles))
		for i, r := range roles {
			quoted[i] = "'" + string(r) + "'"
		}
		return "(" + strings.Join(quoted, ",") + ")"
	}()
	byRole = func(role string) string { return role + " NOT IN " + crewRoles }
)

// isCrewRole reports a role behind a track, which crewRoles lists.
func isCrewRole(role model.ContributorRole) bool {
	return role == model.RoleComposer || model.IsCreditRole(role)
}

// creditRoleOf is the role of a field naming one of those credits.
func creditRoleOf(field string) (model.ContributorRole, bool) {
	role, ok := model.CutCreditPrefix(field)
	return model.ContributorRole(role), ok && model.IsCreditRole(model.ContributorRole(role))
}

// withTrackCredit returns tr crediting names in role. The credits of the track it was given, which a
// copy shares, stay as they are.
func withTrackCredit(tr model.Track, role model.ContributorRole, names []string) model.Track {
	tr.Credits = maps.Clone(tr.Credits)
	if len(names) == 0 {
		delete(tr.Credits, role)
		return tr
	}
	if tr.Credits == nil {
		tr.Credits = map[model.ContributorRole][]string{}
	}
	tr.Credits[role] = names
	return tr
}

// crewMember is one person of a credit: the artist, and what a performer plays.
type crewMember struct {
	artistID    int64
	instruments string
}

// trackCreditsTx reads a track's credits, the rows and the names of each role in credited order,
// a performer's name with what they play.
func trackCreditsTx(ctx context.Context, q queryer, itemID int64) (map[model.ContributorRole][]crewMember, map[model.ContributorRole][]string, error) {
	rows := map[model.ContributorRole][]crewMember{}
	var names map[model.ContributorRole][]string
	err := queryEach(ctx, q, `SELECT ic.role, ic.artist_id, ic.instruments, a.name FROM item_contributor ic JOIN artist a ON a.id = ic.artist_id
		WHERE ic.item_id = ? AND ic.role IN `+crewRoles+` AND ic.role <> 'composer' ORDER BY ic.role, ic.position`, []any{itemID},
		func(scan func(...any) error) error {
			var role model.ContributorRole
			var r crewMember
			var name string
			if err := scan(&role, &r.artistID, &r.instruments, &name); err != nil {
				return err
			}
			if names == nil {
				names = map[model.ContributorRole][]string{}
			}
			rows[role] = append(rows[role], r)
			names[role] = append(names[role], identity.JoinPerformer(name, r.instruments))
			return nil
		})
	return rows, names, err
}

// resolveTrackCreditsTx gives a track the credits a scan read, each role's rows left alone where
// they are of the same people.
func resolveTrackCreditsTx(ctx context.Context, tx *sql.Tx, itemID int64, credits map[model.ContributorRole][]string, affected *affectedRollups) error {
	held, _, err := trackCreditsTx(ctx, tx, itemID)
	if err != nil {
		return err
	}
	for _, role := range model.CreditRoles() {
		people, _, err := creditPeopleTx(ctx, tx, role, credits[role], affected)
		if err != nil {
			return err
		}
		if slices.Equal(people, held[role]) {
			continue
		}
		if err := writeCreditTx(ctx, tx, itemID, role, people); err != nil {
			return err
		}
	}
	return nil
}

// creditPeopleTx finds or makes the artist of each name of a credit, with the names that have one, a
// performer's with what they play. An artist named twice, in two spellings, is credited once, a
// performer for all they play.
func creditPeopleTx(ctx context.Context, tx *sql.Tx, role model.ContributorRole, names []string, affected *affectedRollups) ([]crewMember, []string, error) {
	var people []crewMember
	var named []string
	for _, name := range names {
		instruments := ""
		if role == model.RolePerformer {
			name, instruments = identity.SplitPerformer(name)
		}
		id, err := resolveArtist(ctx, tx, name, "", affected)
		if err != nil {
			return nil, nil, err
		}
		if id == 0 {
			continue
		}
		i := slices.IndexFunc(people, func(p crewMember) bool { return p.artistID == id })
		if i < 0 {
			i = len(people)
			people, named = append(people, crewMember{artistID: id}), append(named, name)
		}
		people[i].instruments = identity.AddInstruments(people[i].instruments, instruments)
	}
	for i, p := range people {
		named[i] = identity.JoinPerformer(named[i], p.instruments)
	}
	return people, named, nil
}

// namesOf is the names of a credit's people without what performers play.
func namesOf(role model.ContributorRole, credited []string) []string {
	if role != model.RolePerformer {
		return credited
	}
	out := make([]string, len(credited))
	for i, c := range credited {
		out[i], _ = identity.SplitPerformer(c)
	}
	return out
}

// writeCreditTx makes people the credit of an item in a role, in their order.
func writeCreditTx(ctx context.Context, tx *sql.Tx, itemID int64, role model.ContributorRole, people []crewMember) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM item_contributor WHERE item_id = ? AND role = ?", itemID, string(role)); err != nil {
		return err
	}
	for i, p := range people {
		if _, err := tx.ExecContext(ctx, "INSERT INTO item_contributor(item_id, artist_id, role, position, instruments) VALUES (?,?,?,?,?)",
			itemID, p.artistID, string(role), i, p.instruments); err != nil {
			return err
		}
	}
	return nil
}

// sameCreditTx reports whether two lists of names credit the same artists in a role, whatever they
// are spelled by, with performers playing the same.
func sameCreditTx(ctx context.Context, q queryer, role model.ContributorRole, a, b []string) (bool, error) {
	if len(a) == 0 || len(b) == 0 || slices.Equal(a, b) {
		return len(a) == len(b), nil
	}
	was, err := filedCredit(ctx, q, role, a)
	if err != nil {
		return false, err
	}
	is, err := filedCredit(ctx, q, role, b)
	return slices.Equal(was, is), err
}

// statesCreditTx reports whether a file credits the people held in a role, by their names or by the
// one value they were read from: "Lennon/McCartney" is two people to a reading of the tag and can be
// one to whoever credited it.
func statesCreditTx(ctx context.Context, q queryer, role model.ContributorRole, held []string, file model.Track) (bool, error) {
	same, err := sameCreditTx(ctx, q, role, held, file.Credits[role])
	if text := file.CreditText[role]; err == nil && !same && text != "" && len(held) == 1 {
		return sameCreditTx(ctx, q, role, held, []string{text})
	}
	return same, err
}

// keepWholeCreditsTx has a scanned track credit the one person its item does wherever the file's one
// value is that name (statesCreditTx).
func keepWholeCreditsTx(ctx context.Context, tx *sql.Tx, itemID int64, tr *model.Track) error {
	if len(tr.CreditText) == 0 {
		return nil
	}
	_, held, err := trackCreditsTx(ctx, tx, itemID)
	if err != nil {
		return err
	}
	for role := range tr.CreditText {
		if len(held[role]) != 1 {
			continue
		}
		if same, err := statesCreditTx(ctx, tx, role, held[role], *tr); err != nil {
			return err
		} else if same {
			*tr = withTrackCredit(*tr, role, held[role])
		}
	}
	return nil
}

// filedCredit is a credit's names as the catalog files them: each artist's own key once, a
// performer's with what they play.
func filedCredit(ctx context.Context, q queryer, role model.ContributorRole, names []string) ([]string, error) {
	keys, plays := make([]string, len(names)), make([]string, len(names))
	for i, n := range names {
		if role == model.RolePerformer {
			n, plays[i] = identity.SplitPerformer(n)
		}
		keys[i] = identity.NameKey(n)
	}
	spellings, err := artistSpellings(ctx, q, keys)
	if err != nil {
		return nil, err
	}
	filed := make([]string, len(keys))
	for i, k := range keys {
		if s := spellings[k]; s != nil {
			k = s[0]
		}
		filed[i] = identity.JoinPerformer(k, strings.ToLower(plays[i]))
	}
	filed = identity.Performers(filed)
	for i, f := range filed {
		name, instruments := identity.SplitPerformer(f)
		each := identity.Instruments(instruments)
		slices.Sort(each)
		filed[i] = identity.JoinPerformer(name, strings.Join(each, ", "))
	}
	return filed, nil
}

// readAsHeldTx takes the credits of a put that are of the people the stored track credits already,
// under names the catalog has merged or spells otherwise, as no change: prior comes to read as tr has
// them. It returns rows, the provenance a put is judged against, less those of a credit whose people
// are the ones tr names.
func readAsHeldTx(ctx context.Context, tx *sql.Tx, prior *model.Track, tr model.Track, rows map[string]rederivable) (map[string]rederivable, error) {
	left := rows
	for _, field := range creditFields {
		role, _ := creditRoleOf(field)
		names := tr.Credits[role]
		same, err := sameCreditTx(ctx, tx, role, prior.Credits[role], names)
		if err != nil {
			return nil, err
		}
		if same {
			*prior = withTrackCredit(*prior, role, names)
		}
		row, ok := rows[field]
		if !ok {
			continue
		}
		if same, err = sameCreditTx(ctx, tx, role, creditList(row.value), names); err != nil {
			return nil, err
		}
		if same {
			if len(left) == len(rows) {
				left = maps.Clone(rows)
			}
			delete(left, field)
		}
	}
	return left, nil
}

// mergeInstrumentsTx gives a performer the instruments another has on the tracks both play on, for a
// merge of the second into the first.
func mergeInstrumentsTx(ctx context.Context, tx *sql.Tx, survivor, loser int64) error {
	plays := map[int64]string{}
	err := queryEach(ctx, tx, `SELECT s.item_id, s.instruments, l.instruments FROM item_contributor l
		JOIN item_contributor s ON s.item_id = l.item_id AND s.role = l.role AND s.artist_id = ?
		WHERE l.artist_id = ? AND l.role = 'performer' AND l.instruments <> ''`, []any{survivor, loser}, func(scan func(...any) error) error {
		var item int64
		var held, more string
		err := scan(&item, &held, &more)
		plays[item] = identity.AddInstruments(held, more)
		return err
	})
	if err != nil {
		return err
	}
	for item, instruments := range plays {
		if _, err := tx.ExecContext(ctx, "UPDATE item_contributor SET instruments = ? WHERE item_id = ? AND artist_id = ? AND role = 'performer'",
			instruments, item, survivor); err != nil {
			return err
		}
	}
	return nil
}

// spellCrewTx gives an artist that only tracks they are behind have named so far the name an item by
// them has. An artist goes by the first spelling met, and a tag for a lyricist or a producer is seldom
// spelled with the care of an artist's own ("bjork"). A spelling somebody credited them by stays.
func spellCrewTx(ctx context.Context, tx *sql.Tx, artistID int64, name string, affected *affectedRollups) error {
	var pid string
	name = strings.TrimSpace(name)
	err := tx.QueryRowContext(ctx, `SELECT a.pid FROM artist a WHERE a.id = ?1 AND a.name <> ?2 AND a.match_key = ?3 AND `+onlyCrew("a.id")+`
		AND NOT EXISTS (SELECT 1 FROM item_contributor ic JOIN field_provenance fp ON fp.item_id = ic.item_id AND fp.field = 'credit.' || ic.role
			WHERE ic.artist_id = a.id AND fp.source <> 'tag' AND instr(fp.value, a.name) > 0)`, artistID, name, identity.NameKey(name)).Scan(&pid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return respellArtistTx(ctx, tx, artistID, pid, name, affected, "store.spellCrew")
}

// onlyCrew is true of an artist credited for work behind tracks and nothing else.
func onlyCrew(artist string) string {
	return `(EXISTS (SELECT 1 FROM item_contributor cc WHERE cc.artist_id = ` + artist + `) AND NOT ` + itemsBy(artist) + `)`
}

// itemsBy is true of an artist some item is by, as one of its artists, its album artist, or in a role
// of a book, whether or not the item is in the trash.
func itemsBy(artist string) string {
	return `(EXISTS (SELECT 1 FROM item_contributor bc WHERE bc.artist_id = ` + artist + ` AND ` + byRole("bc.role") + `)
		OR EXISTS (SELECT 1 FROM track bt WHERE bt.artist_id = ` + artist + ` OR bt.album_artist_id = ` + artist + `)
		OR EXISTS (SELECT 1 FROM book bb WHERE bb.author_id = ` + artist + `))`
}

// parkedCredit is a credit of somebody behind a track, taken off an artist while the artist is renamed.
type parkedCredit struct {
	contributorRef
	position    int
	instruments string
}

// parkCreditsTx takes refs off an artist about to be renamed by an edit that leaves them spelling the
// old name.
func parkCreditsTx(ctx context.Context, tx *sql.Tx, artistID int64, refs []contributorRef) ([]parkedCredit, error) {
	out := make([]parkedCredit, len(refs))
	for i, ref := range refs {
		out[i].contributorRef = ref
		if err := tx.QueryRowContext(ctx, "DELETE FROM item_contributor WHERE item_id = ? AND role = ? AND artist_id = ? RETURNING position, instruments",
			ref.itemID, ref.role, artistID).Scan(&out[i].position, &out[i].instruments); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// unparkCreditsTx gives parked credits to the artist of the name they spell, a new one once the row
// that had it goes by another.
func unparkCreditsTx(ctx context.Context, tx *sql.Tx, name string, parked []parkedCredit, affected *affectedRollups) error {
	if len(parked) == 0 {
		return nil
	}
	id, err := resolveArtist(ctx, tx, name, "", affected)
	if err != nil {
		return err
	}
	for i, p := range parked {
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO item_contributor(item_id, artist_id, role, position, instruments) VALUES (?,?,?,?,?)",
			p.itemID, id, p.role, p.position, p.instruments); err != nil {
			return err
		}
		if i == 0 || parked[i-1].itemID != p.itemID {
			if err := appendItemUpdateTx(ctx, tx, p.itemID); err != nil {
				return err
			}
		}
	}
	return nil
}

// creditList is the names a credit's provenance row records, joined with "; ".
func creditList(value string) []string {
	if value == "" {
		return nil
	}
	return strings.Split(value, "; ")
}
