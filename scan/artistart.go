package scan

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
)

// An artist's front and background can come from the artist's folder (model.ArtistPictureOf,
// Catalog.ArtistFolderOwner). The scan notes the pictures its walk meets and settles them as
// it ends, once the catalog says whose each folder is.
//
// An artist's picture stays with the folder that gave it for as long as the file is there
// and the folder is the artist's, so two folders holding one do not take turns. A picture in
// a folder above replaces one from below. It goes when its file does, or when its folder
// turns out another's, and never because something could not be looked at, the scan doubts
// the disk, or the music moved out from under it.

// artistPictures is what a look at a library's folders met of artists' pictures: the names
// found in each folder, and the album folders of the audio met.
type artistPictures struct {
	found  map[string][]string
	albums map[string]bool
	last   string // the folder of the last song, whose songs come together
}

func newArtistPictures() *artistPictures {
	return &artistPictures{found: map[string][]string{}, albums: map[string]bool{}}
}

// song notes the album folder of the audio file at path.
func (p *artistPictures) song(root, path string) {
	if dir := filepath.Dir(path); dir != p.last {
		p.last = dir
		p.albums[identity.AlbumFolder(root, path)] = true
	}
}

// meet notes the file at path when its name is an artist picture's.
func (p *artistPictures) meet(path string) {
	if _, ok := model.ArtistPictureOf(filepath.Base(path)); ok {
		dir := filepath.Dir(path)
		p.found[dir] = append(p.found[dir], filepath.Base(path))
	}
}

// lookAbove lists each of dirs and the folders above it up to root, root itself left out,
// noting the pictures in each, and returns the folders looked at.
func (p *artistPictures) lookAbove(root string, dirs []string) []string {
	looked := map[string]bool{}
	for _, dir := range dirs {
		for ; !pathx.SamePath(dir, root) && pathx.UnderRoot(root, dir) && !looked[dir]; dir = filepath.Dir(dir) {
			looked[dir] = true
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if e.Type().IsRegular() && !fsx.EntryIsLink(e) {
					p.meet(filepath.Join(dir, e.Name()))
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(looked))
}

// artistOffer is a picture in a folder of an artist's.
type artistOffer struct {
	dir, path string
	model.ArtistPicture
}

// compareOffers orders an artist's pictures by how they are taken: by folder, one above
// another coming first, then by name within one folder.
func compareOffers(a, b artistOffer) int {
	return cmp.Or(cmp.Compare(a.dir, b.dir), cmp.Compare(a.Rank, b.Rank), cmp.Compare(a.path, b.path))
}

// artistLook is one look at a library's folders: the pictures met, the folder walked, the
// root for the whole library and "" for none, and the folders listed besides. doubted says
// too few of the known files were there to believe what was not, as when a drive of a pool is
// out. beat, when set, is called between artists.
type artistLook struct {
	met     *artistPictures
	walked  string
	dirs    []string
	doubted bool
	beat    func() error
}

// artistArtPass settles the artists' pictures one look met.
type artistArtPass struct {
	s    *Scanner
	lib  *model.Library
	root string
	artistLook
	owners map[string]*model.ArtistFolder
	roots  map[int64]string // the other libraries' roots, read on first need
}

func (p *artistArtPass) owner(ctx context.Context, dir string) (*model.ArtistFolder, error) {
	return p.ownerIn(ctx, p.lib.ID, p.root, dir)
}

func (p *artistArtPass) ownerIn(ctx context.Context, library int64, root, dir string) (*model.ArtistFolder, error) {
	if own := p.owners[dir]; own != nil {
		return own, nil
	}
	own, err := p.s.cat.ArtistFolderOwner(ctx, library, root, dir)
	if err == nil {
		p.owners[dir] = own
	}
	return own, err
}

// settleArtistArt settles the pictures a look met, and the standing ones whose files are in
// the folders it was at, reporting how many roles it moved. A failure is logged and ends the
// pass, which the next scan makes again; only ctx's end is returned.
func (s *Scanner) settleArtistArt(ctx context.Context, lib *model.Library, look artistLook) (int, error) {
	p := &artistArtPass{s: s, lib: lib, root: string(lib.Root), artistLook: look, owners: map[string]*model.ArtistFolder{}}
	moved, err := p.run(ctx)
	if err != nil && ctx.Err() == nil {
		s.log.Warn("settling the pictures in artists' folders", "library", lib.PID, "err", err)
		err = nil
	}
	return moved, err
}

func (p *artistArtPass) run(ctx context.Context) (int, error) {
	offers, err := p.offers(ctx, p.met)
	if err != nil {
		return 0, err
	}
	ids := map[int64]bool{}
	for id := range offers {
		ids[id] = true
	}
	standing := func(dir string, exact bool) error {
		under := ""
		if dir != p.root {
			under = pathx.RelUnder(p.root, dir)
		}
		files, err := p.s.cat.ArtistPictureFiles(ctx, p.lib.ID, under)
		for _, f := range files {
			if !exact || filepath.Dir(f.RelPath) == under {
				ids[f.ArtistID] = true
			}
		}
		return err
	}
	if p.walked != "" {
		if err := standing(p.walked, false); err != nil {
			return 0, err
		}
	}
	for _, dir := range p.dirs {
		if err := standing(dir, true); err != nil {
			return 0, err
		}
	}

	slots, err := p.s.cat.ArtistArtSlots(ctx, slices.Sorted(maps.Keys(ids)))
	if err != nil {
		return 0, err
	}
	moved := 0
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		if p.beat != nil {
			if err := p.beat(); err != nil {
				return moved, err
			}
		}
		for _, role := range []model.ArtRole{model.ArtRoleFront, model.ArtRoleBackground} {
			changed, err := p.settleRole(ctx, id, role, slots[id][role], offers[id])
			if err != nil {
				return moved, err
			}
			if changed {
				moved++
			}
		}
	}
	return moved, nil
}

// offers reads the pictures met as the artists' whose folders they are in, each artist's in
// the order they are taken.
func (p *artistArtPass) offers(ctx context.Context, met *artistPictures) (map[int64][]artistOffer, error) {
	out := map[int64][]artistOffer{}
	for dir, names := range met.found {
		if pathx.SamePath(dir, p.root) {
			continue
		}
		for _, name := range names {
			pic, _ := model.ArtistPictureOf(name)
			if !pic.Named && met.albums[dir] {
				continue // most albums keep a folder.jpg of their own, which needs no asking about
			}
			own, err := p.owner(ctx, dir)
			if err != nil {
				return nil, err
			}
			given, err := p.gives(ctx, own, dir, pic)
			if err != nil {
				return nil, err
			}
			if given {
				out[own.ArtistID] = append(out[own.ArtistID], artistOffer{dir, filepath.Join(dir, name), pic})
			}
		}
	}
	for _, offers := range out {
		slices.SortFunc(offers, compareOffers)
	}
	return out, nil
}

// gives reports whether a picture in dir, whose folder own says it is, is a picture of the
// artist. One named for an artist is, whatever the folder. Any other name is as often an
// album's or a genre's, so its folder's name has to say the artist and it has to sit above
// every album under it, and not inside another folder that says the artist: one in there
// with albums under it is a box set.
func (p *artistArtPass) gives(ctx context.Context, own *model.ArtistFolder, dir string, pic model.ArtistPicture) (bool, error) {
	switch {
	case own.ArtistID == 0:
		return false, nil
	case pic.Named:
		return true, nil
	case !own.Named || !own.Above:
		return false, nil
	}
	for up := filepath.Dir(dir); !pathx.SamePath(up, p.root) && pathx.UnderRoot(p.root, up); up = filepath.Dir(up) {
		if above, err := p.owner(ctx, up); err != nil || above.Named && above.ArtistID == own.ArtistID {
			return false, err
		}
	}
	return true, nil
}

// settleRole gives one role of an artist the picture it should hold, reporting whether it
// changed.
func (p *artistArtPass) settleRole(ctx context.Context, artist int64, role model.ArtRole, slot model.ArtistArtSlot, offers []artistOffer) (bool, error) {
	if !slot.Open {
		return false, nil
	}
	ofRole := func(offers []artistOffer) []artistOffer {
		return slices.DeleteFunc(slices.Clone(offers), func(o artistOffer) bool { return o.Role != role })
	}
	offers = ofRole(offers)
	from, stands, gone := "", false, false
	var err error
	switch {
	case slot.From == nil:
	case slot.From.LibraryID != p.lib.ID:
		// Another library's picture is that library's scan to judge, but for one whose folder
		// the artist's music has left, which nothing there would replace.
		if len(offers) == 0 {
			return false, nil
		}
		if stands, err = p.standsElsewhere(ctx, slot.From); err != nil || stands {
			return false, err
		}
	default:
		from = filepath.Join(p.root, slot.From.RelPath)
		if p.doubted && p.absent(from) {
			return false, nil
		}
		if stands, gone, err = p.standing(ctx, artist, from); err != nil {
			return false, err
		}
	}
	if stands {
		dir := filepath.Dir(from)
		offers = slices.DeleteFunc(offers, func(o artistOffer) bool { return o.dir != dir && !pathx.UnderRoot(o.dir, dir) })
	}
	settled, changed, err := p.take(ctx, artist, role, slot, from, offers)
	if settled || err != nil || !gone {
		return changed, err
	}
	if p.walked != p.root {
		// The look may have passed by another folder of the artist's with a picture in it.
		others, err := p.elsewhere(ctx, artist)
		if err != nil {
			return false, err
		}
		if settled, changed, err = p.take(ctx, artist, role, slot, from, ofRole(others)); settled || err != nil {
			return changed, err
		}
	}
	return p.s.cat.ClearArtistFolderArt(ctx, artist, role)
}

// take gives a role the first of offers that reads as a picture. settled says the role holds
// what it should, changed or not, from being the file its picture came from.
func (p *artistArtPass) take(ctx context.Context, artist int64, role model.ArtRole, slot model.ArtistArtSlot, from string, offers []artistOffer) (settled, changed bool, err error) {
	for _, o := range offers {
		info, err := p.s.stat(o.path)
		if err != nil {
			continue
		}
		file := model.ArtistFolderFile{LibraryID: p.lib.ID, RelPath: pathx.RelUnder(p.root, o.path), Size: info.Size(), MTimeNS: info.ModTime().UnixNano()}
		if slot.From != nil && file == *slot.From {
			return true, false, nil
		}
		img := p.s.readPicture(o.path, info)
		if img != nil {
			changed, err := p.s.cat.SetArtistFolderArt(ctx, model.ArtistFolderArtInput{ArtistID: artist, Role: role, File: file, Image: img})
			return true, changed, err
		}
		if o.path == from {
			return true, false, nil // a picture caught as it is written over
		}
	}
	return false, false, nil
}

// elsewhere reads the pictures of every folder of an artist's in the library.
func (p *artistArtPass) elsewhere(ctx context.Context, artist int64) ([]artistOffer, error) {
	dirs, err := p.s.cat.ArtistFolders(ctx, p.lib.ID, artist)
	if err != nil {
		return nil, err
	}
	met := newArtistPictures()
	met.lookAbove(p.root, dirs)
	offers, err := p.offers(ctx, met)
	return offers[artist], err
}

// standsElsewhere reports whether another library's folder that gave an artist a picture
// still has music of its own under it.
func (p *artistArtPass) standsElsewhere(ctx context.Context, from *model.ArtistFolderFile) (bool, error) {
	if p.roots == nil {
		libs, err := p.s.cat.Libraries(ctx)
		if err != nil {
			return false, err
		}
		p.roots = map[int64]string{}
		for _, l := range libs {
			p.roots[l.ID] = string(l.Root)
		}
	}
	root := p.roots[from.LibraryID]
	own, err := p.ownerIn(ctx, from.LibraryID, root, filepath.Dir(filepath.Join(root, from.RelPath)))
	if err != nil {
		return false, err
	}
	return !own.Copies, nil
}

// absent reports whether the file at path is known not to be there.
func (p *artistArtPass) absent(path string) bool {
	if slices.Contains(p.met.found[filepath.Dir(path)], filepath.Base(path)) {
		return false
	}
	_, err := os.Lstat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// standing judges the file an artist's picture came from: whether it still gives the picture,
// and if not whether the picture is to go. A file that is not there is gone when its folder
// lists without it. A folder gone with it may be on a drive that is, and one with no music
// left under it was the artist's when it had some, so the picture of either only gives way
// to another. One in a folder that is by now another artist's, or nobody's, goes.
func (p *artistArtPass) standing(ctx context.Context, artist int64, path string) (stands, gone bool, err error) {
	dir := filepath.Dir(path)
	if p.absent(path) {
		_, lerr := os.ReadDir(dir)
		return false, lerr == nil, nil
	}
	own, err := p.owner(ctx, dir)
	if err != nil || own.Empty {
		return false, false, err
	}
	mine := own.ArtistID == artist
	if mine {
		pic, _ := model.ArtistPictureOf(filepath.Base(path))
		if mine, err = p.gives(ctx, own, dir, pic); err != nil {
			return false, false, err
		}
	}
	return mine, !mine, nil
}

// readPicture reads the picture at path, nil for one that is none or will not read.
func (s *Scanner) readPicture(path string, info fs.FileInfo) *model.ArtImage {
	data, err := readPictureFile(path, info)
	if err != nil {
		notePicture(s.log, path, err)
		return nil
	}
	img := &model.ArtImage{Data: data, Attribution: model.Attribution{Source: model.SourceSidecar}}
	if recognized, _ := finalizeArt(img); !recognized {
		s.log.Debug("a picture in an artist's folder does not decode", "path", path)
		return nil
	}
	return img
}

// SettleArtistArt settles the pictures in the folders above files just cataloged one by one,
// as an import does once they have all landed, and returns how many of the artists' roles
// moved. A failure is logged: the next scan settles them.
func (s *Scanner) SettleArtistArt(ctx context.Context, lib *model.Library, paths []string) int {
	root := string(lib.Root)
	met := newArtistPictures()
	dirs := make([]string, len(paths))
	for i, path := range paths {
		met.song(root, path)
		dirs[i] = filepath.Dir(path)
	}
	moved, _ := s.settleArtistArt(ctx, lib, artistLook{met: met, dirs: met.lookAbove(root, dirs)})
	return moved
}
