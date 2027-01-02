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
	"github.com/colespringer/waxbin/scan"
)

// alignAlbums renders each staged track the way the catalog will file it once it has
// landed, so a track tagged a year or a spelling apart from the rest lands in its album's
// folder: each artist under the name the catalog keeps for it, else the first spelling the
// import carries, and each staged album under the year its tracks give together
// (model.AlbumYear) and its first track's title. A staged album is what the scan would key as
// one if the files stayed where they are staged, so two releases of one name staged in
// folders of their own keep their own years; files a host handed over lie wherever it keeps
// them, so those go by their names and ids, parted where they are two albums of one name
// (partNamesakes). A track that joins an album the catalog holds (Store.AlbumsLed) is laid out as
// the files beside it are, by that album's title and year, and where a host gave it names (Place)
// by its album artist and compilation flag too, in the folder the album's songs lie in: once
// the host has written the names, they and the folder are what puts the song on the album. One with
// no song has no files to lie beside, and leaves the track to its own names and its host's.
func (s *Service) alignAlbums(ctx context.Context, req Request, files []*staged, spelling map[string]string) error {
	var tracks []*staged
	for _, f := range files {
		if f.Outcome == OutcomeImport && f.Kind == model.KindTrack {
			tracks = append(tracks, f)
		}
	}
	if len(tracks) == 0 {
		return nil
	}

	groups := map[string][]*staged{}
	var order []string
	for _, f := range tracks {
		folder := ""
		if !req.Acquired {
			folder = identity.AlbumFolder(stagingRoot(req.Source, f.Src), f.Src)
		}
		album := identity.AlbumKey(f.tags.MBReleaseID, releaseGroupKey(f.tags), 0, folder)
		if album == "" {
			continue
		}
		key := strconv.FormatInt(f.Library.ID, 10) + "\x00" + album
		if groups[key] == nil {
			order = append(order, key)
		}
		groups[key] = append(groups[key], f)
	}
	if req.Acquired {
		for _, key := range slices.Clone(order) {
			for i, part := range partNamesakes(req, groups[key]) {
				if i == 0 {
					groups[key] = part
					continue
				}
				k := key + "\x00" + strconv.Itoa(i)
				groups[k], order = part, append(order, k)
			}
		}
	}
	views := make(map[*staged]*model.ItemView, len(tracks))
	for _, f := range tracks {
		view := acquiredItemView(f.tags, f.Src, f.Kind)
		if name := spelling[identity.NameKey(view.AlbumArtist)]; name != "" {
			view.AlbumArtist = name
		}
		if name := spelling[identity.NameKey(view.Artist)]; name != "" {
			view.Artist = name
		}
		views[f] = view
	}
	for _, key := range order {
		group := groups[key]
		years := make([]int, len(group))
		for i, f := range group {
			years[i] = f.tags.Year
		}
		year := model.AlbumYear(years)
		for _, f := range group {
			if year != 0 {
				views[f].Year = year
			}
			views[f].Album = group[0].tags.Album
		}
		// A best-of flagged as a compilation is its artist's, as the catalog will have it.
		if artist := bestOfArtist(group); artist != "" {
			for _, f := range group {
				views[f].OwnCompilation, views[f].AlbumArtist = true, cmp.Or(spelling[identity.NameKey(artist)], artist)
			}
		}
	}

	standing, err := s.albumsLed(ctx, tracks, views)
	if err != nil {
		return err
	}
	if err := s.besideFlagged(ctx, tracks, views, standing); err != nil {
		return err
	}
	folder := map[*staged]string{} // where the album a host placed the file on lies
	beside := map[*staged]*model.ItemView{}
	var joining []*staged
	for i, f := range tracks {
		al := standing[i]
		if al.PID == "" {
			continue
		}
		f.AlbumPID, f.AlbumTitle, f.AlbumArtist, f.AlbumYear, f.AlbumCompilation = al.PID, al.Title, al.AlbumArtist, al.Year, al.Compilation
		f.AlbumArtists = al.AlbumArtists
		if al.Empty {
			continue
		}
		v := *views[f]
		v.Album, v.Year = al.Title, al.Year
		// A host writes the album artist the plan gives it. Without one the file keeps its own, which
		// is what an organize files it by.
		if f.at != nil {
			v.AlbumArtist, v.Compilation = cmp.Or(al.AlbumArtist, v.AlbumArtist), al.Compilation
		}
		if !al.InFolder {
			views[f] = &v
			if f.at != nil {
				folder[f] = al.Folder
			}
			continue
		}
		beside[f] = &v
		joining = append(joining, f)
	}
	// An album found by the folder the file would land in is left by a file laid out in
	// another, as one is where the album has been given a year or a title its files have not been
	// moved by yet. The file then goes where the album was found.
	for _, partly := range []bool{false, true} {
		for _, f := range joining {
			if partly {
				v := *views[f]
				v.Album = beside[f].Album
				beside[f] = &v
			}
		}
		landing, err := s.albumsLed(ctx, joining, beside)
		if err != nil {
			return err
		}
		var apart []*staged
		for i, f := range joining {
			if landing[i].PID == f.AlbumPID {
				views[f] = beside[f]
			} else {
				apart = append(apart, f)
			}
		}
		joining = apart
	}
	for _, f := range tracks {
		view := views[f]
		if view.Year == f.tags.Year && view.Album == f.tags.Album && view.AlbumArtist == scan.AlbumFiledUnder(f.tags) &&
			view.Artist == scan.TrackArtist(f.tags) && view.Compilation == f.tags.Compilation && folder[f] == "" {
			continue
		}
		rel, err := organize.RenderRelPath(f.prof, view)
		if err != nil {
			f.Refuse(OutcomeQuarantine, HoldNoDestination, "no destination: "+err.Error(), nil)
			continue
		}
		root := string(f.Library.Root)
		if at := folder[f]; at != "" && pathx.CollisionKey(identity.AlbumFolder(root, filepath.Join(root, rel))) != pathx.CollisionKey(at) {
			rel = pathx.RelUnder(root, filepath.Join(at, filepath.Base(rel)))
		}
		f.rel, f.RelDst = rel, rel
	}
	return nil
}

// filedByItsFlag reports whether a file is flagged as a compilation's and names no album artist.
func filedByItsFlag(tags model.Tags) bool {
	return tags.Compilation && scan.AlbumFiledUnder(tags) == ""
}

// bestOfArtist is the artist of a staged album whose every file is flagged as a compilation's and names no
// album artist, where they are all by that one, alone or ahead of others, and "" otherwise.
func bestOfArtist(group []*staged) string {
	names := make([]string, len(group))
	for i, f := range group {
		if !filedByItsFlag(f.tags) {
			return ""
		}
		tags := f.tags
		tags.Compilation = false
		if names[i] = scan.AlbumFiledUnder(tags); names[i] == "" {
			return ""
		}
	}
	for _, name := range names {
		key := identity.NameKey(name)
		all := true
		for i, f := range group {
			all = all && (identity.NameKey(names[i]) == key || identity.CreditBegins(scan.TrackArtist(f.tags), map[string]bool{key: true}))
		}
		if all {
			return name
		}
	}
	return ""
}

// besideFlagged settles the tracks laid out as of a best-of that no album of their artist's takes. One goes to
// the album of an artist its credit begins with, or as one of a compilation to what lies where those go. A
// track on its own with neither may be of either kind, and is laid out as a compilation's, where the songs
// that follow it, whoever they are by, come to it.
func (s *Service) besideFlagged(ctx context.Context, tracks []*staged, views map[*staged]*model.ItemView, standing []model.StandingAlbum) error {
	alone := map[string]int{}
	for _, f := range tracks {
		if views[f].OwnCompilation {
			alone[releaseGroupKey(f.tags)]++
		}
	}
	for i, f := range tracks {
		if !views[f].OwnCompilation || standing[i].PID != "" {
			continue
		}
		var layouts []*model.ItemView
		for _, name := range identity.CreditFirsts(views[f].Artist) {
			if identity.NameKey(name) != identity.NameKey(views[f].AlbumArtist) {
				v := *views[f]
				v.AlbumArtist = name
				layouts = append(layouts, &v)
			}
		}
		various := *views[f]
		various.OwnCompilation, various.AlbumArtist = false, ""
		for _, v := range append(layouts, &various) {
			led, err := s.albumsLed(ctx, []*staged{f}, map[*staged]*model.ItemView{f: v})
			if err != nil {
				return err
			}
			if led[0].PID != "" {
				standing[i], views[f] = led[0], v
				break
			}
		}
		if standing[i].PID == "" && alone[releaseGroupKey(f.tags)] == 1 {
			views[f] = &various
		}
	}
	return nil
}

// partNamesakes parts the files of one name into the albums they are of, since a disc has one
// song at each number: two self-titled records, say, handed over as one upload. The files of a
// folder with no such clash stay together, any others go by the year each states, and those of
// one year are one album. The larger albums come first, and what is left, a song or a folder
// dated apart by a reissue, joins the first that has its numbers free.
func partNamesakes(req Request, files []*staged) [][]*staged {
	clash := func(a, b []*staged) bool {
		held := map[[2]int][]string{}
		for _, f := range a {
			at := [2]int{f.tags.DiscNo, f.tags.TrackNo}
			held[at] = append(held[at], identity.TitleKey(f.tags.Title))
		}
		return slices.ContainsFunc(b, func(f *staged) bool {
			return f.tags.TrackNo > 0 && slices.ContainsFunc(held[[2]int{f.tags.DiscNo, f.tags.TrackNo}],
				func(title string) bool { return title != identity.TitleKey(f.tags.Title) })
		})
	}
	if !clash(files, files) {
		return [][]*staged{files}
	}
	var folders []string
	in := map[string][]*staged{}
	for _, f := range files {
		dir := identity.AlbumFolder(stagingRoot(req.Source, f.Src), f.Src)
		if in[dir] == nil {
			folders = append(folders, dir)
		}
		in[dir] = append(in[dir], f)
	}
	var years []int
	of := map[int][]*staged{}
	add := func(year int, files ...*staged) {
		if of[year] == nil {
			years = append(years, year)
		}
		of[year] = append(of[year], files...)
	}
	for _, dir := range folders {
		if together := in[dir]; !clash(together, together) {
			stated := make([]int, len(together))
			for i, f := range together {
				stated[i] = f.tags.Year
			}
			add(model.AlbumYear(stated), together...)
			continue
		}
		for _, f := range in[dir] {
			add(f.tags.Year, f)
		}
	}
	slices.SortStableFunc(years, func(a, b int) int { return cmp.Compare(len(of[b]), len(of[a])) })
	var albums [][]*staged
	for _, year := range years {
		i := slices.IndexFunc(albums, func(al []*staged) bool { return !clash(al, of[year]) })
		if i < 0 {
			albums = append(albums, of[year])
		} else {
			albums[i] = append(albums[i], of[year]...)
		}
	}
	return albums
}

// albumsLed asks which album each track would join laid out by its view, the zero one for a track
// of no album or none that renders.
func (s *Service) albumsLed(ctx context.Context, tracks []*staged, views map[*staged]*model.ItemView) ([]model.StandingAlbum, error) {
	out := make([]model.StandingAlbum, len(tracks))
	var asks []model.AlbumAsk
	var of []int
	for i, f := range tracks {
		rel, err := organize.RenderRelPath(f.prof, views[f])
		if err != nil {
			continue
		}
		ask := model.AlbumAsk{Track: scan.TrackFromTags(f.tags), Path: []byte(filepath.Join(string(f.Library.Root), rel))}
		if f.at != nil {
			ask.PID, ask.Given = f.at.AlbumPID, strings.TrimSpace(f.at.ReleaseID) != ""
			ask.Named = strings.TrimSpace(f.at.Album) != "" || len(f.at.AlbumArtists) > 0
		}
		asks, of = append(asks, ask), append(of, i)
	}
	led, err := s.store.AlbumsLed(ctx, asks)
	if err != nil {
		return nil, err
	}
	for i, al := range led {
		out[of[i]] = al
	}
	return out, nil
}

// anyUnit is the unit of a refused file no tag could be read from: whatever unit it belongs
// to cannot be told, so it holds every file of the plan (HoldUnits).
const anyUnit = "*"

// planUnits gives the files of a plan that holds units the unit each lands with, whether it
// imports or was refused before it had a destination: a track its album, by the album or the
// release its host placed it by (Place), else by its album title alone, so the tracks of one
// album share it however fully each is tagged and wherever a host handed each over from; a
// refused book part its book, unless it is a copy or another
// encoding of one of the book's parts (copyOfPart), which holds nothing as a copy of a part
// never does; a refused file no tag could be read from anyUnit. An importable book part has
// its book's unit from the numbering, which runs first.
func (s *Service) planUnits(ctx context.Context, files []*staged) {
	for _, f := range files {
		switch {
		case f.Outcome == OutcomeDuplicate:
		case f.Code == HoldUnreadable:
			f.Unit = anyUnit
		case f.Kind == model.KindTrack:
			given := f.at != nil && (f.at.AlbumPID != "" || strings.TrimSpace(f.at.ReleaseID) != "")
			if given && f.at.AlbumPID != "" {
				f.Unit = "album\x00pid:" + string(f.at.AlbumPID)
			} else if album := identity.TitleKey(albumTitle(f.tags)); album != "" && !given {
				f.Unit = "album\x00" + album
			} else if id := strings.TrimSpace(f.tags.MBReleaseID); id != "" {
				f.Unit = "album\x00mbid:" + strings.ToLower(id)
			}
		case f.Outcome != OutcomeImport && f.Library != nil && f.book != "":
			if unit := "book\x00" + strconv.FormatInt(f.Library.ID, 10) + "\x00" + f.book; !s.copyOfPart(ctx, f, unit, files) {
				f.Unit = unit
			}
		}
	}
}

// copyOfPart reports whether a refused book file is a copy or another encoding of a part of
// its book, one staged with it and numbered into unit or one the catalog holds, by the rule
// the numbering marks an alternate by: the same audio, or another encoding at the part's
// place.
func (s *Service) copyOfPart(ctx context.Context, f *staged, unit string, files []*staged) bool {
	for _, g := range files {
		if g != f && g.Outcome == OutcomeImport && g.Unit == unit &&
			(f.Essence != "" && f.Essence == g.Essence || g.place == f.place && model.OtherEncoding(g.file(), f.file(), g.encodes() || f.encodes())) {
			return true
		}
	}
	_, parts := s.catalogBook(ctx, f)
	for _, p := range parts {
		a, err := s.store.FileByPID(ctx, p.FilePID)
		if err == nil && (f.Essence != "" && f.Essence == a.EssenceHash ||
			f.placeStated && f.place == p.Position && model.OtherEncoding(f.file(), *a, f.encodes())) {
			return true
		}
	}
	return false
}

// spellings maps each artist an import's tracks and books name, by match key, to the name
// the catalog keeps for it, else to the first spelling the import carries, the name the
// catalog will keep for a new one.
func (s *Service) spellings(ctx context.Context, files []*staged) (map[string]string, error) {
	var names, keys []string
	for _, f := range files {
		if f.Outcome != OutcomeImport {
			continue
		}
		if f.Kind == model.KindTrack || f.Kind == model.KindBook {
			v := acquiredItemView(f.tags, f.Src, f.Kind)
			names = append(names, v.AlbumArtist, v.Artist)
		}
	}
	for _, name := range names {
		if k := identity.NameKey(name); k != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	known, err := s.store.ArtistNames(ctx, keys)
	if err != nil {
		return nil, err
	}
	spelling := map[string]string{}
	for _, name := range names {
		if k := identity.NameKey(name); k != "" && spelling[k] == "" {
			spelling[k] = cmp.Or(known[k], strings.TrimSpace(name))
		}
	}
	return spelling, nil
}

// spellAuthor gives a book's view the spelling its author takes, reporting whether that
// changed it.
func spellAuthor(v *model.ItemView, spelling map[string]string) bool {
	name := spelling[identity.NameKey(v.Artist)]
	if name == "" || name == v.Artist {
		return false
	}
	v.Artist, v.AlbumArtist = name, name
	return true
}

// releaseGroupKey is the release group the scan will key a staged track's album under.
func releaseGroupKey(tags model.Tags) string {
	return identity.ReleaseGroupKey(tags.MBReleaseGroupID, identity.NameKey(scan.AlbumAnchor(tags)), albumTitle(tags))
}

// albumTitle is the title a staged track's album goes by (identity.AlbumTitle).
func albumTitle(tags model.Tags) string {
	return identity.AlbumTitle(tags.Album, identity.StatedAlbumArtist(tags.AlbumArtist, tags.AlbumArtists))
}
