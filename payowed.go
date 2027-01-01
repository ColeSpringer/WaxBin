package waxbin

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/read"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/colespringer/waxlabel/tag"
)

// PayReport is what PayOwed did, a file each for those that owed something, in the order of the items.
type PayReport struct {
	Files []PaidFile `json:"files"`
}

// PaidFile is a file that owed something: the keys it owes no more (model.DiagTagWriteOwed), and
// those it owes still.
type PaidFile struct {
	FilePID model.PID   `json:"filePid"`
	Path    string      `json:"path"`
	Paid    []string    `json:"paid,omitempty"`
	Unpaid  []UnpaidKey `json:"unpaid,omitempty"`
}

// UnpaidKey is an owed key a payment left, or one it wrote that the file could not hold (Lost), with
// why. It is also a tag that had to come off beside what was paid, as a list of artist ids does when somebody
// new to the credit has none (model.ReasonArtistIDUnknown), or the one of a file's two such lists that could not
// take an id the other did. Code is a write-back failure's (WriteBackFailure.Code).
type UnpaidKey struct {
	Key    string        `json:"key"`
	Lost   bool          `json:"lost,omitempty"`
	Reason string        `json:"reason"`
	Code   waxerr.Reason `json:"code,omitempty"`
}

// payment is what a write of an item's files pays beside its fields and credits.
type payment struct {
	files           map[model.PID]bool // the files that owe it, the only ones written
	values          []meta.TagEdit     // of its album, its release group, its artists and where it came from
	settles, strips []string           // the owed keys of the values, and those whose strip the files carry out
	artistIDs       bool               // the lists of artist ids are made again
}

// PayOwed writes into the files of items what they owe (model.DiagTagWriteOwed): what the catalog holds
// now for each key, or what it gave up taken off. It is no edit. No value, lock or provenance row
// changes, so a lock is nothing to pass.
//
// An album's or a release group's id goes on every file of its own songs or on none, so it is written only
// where the others name it already or are paid in the same call. A list of artist ids is made where
// everybody the credit names has one that counts (EntityEditOptions.WriteBack). What is not paid stays
// owed, and the report says why: a library that is read-only, a file that cannot take the tag. Like every
// write-back it goes file by file, so a failure on one does not hold the rest, and only a cancel is an
// error, beside the report of the files done by then.
func (l *Library) PayOwed(ctx context.Context, items []model.PID) (*PayReport, error) {
	const op = "waxbin.PayOwed"
	if len(items) == 0 {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "no items to pay for")
	}
	p := payer{l: l, op: op, owed: map[model.PID]map[string]model.FileDiagnostic{}, failed: map[model.PID][]WriteBackFailure{}, held: map[model.PID]string{},
		of: map[model.PID][]model.ItemFileRef{}, albumSorts: map[model.PID][]model.PID{}, artistSorts: map[model.PID][]model.PID{}}
	var views []*model.ItemView
	seen := map[model.PID]bool{}
	for _, pid := range items {
		if seen[pid] {
			continue
		}
		seen[pid] = true
		item, err := l.store.ItemByPID(ctx, pid)
		if err != nil {
			return nil, err
		}
		views = append(views, item)
		rows, err := l.owedRows(ctx, pid)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if p.owed[r.FilePID] == nil {
				p.owed[r.FilePID] = map[string]model.FileDiagnostic{}
				p.order = append(p.order, r.FilePID)
				p.of[pid] = append(p.of[pid], model.ItemFileRef{FilePID: r.FilePID})
			}
			p.owed[r.FilePID][r.TagKey] = r
		}
	}
	var cut error
	for _, item := range views {
		if cut = p.pay(ctx, item); cut != nil {
			break
		}
	}
	ctx = context.WithoutCancel(ctx) // what follows from the files written is due after a cancel too
	p.followSorts(ctx)
	rep, err := p.report(ctx, views)
	return rep, cmp.Or(cut, err)
}

func (l *Library) owedRows(ctx context.Context, item model.PID) ([]model.FileDiagnostic, error) {
	return l.store.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: item, Code: model.DiagTagWriteOwed, Origin: model.OriginEdit, OmitItemPID: true})
}

// payer is one PayOwed call.
type payer struct {
	l      *Library
	op     string
	owed   map[model.PID]map[string]model.FileDiagnostic // by file and key, as the call found them
	order  []model.PID
	of     map[model.PID][]model.ItemFileRef // the files an item was found to owe for
	failed map[model.PID][]WriteBackFailure
	held   map[model.PID]string // why an album's or a release group's id is held, "" where it is not
	// The files that took an album's or an artist's sort, which the catalog follows once for each.
	albumSorts, artistSorts map[model.PID][]model.PID
}

// pay writes an item's files, those owing the same in one pass. Only a cancel is an error.
func (p *payer) pay(ctx context.Context, item *model.ItemView) error {
	files, err := p.l.store.ItemFiles(ctx, item.PID)
	if err != nil {
		return p.fail(ctx, p.of[item.PID], err)
	}
	groups := map[string][]model.ItemFileRef{}
	for _, ref := range files {
		rows := p.owed[ref.FilePID]
		if len(rows) == 0 {
			continue
		}
		var sig strings.Builder
		for _, key := range slices.Sorted(maps.Keys(rows)) {
			sig.WriteString(key)
			if rows[key].Writes {
				sig.WriteByte('+')
			}
			if !rows[key].Strip.Empty() {
				sig.WriteByte('-')
			}
			sig.WriteByte('\n')
		}
		groups[sig.String()] = append(groups[sig.String()], ref)
	}
	for _, sig := range slices.Sorted(maps.Keys(groups)) {
		if err := p.payFiles(ctx, item, groups[sig]); err != nil {
			return p.fail(ctx, groups[sig], err)
		}
	}
	return nil
}

// fail notes why files were not written, unless it was for a cancel, which it hands back.
func (p *payer) fail(ctx context.Context, files []model.ItemFileRef, err error) error {
	if ctx.Err() != nil {
		return waxerr.FromContext(p.op, ctx.Err(), waxerr.CodeCanceled)
	}
	if wb, ok := errors.AsType[*WriteBackError](err); ok && len(wb.Failures) > 0 {
		err = errors.New(wb.Failures[0].Reason)
	}
	for _, ref := range files {
		p.failed[ref.FilePID] = append(p.failed[ref.FilePID], WriteBackFailure{FilePID: ref.FilePID, Reason: err.Error()})
	}
	return nil
}

// payFiles writes files of an item that owe the same keys.
func (p *payer) payFiles(ctx context.Context, item *model.ItemView, files []model.ItemFileRef) error {
	l, rows := p.l, p.owed[files[0].FilePID]
	w := itemWrite{itemEdit: true, pay: &payment{files: map[model.PID]bool{}}}
	for _, ref := range files {
		w.pay.files[ref.FilePID] = true
	}
	var fields, tags []string
	var art, albumArt, spellsAlbum, spellsArtists, writesText bool
	var ids []model.MergeEntity
	var moot []string // keys there is nothing to write for by now
	value := func(et model.MergeEntity, field, v string) {
		w.pay.values = append(w.pay.values, entityTagEditsForFields(et, map[string]string{field: v})...)
		w.pay.settles = append(w.pay.settles, string(et)+"."+field)
	}
	for _, key := range slices.Sorted(maps.Keys(rows)) {
		if !rows[key].Strip.Empty() && key != model.OwedArtistMBID {
			w.pay.strips = append(w.pay.strips, key)
			writesText = true
		}
		name, custom := model.CutTagPrefix(key)
		et, field, entity := strings.Cut(key, ".")
		switch {
		case key == model.OwedArtistMBID:
			w.pay.artistIDs = true
		case !rows[key].Writes:
			continue // its strip is all
		case key == model.OwedArt:
			art = true
			continue
		case key == model.OwedAlbumArt:
			albumArt = true
			continue
		case custom:
			tags = append(tags, name)
			continue
		case key == model.OwedAcquisition:
			edits, err := p.origin(ctx, item.PID)
			if err != nil {
				return err
			}
			w.pay.values, w.pay.settles = append(w.pay.values, edits...), append(w.pay.settles, key)
		case key == model.OwedAlbumMBID || key == model.OwedReleaseGroupMBID:
			mbid, held, err := p.releaseID(ctx, item, files, model.MergeEntity(et), key)
			if err != nil {
				return err
			}
			if mbid == "" {
				if !held && rows[key].Strip.Empty() {
					moot = append(moot, key)
				}
				continue
			}
			value(model.MergeEntity(et), "mbid", mbid)
			ids = append(ids, model.MergeEntity(et))
		case key == "artist.sort":
			spellsArtists = true
		case entity && et == string(model.MergeAlbum) && field == "sort":
			v, err := p.curatedSort(ctx, model.MergeAlbum, item.AlbumPID)
			if err != nil {
				return err
			}
			value(model.MergeAlbum, "sort", v)
			spellsAlbum = true
		case entity && (et == string(model.MergeAlbum) || et == string(model.MergeReleaseGroup)):
			v, err := p.entityValue(ctx, item, model.MergeEntity(et), field)
			if err != nil {
				return err
			}
			value(model.MergeEntity(et), field, v)
		default:
			if role, credit := model.CutCreditPrefix(key); credit {
				w.roles = append(w.roles, creditRoleEdit{role: model.ContributorRole(role)})
			} else {
				fields = append(fields, key)
			}
		}
		writesText = true
	}
	var sorts map[model.PID][]string
	var err error
	if spellsArtists {
		if sorts, err = p.spelledBy(ctx, item, &w); err != nil {
			return err
		}
		if len(sorts) == 0 {
			moot = append(moot, string(model.MergeArtist)+".sort")
		}
	}
	for _, ref := range files {
		if err := l.store.SettleTagWriteOwed(ctx, ref.FilePID, moot); err != nil {
			return err
		}
	}
	if len(fields) > 0 {
		if w.edits, err = l.store.ItemFieldValues(ctx, item.PID, fields); err != nil {
			return err
		}
	}
	if len(w.roles) > 0 {
		credits, err := l.store.ItemCredits(ctx, item.PID)
		if err != nil {
			return err
		}
		for i := range w.roles {
			for _, c := range credits {
				if c.Role == w.roles[i].role {
					w.roles[i].names = append(w.roles[i].names, c.Credited())
				}
			}
		}
	}
	if writesText {
		wbErr, err := l.writeItem(ctx, p.op, item.PID, w)
		p.note(files, wbErr)
		if wbErr != nil {
			p.follow(context.WithoutCancel(ctx), item, wbErr.landedOf(files), ids, spellsAlbum, sorts)
		}
		if err != nil {
			return err
		}
	}
	if len(tags) > 0 {
		if err := p.payTags(ctx, item.PID, files, tags); err != nil {
			return err
		}
	}
	if art || albumArt {
		return p.payArt(ctx, item, files, art, albumArt)
	}
	return nil
}

// note takes in what a write of files could not do, one that could not run for any of them too.
func (p *payer) note(files []model.ItemFileRef, wbErr *WriteBackError) {
	if wbErr == nil {
		return
	}
	for _, f := range wbErr.Failures {
		if f.FilePID != "" {
			p.failed[f.FilePID] = append(p.failed[f.FilePID], f)
			continue
		}
		for _, ref := range files {
			p.failed[ref.FilePID] = append(p.failed[ref.FilePID], f)
		}
	}
}

// follow has the catalog take what the files written say of their album's id, and notes whose sorts they
// took.
func (p *payer) follow(ctx context.Context, item *model.ItemView, landed []model.PID, ids []model.MergeEntity, spellsAlbum bool, sorts map[model.PID][]string) {
	for _, et := range ids {
		if err := p.l.store.SettleEntityIDWrite(ctx, et, releaseEntity(item, et), landed); err != nil {
			p.l.log.Warn("id stamp after a payment", "item", item.PID, "err", err)
		}
	}
	if spellsAlbum {
		p.albumSorts[item.AlbumPID] = append(p.albumSorts[item.AlbumPID], landed...)
	}
	for artist := range sorts {
		p.artistSorts[artist] = append(p.artistSorts[artist], landed...)
	}
}

// followSorts has the songs whose files took an album's or an artist's sort spell it that way, as the edit
// of it does. Each settles the spellings of everything by the artist, so it runs once for the call.
func (p *payer) followSorts(ctx context.Context) {
	for _, of := range []struct {
		et     model.MergeEntity
		files  map[model.PID][]model.PID
		follow func(context.Context, model.PID, []model.PID, string) error
	}{{model.MergeAlbum, p.albumSorts, p.l.store.FollowAlbumSortWrite}, {model.MergeArtist, p.artistSorts, p.l.store.FollowArtistSortWrite}} {
		for pid, files := range of.files {
			v, err := p.curatedSort(ctx, of.et, pid)
			if err == nil {
				err = of.follow(ctx, pid, files, v)
			}
			if err != nil {
				p.l.log.Warn("sort spelling after a payment", "entity", string(of.et), "pid", pid, "err", err)
			}
		}
	}
}

func releaseEntity(item *model.ItemView, et model.MergeEntity) model.PID {
	if et == model.MergeReleaseGroup {
		return item.ReleaseGroupPID
	}
	return item.AlbumPID
}

// origin is the edits of an item's source tags. The date stays as the file has it, which the catalog can
// have made up (SetAcquisition).
func (p *payer) origin(ctx context.Context, item model.PID) ([]meta.TagEdit, error) {
	a, err := p.l.store.AcquisitionByItem(ctx, item)
	if waxerr.Is(err, waxerr.CodeNotFound) {
		return meta.AcquisitionTagEdits("", "", 0), nil
	}
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(meta.AcquisitionTagEdits(a.SourceURL, a.SourceID, 0), func(e meta.TagEdit) bool { return e.Key == string(tag.AcquisitionDate) }), nil
}

// curatedSort is the sort an edit gave an entity, "" for none.
func (p *payer) curatedSort(ctx context.Context, et model.MergeEntity, pid model.PID) (string, error) {
	rows, err := p.l.store.EntityCuration(ctx, et, pid)
	for _, r := range rows {
		if r.Field == "sort" {
			return r.Value, err
		}
	}
	return "", err
}

// spelledBy puts the sorts of the artists an item credits alone into w, and returns the artists, each
// with the spellings it gives.
func (p *payer) spelledBy(ctx context.Context, item *model.ItemView, w *itemWrite) (map[model.PID][]string, error) {
	out := map[model.PID][]string{}
	for _, artist := range []model.PID{item.ArtistPID, item.AlbumArtistPID} {
		if artist == "" || out[artist] != nil {
			continue
		}
		spelled, err := p.l.store.SpelledCredits(ctx, artist, []model.PID{item.PID})
		if err != nil {
			return nil, err
		}
		rows, err := p.l.store.EntityCuration(ctx, model.MergeArtist, artist)
		if err != nil {
			return nil, err
		}
		// A lock on the spelling the artist had gives them none.
		i := slices.IndexFunc(rows, func(r model.EntityCuration) bool { return r.Field == "sort" && r.Source != model.SourceTag })
		if i < 0 || len(spelled[item.PID]) == 0 {
			continue
		}
		for _, field := range spelled[item.PID] {
			key, _ := meta.TagKeyForField(field)
			e := meta.TagEdit{Key: key}
			if rows[i].Value != "" {
				e.Values = []string{rows[i].Value}
			}
			w.pay.values = append(w.pay.values, e)
		}
		out[artist] = spelled[item.PID]
	}
	if len(out) > 0 {
		w.pay.settles = append(w.pay.settles, string(model.MergeArtist)+".sort")
	}
	return out, nil
}

// entityValue is what an item's album or release group holds for a field its files carry.
func (p *payer) entityValue(ctx context.Context, item *model.ItemView, et model.MergeEntity, field string) (string, error) {
	kind := read.EntityAlbum
	if et == model.MergeReleaseGroup {
		kind = read.EntityReleaseGroup
	}
	info, err := p.l.store.EntityByPID(ctx, kind, releaseEntity(item, et))
	if err != nil {
		return "", err
	}
	return map[string]string{"label": info.Label, "barcode": info.Barcode, "catalog_number": info.CatalogNumber, "country": info.Country, "original_date": info.OriginalDate}[field], nil
}

// releaseID is the id of an item's album or release group where it can go in files, and "" where there is
// none or it is held, which the report says for each.
func (p *payer) releaseID(ctx context.Context, item *model.ItemView, files []model.ItemFileRef, et model.MergeEntity, key string) (mbid string, held bool, err error) {
	pid := releaseEntity(item, et)
	if mbid = item.AlbumMBID; et == model.MergeReleaseGroup {
		mbid = item.ReleaseGroupMBID
	}
	if pid == "" || mbid == "" {
		return "", false, nil
	}
	tagKey := entityTagKey(et, "mbid")
	edits := []meta.TagEdit{{Key: tagKey, Values: []string{mbid}}}
	guests, err := p.l.store.GuestsAmong(ctx, []model.PID{item.PID})
	if err != nil {
		return "", false, err
	}
	why := ""
	if _, guest := guests[files[0].FilePID]; guest {
		why = p.l.entityIDHeld(ctx, files, edits, tagKey)
	} else if known, asked := p.held[pid]; asked {
		why = known
	} else {
		lacking, err := p.l.store.FilesLackingID(ctx, et, pid)
		if err != nil {
			return "", false, err
		}
		for _, ref := range lacking {
			if !p.owed[ref.FilePID][key].Writes {
				why = ref.DisplayPath + " lacks it and is not paid with this one"
				break
			}
		}
		if why == "" {
			why = p.l.entityIDHeld(ctx, lacking, edits, tagKey)
		}
		if why != "" {
			why = "the " + strings.ReplaceAll(string(et), "_", " ") + "'s id goes on every member file or none, and " + why
		}
		p.held[pid] = why
	}
	if why == "" {
		return mbid, false, nil
	}
	for _, ref := range files {
		p.failed[ref.FilePID] = append(p.failed[ref.FilePID], WriteBackFailure{FilePID: ref.FilePID, Key: tagKey, Reason: why})
	}
	return "", true, nil
}

// payTags writes an item's custom tags as the catalog has them.
func (p *payer) payTags(ctx context.Context, item model.PID, files []model.ItemFileRef, keys []string) error {
	held, err := p.l.store.ItemTags(ctx, item)
	if err != nil {
		return err
	}
	writes := make([]meta.TagEdit, len(keys))
	for i, key := range keys {
		writes[i].Key = key
		for _, t := range held {
			if t.Key == key {
				writes[i].Values = t.Values
			}
		}
	}
	var written int
	settles, apply := customTagWrite(ctx, writes, &written)
	wbErr := &WriteBackError{ItemPID: item}
	err = p.l.writeBackFiles(ctx, p.op, model.OriginEdit, files, wbErr, nil, settles, apply)
	p.note(files, wbErr)
	return err
}

// payArt puts the cover an item has of its own in its files, else its album's where that is owed, or
// takes theirs out. A file holds the one picture, so it pays for both.
func (p *payer) payArt(ctx context.Context, item *model.ItemView, files []model.ItemFileRef, own, album bool) error {
	var cover []byte
	var err error
	var owed []string
	if own {
		cover, err = p.l.store.OwnFront(ctx, model.ArtTrack, item.PID)
		owed = append(owed, model.OwedArt)
	}
	if album && err == nil {
		if len(cover) == 0 {
			cover, err = p.l.store.OwnFront(ctx, model.ArtAlbum, item.AlbumPID)
		}
		owed = append(owed, model.OwedAlbumArt)
	}
	if err != nil {
		return err
	}
	wbErr, err := p.l.embedPicture(ctx, p.op, item.PID, files, cover, owed)
	p.note(files, wbErr)
	return err
}

// report reads what each file owes by now against what it did.
func (p *payer) report(ctx context.Context, items []*model.ItemView) (*PayReport, error) {
	left := map[model.PID]map[string]bool{}
	for _, item := range items {
		rows, err := p.l.owedRows(ctx, item.PID)
		if err != nil {
			return &PayReport{}, err
		}
		for _, r := range rows {
			if left[r.FilePID] == nil {
				left[r.FilePID] = map[string]bool{}
			}
			left[r.FilePID][r.TagKey] = true
		}
	}
	rep := &PayReport{}
	for _, file := range p.order {
		out := PaidFile{FilePID: file}
		for _, key := range slices.Sorted(maps.Keys(p.owed[file])) {
			out.Path = p.owed[file][key].DisplayPath
			why := p.why(file, key)
			switch {
			case left[file][key]:
				out.Unpaid = append(out.Unpaid, UnpaidKey{Key: key, Reason: cmp.Or(why.Reason, "it was not written"), Code: why.Code})
			case why.Lost:
				out.Unpaid = append(out.Unpaid, UnpaidKey{Key: key, Lost: true, Reason: why.Reason})
			default:
				out.Paid = append(out.Paid, key)
			}
		}
		// A tag no unpaid key accounts for is one that came off beside what was paid, or the one of a key's
		// two that could not take it.
		for _, f := range p.failed[file] {
			said := slices.ContainsFunc(out.Unpaid, func(u UnpaidKey) bool { return u.Key == f.Key || inTags(u.Key, f.Key) })
			if f.Key != "" && !said {
				out.Unpaid = append(out.Unpaid, UnpaidKey{Key: f.Key, Lost: f.Lost, Reason: f.Reason, Code: f.Code})
			}
		}
		rep.Files = append(rep.Files, out)
	}
	return rep, nil
}

// why is the failure that left a file owing key: one about a tag it goes in, or about the file whole.
func (p *payer) why(file model.PID, key string) WriteBackFailure {
	var whole WriteBackFailure
	for _, f := range p.failed[file] {
		if f.Key == "" {
			whole = f
		} else if inTags(key, f.Key) {
			return f
		}
	}
	return whole
}

func inTags(key, tagKey string) bool {
	return slices.ContainsFunc(owedTags(key), func(k string) bool { return strings.EqualFold(k, tagKey) })
}

// owedTags are the tags an owed key goes in.
func owedTags(key string) []string {
	if name, custom := model.CutTagPrefix(key); custom {
		return []string{name}
	}
	if role, credit := model.CutCreditPrefix(key); credit {
		if k, ok := meta.RoleTagKey(model.ContributorRole(role)); ok {
			return []string{k}
		}
		return nil
	}
	switch key {
	case model.OwedArtistMBID:
		return []string{meta.ArtistIDTagKey, meta.AlbumArtistIDTagKey}
	case model.OwedAcquisition:
		return []string{string(tag.SourceURL), string(tag.SourceID)}
	case "artist.sort":
		return []string{string(tag.ArtistSort), string(tag.AlbumArtistSort)}
	}
	if et, field, entity := strings.Cut(key, "."); entity {
		if k, ok := meta.EntityFieldTagKey(model.MergeEntity(et), field); ok {
			return []string{k}
		}
		return nil
	}
	out, _ := meta.BookFieldTagKeys(key)
	if k, ok := meta.TagKeyForField(key); ok {
		out = append(slices.Clone(out), k)
	}
	return out
}
