package inbox

import (
	"strings"

	"github.com/colespringer/waxbin/model"
)

// Place is what a host lays an acquired track out by where its tags say otherwise or nothing: a
// download approved to a match, whose names the host writes once the file has landed. An
// empty field is the file's own. It places the file and no more: the file's tags, and the
// item made of them, stay as delivered.
//
// Artists and AlbumArtists are each a list of names, one being a name as a tag states it, a
// guest in it included ("A feat. B"). ReleaseID is a MusicBrainz release id, and AlbumPID an
// album of the library the import goes to, which the file is laid out beside whatever the
// other names say of it. Giving the album, an album artist or either of those sets the
// release and group ids of the file's own tags aside.
//
// A file placed on an album by its release or its pid goes into the folder that album's songs lie
// in, which is the layout's own once they are organized. An album whose every song has been
// deleted has none, and the names lay the file out.
//
// A release id finds the album keyed by it, one that holds it as a match leaves it, and one it
// was folded into by a merge. Where none does, the names find the album in the folder they
// lay the file out in, past one that holds another release.
type Place struct {
	Artists, AlbumArtists []string
	Album, Title          string
	TrackNo, DiscNo, Year int
	Genre, Composer       string
	Compilation           *bool
	ReleaseID             string
	AlbumPID              model.PID
}

// Check returns why a place is none, "" for a good one.
func (p *Place) Check() string {
	switch {
	case p.TrackNo < 0 || p.DiscNo < 0 || p.Year < 0:
		return "a track, disc or year to place a file by is no less than 0"
	case strings.TrimSpace(p.ReleaseID) != "" && !model.IsMBID(strings.TrimSpace(p.ReleaseID)):
		return "not a MusicBrainz release id: " + p.ReleaseID
	}
	return ""
}

// lay puts the names of a place over a track's tags.
func (p *Place) lay(t *model.Tags) {
	text := func(dst *string, v string) bool {
		if v = strings.TrimSpace(v); v != "" {
			*dst = v
		}
		return v != ""
	}
	number := func(dst *int, v int) {
		if v > 0 {
			*dst = v
		}
	}
	names := func(list []string) []string {
		var out []string
		for _, n := range list {
			if n = strings.TrimSpace(n); n != "" {
				out = append(out, n)
			}
		}
		return out
	}
	if list := names(p.Artists); len(list) > 0 {
		t.Artist, t.Artists, t.ArtistSort, t.MBArtistIDs = list[0], list, "", nil
	}
	albumArtists := names(p.AlbumArtists)
	if len(albumArtists) > 0 {
		t.AlbumArtist, t.AlbumArtists, t.AlbumArtistSort, t.MBAlbumArtistIDs = albumArtists[0], albumArtists, "", nil
	}
	album := text(&t.Album, p.Album)
	text(&t.Title, p.Title)
	number(&t.TrackNo, p.TrackNo)
	number(&t.DiscNo, p.DiscNo)
	number(&t.Year, p.Year)
	if text(&t.Genre, p.Genre) {
		t.Genres = nil
	}
	text(&t.Composer, p.Composer)
	if p.Compilation != nil {
		t.Compilation = *p.Compilation
	}
	release := strings.ToLower(strings.TrimSpace(p.ReleaseID))
	if album || len(albumArtists) > 0 || release != "" || p.AlbumPID != "" {
		t.MBReleaseID, t.MBReleaseGroupID = release, ""
	}
}
