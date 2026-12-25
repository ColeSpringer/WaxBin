package inbox

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/organize"
)

// numberBooks names each staged book's files the way organize names a book's files, keyed
// as the scan will group them, and orders them to land. A book the catalog already holds
// keeps its parts and its layout: the staged parts number among them, a part whose tags and
// name give no place coming after them. Otherwise the part with the strongest book signal
// lands first, so the catalog makes it the primary file whose tags own the metadata
// organize renders the folder from, and every part renders under its layout. Files the
// folder rule joined land after the parts their own tags make, which are the book they
// join, and a copy or another encoding of a part is its alternate once cataloged, numbered
// like it and told apart. With no audio read (readAudio false), no file of the library is
// read either.
func (s *Service) numberBooks(ctx context.Context, files []*staged, spelling map[string]string, readAudio bool) []*staged {
	groups := map[string][]*staged{}
	var keys []string
	for _, f := range files {
		if f.Outcome != OutcomeImport || f.Kind != model.KindBook || f.book == "" {
			continue
		}
		key := strconv.FormatInt(f.Library.ID, 10) + "\x00" + f.book
		if groups[key] == nil {
			keys = append(keys, key)
		}
		groups[key] = append(groups[key], f)
	}
	landing := map[*staged][]*staged{}
	for _, key := range keys {
		first := groups[key][0]
		landing[first] = s.numberBook(ctx, key, groups[key], spelling, readAudio)
	}
	out := make([]*staged, 0, len(files))
	landed := map[*staged]bool{}
	for _, f := range files {
		if landed[f] {
			continue
		}
		if order, ok := landing[f]; ok {
			for _, g := range order {
				out = append(out, g)
				landed[g] = true
			}
			continue
		}
		out = append(out, f)
	}
	return out
}

// numberBook names one staged book's files and returns them in the order they land.
func (s *Service) numberBook(ctx context.Context, key string, files []*staged, spelling map[string]string, readAudio bool) []*staged {
	sortKey := make(map[*staged]string, len(files))
	for _, f := range files {
		sortKey[f] = model.SortKey(f.Src)
	}
	slices.SortStableFunc(files, func(x, y *staged) int {
		if c := cmp.Compare(x.place, y.place); c != 0 {
			return c
		}
		return strings.Compare(sortKey[x], sortKey[y])
	})
	var lead []*staged
	partOf := map[*staged]*staged{}
	for _, f := range files {
		i := slices.IndexFunc(lead, func(p *staged) bool {
			return p.Essence != "" && p.Essence == f.Essence || p.place == f.place && model.OtherEncoding(p.file(), f.file(), p.encodes() || f.encodes())
		})
		switch {
		case i < 0:
			lead = append(lead, f)
		case model.CompareQuality(f.file(), lead[i].file()) < 0:
			partOf[lead[i]], lead[i] = f, f
		default:
			partOf[f] = lead[i]
		}
	}
	partFor := func(f *staged) *staged {
		for partOf[f] != nil {
			f = partOf[f]
		}
		return f
	}
	view, parts := s.catalogBook(ctx, lead[0])
	multipart := view != nil || len(lead) > 1
	for _, f := range files {
		f.Unit, f.Alternate = "book\x00"+key, partOf[f] != nil
		multipart = multipart || f.partCount() > 1
		if view != nil {
			f.BookPID = view.PID
		}
	}
	for _, f := range files {
		f.Multipart = multipart
	}

	number := map[*staged]organize.PartNumber{}
	used := map[string]bool{}
	var last organize.PartNumber
	var owner *staged
	layout := ""
	if view != nil {
		v := *view
		spellAuthor(&v, spelling)
		layout, last = s.catalogNumbers(ctx, &v, parts, lead, number, used, readAudio)
	} else {
		owner = lead[0]
		for _, f := range lead {
			if f.tags.BookSignal > owner.tags.BookSignal {
				owner = f
			}
		}
		layout, last = owner.rel, stagedNumbers(lead, owner, number)
		// The author takes the spelling the catalog keeps for it, as organize files it.
		if v := acquiredItemView(owner.tags, owner.Src, model.KindBook); spellAuthor(v, spelling) {
			if rel, err := organize.RenderRelPath(owner.prof, v); err == nil {
				layout = rel
			}
		}
	}
	for _, f := range lead {
		if f.Alternate {
			continue
		}
		if n, ok := number[f]; ok {
			f.RelDst = organize.BookPartRelPath(layout, n, last, filepath.Ext(f.Src))
		} else if f == owner {
			f.RelDst = layout
		}
		used[pathx.CollisionKey(f.RelDst)] = true
	}
	for _, f := range files {
		if !f.Alternate {
			continue
		}
		part := partFor(f)
		for n := 1; ; n++ {
			rel := organize.CopyRelPath(layout, number[part], last, n, filepath.Ext(f.Src))
			if !used[pathx.CollisionKey(rel)] && !pathExists(filepath.Join(string(f.Library.Root), rel)) {
				f.RelDst, used[pathx.CollisionKey(rel)] = rel, true
				break
			}
		}
		f.Position = part.Position
	}
	order := make([]*staged, 0, len(files))
	if owner != nil {
		order = append(order, owner)
	}
	for _, joined := range []bool{false, true} {
		for _, f := range lead {
			if f != owner && !f.Alternate && f.Joined == joined {
				order = append(order, f)
			}
		}
	}
	for _, f := range files {
		if f.Alternate {
			order = append(order, f)
		}
	}
	return order
}

// partCount is the count of parts the book takes from a staged file: its assignment's when
// that gives one, else the count the file's own tags state.
func (s *staged) partCount() int {
	if s.Assign != nil && s.Assign.Total > 0 {
		return s.Assign.Total
	}
	return s.raw.TrackTotal
}

// catalogBook returns the book the catalog's target library holds under a staged part's
// key, with its parts, or nil.
func (s *Service) catalogBook(ctx context.Context, f *staged) (*model.ItemView, []model.ItemFileRef) {
	view, parts, err := s.store.BookByKey(ctx, f.Library.ID, f.book)
	if err != nil {
		s.log.Warn("import: reading the book a staged part joins", "src", f.Src, "err", err)
		return nil, nil
	}
	if view == nil || len(parts) == 0 {
		return nil, nil
	}
	return view, parts
}

// catalogNumbers numbers a staged book's parts among the parts the catalog holds of it,
// in the order the catalog keeps (position, its own parts first), a staged part whose
// place its tags and name do not state taking the next place after the last. A staged
// copy of a cataloged part, or another encoding of one at its place, is that part's
// other file once scanned, so it is an alternate numbered by the part, unless it is the
// part's own audio while the part's file is gone, which restores the part in its place. A
// staged part held from the place it would take (HoldPlaceTaken, HoldNoPart) is numbered
// with none. The names the cataloged parts take are marked used. It returns the layout the
// book's files sit under and the last number. With no audio read, the cataloged parts are
// known by their places alone: their rows and files are left unread.
func (s *Service) catalogNumbers(ctx context.Context, view *model.ItemView, parts []model.ItemFileRef, lead []*staged, number map[*staged]organize.PartNumber, used map[string]bool, readAudio bool) (string, organize.PartNumber) {
	layout, err := organize.RenderRelPath(lead[0].prof, view)
	if err != nil {
		layout = lead[0].rel
	}
	audio := make([]*model.File, len(parts))
	if readAudio {
		for i, p := range parts {
			f, err := s.store.FileByPID(ctx, p.FilePID)
			if err != nil {
				s.log.Warn("import: reading a part of the book a staged part joins", "part", p.DisplayPath, "err", err)
				continue
			}
			audio[i] = f
		}
	}
	twin := map[*staged]int{}
	for _, f := range lead {
		for i, a := range audio {
			if a != nil && (f.Essence != "" && f.Essence == a.EssenceHash ||
				f.placeStated && f.place == parts[i].Position && model.OtherEncoding(f.file(), *a, f.encodes())) {
				twin[f] = i
				break
			}
		}
	}
	gone := func(i int) bool { return audio[i] != nil && !pathExists(string(audio[i].Path)) }
	// part names cataloged part i as a hold's reason does, saying so when its file is gone.
	part := func(i int) string {
		if gone(i) {
			return parts[i].DisplayPath + " (its file is gone)"
		}
		return parts[i].DisplayPath
	}
	// titled says whether a staged file carries the title cataloged part i's file states,
	// each read once; a part whose file is gone or will not read carries none.
	titles := map[int]*string{}
	titled := func(f *staged, i int) bool {
		t, ok := titles[i]
		if !ok {
			if audio[i] != nil && !gone(i) {
				fm, err := s.readTags(ctx, string(audio[i].Path))
				if err != nil {
					s.log.Warn("import: reading the title of a part of the book a staged file joins", "part", parts[i].DisplayPath, "err", err)
				} else {
					t = &fm.Tags.Title
				}
			}
			titles[i] = t
		}
		return t != nil && identity.MatchKey(f.raw.Title) == identity.MatchKey(*t)
	}
	runsAsLong := func(f *staged, i int) bool {
		return audio[i] != nil && model.EncodingLengthsMatch(f.tags.DurationMS, audio[i].DurationMS)
	}
	taken := func(f *staged, i int, reason string) {
		f.Refuse(OutcomeQuarantine, HoldPlaceTaken, reason, &Occupant{Path: parts[i].DisplayPath, FilePID: parts[i].FilePID, ItemPID: view.PID})
	}
	// A book of one file, as organize names it by the book alone, downloaded again whole is a
	// file that runs as long as the book's part and states no place, or only the first of one
	// part where the part stands at no number. Where it meets the part's place on any read
	// (its own, stating none), it is that part's other file in another codec, rate or depth.
	// Otherwise it is held when it carries the part's own title too (or the part's file is
	// gone), since only a host's word pairs the two (Assignment.Encodings) and the next part
	// of a book acquired part by part may run as long. A file counting several parts is a
	// part of a book of several.
	if len(parts) == 1 && audio[0] != nil {
		if _, numbered := organize.LonePart(organize.PartAt(parts[0].Position), view.PartTotal); !numbered {
			for _, f := range lead {
				_, ownNumber := organize.LonePart(organize.PartAt(f.place), f.raw.TrackTotal)
				whole := !f.placeGiven && f.partCount() <= 1 && (!f.placeStated || !ownNumber && f.place != parts[0].Position)
				if _, ok := twin[f]; ok || !whole || !runsAsLong(f, 0) {
					continue
				}
				switch {
				case !f.placeStated && f.place == parts[0].Position && model.OtherEncoding(f.file(), *audio[0], false):
					twin[f] = 0
				case gone(0):
					taken(f, 0, "it runs as long as its book's only part "+part(0))
				case titled(f, 0):
					taken(f, 0, "it runs as long as its book's only part "+part(0)+", under its title")
				}
			}
		}
	}
	// A place an assignment gives a part is held by no other: one a part of the book holds
	// keeps the staged part out, and with it the rest of the book, as it does an encoding of
	// that part that does not run as long. A place a part's tags or name give it is held where
	// a part there plausibly is the file again, running as long or carrying its title; parts
	// a downloader tags alike (each a track one) still land. A place a front or back matter
	// part sorts to is no number, and holds nothing, nor does the back matter when assigned,
	// unless to an encoding of a part there. An encoding given a place no part holds is a part
	// there, unless a part of the book stands at no number, which no given place names.
	unnumbered := slices.IndexFunc(parts, func(p model.ItemFileRef) bool {
		_, place := model.SplitPartPosition(p.Position)
		return place == 0
	})
	for _, f := range lead {
		if _, ok := twin[f]; ok || !f.placeStated || f.Outcome != OutcomeImport {
			continue
		}
		i := slices.IndexFunc(parts, func(p model.ItemFileRef) bool { return p.Position == f.place })
		switch at := organize.PartAt(f.place); {
		case f.placeGiven && i >= 0 && (f.encodes() || at.Track != model.BackMatterPlace):
			reason := "its assigned place is held by part " + part(i)
			if f.encodes() {
				reason += ", which does not run as long"
			}
			taken(f, i, reason)
		case f.placeGiven && f.encodes() && unnumbered >= 0:
			p := parts[unnumbered]
			f.Refuse(OutcomeQuarantine, HoldNoPart, "no part of its book stands at its assigned place, and part "+part(unnumbered)+" stands at no number",
				&Occupant{Path: p.DisplayPath, FilePID: p.FilePID, ItemPID: view.PID})
		case !f.placeGiven && i >= 0 && model.PartNumbered(at.Track):
			for j := range parts {
				if parts[j].Position == f.place && (runsAsLong(f, j) || titled(f, j)) {
					taken(f, j, "its place is held by part "+part(j))
					break
				}
			}
		}
	}
	type entry struct {
		pos  int
		part int // the cataloged part's index, or -1
		f    *staged
	}
	all := make([]entry, 0, len(parts)+len(lead))
	next := 0
	for i, p := range parts {
		all = append(all, entry{pos: p.Position, part: i})
		next = max(next, p.Position)
	}
	for _, f := range lead {
		if _, ok := twin[f]; !ok && f.placeStated && f.Outcome == OutcomeImport {
			next = max(next, f.place)
		}
	}
	for _, f := range lead {
		if _, ok := twin[f]; ok || f.Outcome != OutcomeImport {
			continue
		}
		if !f.placeStated {
			next++
			f.place, f.Position = next, next
		}
		all = append(all, entry{pos: f.place, part: -1, f: f})
	}
	slices.SortStableFunc(all, func(x, y entry) int { return cmp.Compare(x.pos, y.pos) })
	places := make([]organize.PartNumber, len(all))
	for i, e := range all {
		places[i] = organize.PartAt(e.pos)
	}
	numbers, last := organize.NumberParts(places, view.PartTotal)
	// A book left at one part keeps the name organize gives a lone part.
	if len(all) == 1 {
		if l, ok := organize.LonePart(places[0], view.PartTotal); ok {
			last = l
		} else {
			numbers[0] = organize.PartNumber{}
		}
	}
	partNumber := make([]organize.PartNumber, len(parts))
	for i, e := range all {
		if e.f != nil {
			number[e.f] = numbers[i]
			continue
		}
		partNumber[e.part] = numbers[i]
		used[pathx.CollisionKey(organize.BookPartRelPath(layout, numbers[i], last, filepath.Ext(parts[e.part].DisplayPath)))] = true
	}
	for f, i := range twin {
		// The part's own audio staged again while its file is gone restores the part, under
		// the part's own name; otherwise it is the part's other file beside it.
		restores := audio[i] != nil && f.Essence == audio[i].EssenceHash && !pathExists(string(audio[i].Path))
		number[f], f.Alternate, f.place, f.Position = partNumber[i], !restores, parts[i].Position, parts[i].Position
	}
	return layout, last
}

// stagedNumbers numbers the parts of a staged book the catalog holds none of: a lone part
// as organize names one (LonePart), several by NumberParts, padded to the owner's tagged
// part total.
func stagedNumbers(lead []*staged, owner *staged, number map[*staged]organize.PartNumber) organize.PartNumber {
	if len(lead) == 1 {
		p := organize.PartAt(owner.place)
		last, ok := organize.LonePart(p, owner.tags.TrackTotal)
		if ok {
			number[owner] = p
		}
		return last
	}
	places := make([]organize.PartNumber, len(lead))
	for i, f := range lead {
		places[i] = organize.PartAt(f.place)
	}
	numbers, last := organize.NumberParts(places, owner.tags.TrackTotal)
	for i, f := range lead {
		number[f] = numbers[i]
	}
	return last
}

// HoldUnits keeps a unit's files where they are when one of its own files will not land:
// a book's own part (one its tags make, not a file joined to it or a copy of a part), since
// the rest were named and laid out with it, and, in a plan that holds units, a track of an
// album that is quarantined, at any stage (a duplicate's audio is in the catalog already,
// and the album's other tracks land where they would beside it), or a refused file no tag
// could be read from, which holds every file with a unit. A held file keeps no destination:
// an import planned again lays it out around what the catalog then holds. Apply runs it
// again over the outcomes it rechecks.
func HoldUnits(actions []Action) {
	held := map[string]string{}
	for _, a := range actions {
		book := a.Kind == model.KindBook
		if a.Unit == "" || a.Joined || a.Alternate || a.Outcome == OutcomeImport || !book && a.Outcome != OutcomeQuarantine {
			continue
		}
		if _, ok := held[a.Unit]; !ok {
			held[a.Unit] = a.Src
		}
	}
	for i := range actions {
		a := &actions[i]
		src, ok := held[a.Unit]
		if wild, found := held[anyUnit]; !ok && found && a.Unit != "" {
			src, ok = wild, true
		}
		if !ok || a.Outcome != OutcomeImport {
			continue
		}
		if a.Kind == model.KindBook {
			a.Refuse(OutcomeQuarantine, HoldBook, "held with its book, whose part "+filepath.Base(src)+" will not land", &Occupant{StagedSrc: src})
		} else {
			a.Refuse(OutcomeQuarantine, HoldAlbum, "held with its album, whose track "+filepath.Base(src)+" will not land", &Occupant{StagedSrc: src})
		}
	}
}
