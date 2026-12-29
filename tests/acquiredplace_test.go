package tests

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/scan"
	"github.com/colespringer/waxbin/waxerr"
)

const operaID = "6defd963-fe91-4550-b18e-82c685603c2b"

// The ways an album holds its release: in its files' tags, in the catalog alone as a match
// leaves it, or not at all.
const (
	idTagged = iota
	idMatched
	idNone
)

// operaLibrary is a managed library holding two songs of an album, filed as its layout files
// them.
func operaLibrary(t *testing.T, ctx context.Context, id int) (lib *waxbin.Library, root string, album model.PID) {
	t.Helper()
	root = t.TempDir()
	lib = openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	for i, title := range []string{"Death on Two Legs", "Lazing on a Sunday Afternoon"} {
		s := testaudio.MP3Spec{Title: title, Artist: "Queen", AlbumArtist: "Queen", Album: "A Night at the Opera", Year: 1975, Track: i + 1,
			Audio: testaudio.AudioWithSeed(byte(100 + i))}
		if id == idTagged {
			s.TXXX = []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: operaID}}
		}
		writeFile(t, filepath.Join(root, "Queen", "A Night at the Opera (1975)", "0"+string(rune('1'+i))+" - "+title+".mp3"), testaudio.BuildMP3FromSpec(s))
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatal(err)
	}
	album = onlyAlbumPID(t, ctx, lib)
	if id == idMatched {
		setAlbumID(t, ctx, lib, album, operaID, false)
	}
	return lib, root, album
}

// stageSpec writes a staged download and returns it.
func stageSpec(t *testing.T, name string, s testaudio.MP3Spec) waxbin.AcquiredFile {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	writeFile(t, path, testaudio.BuildMP3FromSpec(s))
	return waxbin.AcquiredFile{Path: path}
}

func importOne(t *testing.T, ctx context.Context, lib *waxbin.Library, f waxbin.AcquiredFile) (waxbin.AcquiredFileResult, inbox.FileOutcome) {
	t.Helper()
	res, err := lib.ImportAcquiredUnit(ctx, []waxbin.AcquiredFile{f}, model.KindTrack, waxbin.AcquiredMeta{})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := lib.ApplyImport(ctx, res.Plan)
	if err != nil || rep.Imported != 1 {
		t.Fatalf("import = %+v (err %v), want one file in", rep, err)
	}
	return res.Files[0], rep.Files[0]
}

func rescanAll(t *testing.T, ctx context.Context, lib *waxbin.Library) {
	t.Helper()
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
		t.Fatal(err)
	}
}

// TestADownloadLandsBesideItsAlbum: a video from the channel "Queen Official", approved to a
// release the library holds, lands in that album's folder under the match's name, whichever
// way the album holds the release and whatever year and spelling the match gives. Its item
// stays what was delivered, through a forced rescan too, and once the host has written the
// album's own title, artist and year an organize finds the file in place.
func TestADownloadLandsBesideItsAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const delivered = "Queen – Bohemian Rhapsody (Official Video)"
	for _, id := range []int{idTagged, idMatched} {
		lib, root, album := operaLibrary(t, ctx, id)
		for i, byPID := range []bool{false, true} {
			f := stageSpec(t, delivered+".mp3", testaudio.MP3Spec{Artist: "Queen Official", Year: 2011, Audio: testaudio.AudioWithSeed(byte(110 + i))})
			f.Place = &waxbin.AcquiredPlace{Artists: []string{"Queen"}, AlbumArtists: []string{"QUEEN"}, Album: "A Night At The Opera (2011 Remaster)",
				Title: "Bohemian Rhapsody", TrackNo: 11 + i, Year: 2011}
			if byPID {
				f.Place.AlbumPID = album
			} else {
				f.Place.ReleaseID = operaID
			}
			planned, out := importOne(t, ctx, lib, f)
			if planned.AlbumPID != album || planned.AlbumTitle != "A Night at the Opera" || planned.AlbumArtist != "Queen" || planned.AlbumYear != 1975 {
				t.Errorf("plan = %+v, want album %s as the library files it", planned, album)
			}
			want := filepath.Join(root, "Queen", "A Night at the Opera (1975)", "1"+string(rune('1'+i))+" - Bohemian Rhapsody.mp3")
			if out.Path != want {
				t.Fatalf("landed at %s, want %s", out.Path, want)
			}
			if out.Src != f.Path || out.FilePID != fileAt(t, lib, want) || out.EssenceHash == "" {
				t.Errorf("outcome = %+v, want it to name the staged file, its row and its audio", out)
			}
			for _, when := range []string{"landed", "read again"} {
				v, err := lib.Get(ctx, out.ItemPID)
				if err != nil || v.Title != delivered || v.Artist != "Queen Official" || v.TrackNo != 0 || v.Album != "" || v.Year != 2011 {
					t.Errorf("%s: item = %q by %q on %q, track %d (err %v), want it as delivered", when, v.Title, v.Artist, v.Album, v.TrackNo, err)
				}
				rescanAll(t, ctx, lib)
			}
			if err := lib.EditFields(ctx, out.ItemPID, map[string]string{"title": "Bohemian Rhapsody", "artist": "Queen", "album": planned.AlbumTitle,
				"album_artist": planned.AlbumArtist, "year": "1975", "track_no": "1" + string(rune('1'+i))}, waxbin.EditOptions{WriteBack: true}); err != nil {
				t.Fatal(err)
			}
			if v, err := lib.Get(ctx, out.ItemPID); err != nil || v.AlbumPID != album {
				t.Errorf("once written the song is on %s (err %v), want %s", v.AlbumPID, err, album)
			}
			if moves := organizeMoves(t, ctx, lib); len(moves) != 0 {
				t.Errorf("an organize would move %v, want everything in place", moves)
			}
		}
		verifyClean(t, ctx, lib)
	}
}

// TestADownloadKeptAsItIsGetsItsAlbum: a video kept with no match lands under the album its host
// gives it, not under none.
func TestADownloadKeptAsItIsGetsItsAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	f := stageSpec(t, "Live Set.mp3", testaudio.MP3Spec{Title: "Live Set", Artist: "Someone"})
	f.Place = &waxbin.AcquiredPlace{Album: "Live Set - Single"}
	planned, out := importOne(t, ctx, lib, f)
	if want := filepath.Join(root, "Someone", "Live Set - Single", "Live Set.mp3"); out.Path != want || planned.AlbumPID != "" {
		t.Errorf("landed at %s on album %q, want %s on none", out.Path, planned.AlbumPID, want)
	}
	if v, err := lib.Get(ctx, out.ItemPID); err != nil || v.Album != "" {
		t.Errorf("item = %+v (err %v), want no album until its host writes one", v, err)
	}
}

// TestAnUploadedAlbumOfGuestsLandsWhole: an upload whose tracks credit different artists, state no
// album artist and lie in folders of their own is one album in one folder by the names of its
// match, held whole when one track of it cannot land, and its cover is that album's.
func TestAnUploadedAlbumOfGuestsLandsWhole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stage := func() []waxbin.AcquiredFile {
		var files []waxbin.AcquiredFile
		for i, artist := range []string{"A", "A feat. B", "C"} {
			f := stageSpec(t, "track.mp3", testaudio.MP3Spec{Title: "Song " + artist, Artist: artist, Album: []string{"Record", "Record (Deluxe)", ""}[i], Track: i + 1,
				Year: []int{2001, 2001, 2019}[i], Audio: testaudio.AudioWithSeed(byte(120 + i))})
			f.Place = &waxbin.AcquiredPlace{AlbumArtists: []string{"A"}, Album: "Record", ReleaseID: operaID}
			files = append(files, f)
		}
		return files
	}
	for _, taken := range []bool{false, true} {
		root := t.TempDir()
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
		if taken {
			writeFile(t, filepath.Join(root, "A", "Record (2001)", "02 - Song A feat. B.mp3"), []byte("in the way"))
		}
		res, err := lib.ImportAcquiredUnit(ctx, stage(), model.KindTrack, waxbin.AcquiredMeta{HoldUnits: true})
		if err != nil {
			t.Fatal(err)
		}
		rep, err := lib.ApplyImport(ctx, res.Plan)
		if err != nil {
			t.Fatal(err)
		}
		if taken {
			if rep.Imported != 0 || res.Files[1].Code != inbox.HoldExists || res.Files[0].Code != inbox.HoldAlbum || res.Files[2].Code != inbox.HoldAlbum {
				t.Errorf("files = %+v, want the whole album held for the track whose place is taken", res.Files)
			}
			continue
		}
		dirs := map[string]bool{}
		for _, f := range rep.Files {
			dirs[filepath.Dir(f.Path)] = true
		}
		if want := filepath.Join(root, "A", "Record (2001)"); rep.Imported != 3 || len(dirs) != 1 || !dirs[want] {
			t.Errorf("landed in %v (%+v), want all three in %s", dirs, rep, want)
		}
	}
}

// TestATakenPlaceNamesTheAlbumToo: a download whose place is taken is held with what stands there
// and the album it would have joined, in the plan and as it is applied, and AcquiredUnitFront
// names that album from the same names.
func TestATakenPlaceNamesTheAlbumToo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root, album := operaLibrary(t, ctx, idTagged)
	f := stageSpec(t, "video.mp3", testaudio.MP3Spec{Title: "Video", Artist: "Queen Official", Audio: testaudio.AudioWithSeed(130)})
	f.Place = &waxbin.AcquiredPlace{ReleaseID: operaID, Artists: []string{"Queen"}, Title: "Death on Two Legs", TrackNo: 1}
	front, err := lib.AcquiredUnitFront(ctx, []waxbin.AcquiredFile{f}, model.KindTrack, waxbin.AcquiredMeta{})
	if err != nil || front.AlbumPID != album {
		t.Errorf("front = %+v (err %v), want album %s", front, err, album)
	}
	res, err := lib.ImportAcquired(ctx, f, model.KindTrack, waxbin.AcquiredMeta{})
	if err != nil {
		t.Fatal(err)
	}
	a := res.Plan.Actions[0]
	occupied := filepath.Join(root, "Queen", "A Night at the Opera (1975)", "01 - Death on Two Legs.mp3")
	if a.Code != inbox.HoldExists || a.Occupant == nil || a.Occupant.Path != occupied || a.Occupant.FilePID == "" || a.AlbumPID != album || res.AlbumPID != album {
		t.Errorf("plan = %+v (occupant %+v), want it held for %s on album %s", a, a.Occupant, occupied, album)
	}
	f.Place.Title, f.Place.TrackNo = "Seaside Rendezvous", 7
	if res, err = lib.ImportAcquired(ctx, f, model.KindTrack, waxbin.AcquiredMeta{}); err != nil || res.Plan.Importable() != 1 {
		t.Fatalf("plan = %+v (err %v), want it importable", res, err)
	}
	writeFile(t, res.Plan.Actions[0].Dst, []byte("arrived since"))
	rep, err := lib.ApplyImport(ctx, res.Plan)
	if err != nil || len(rep.Holds) != 1 || rep.Holds[0].Code != inbox.HoldExists || rep.Holds[0].AlbumPID != album || rep.Holds[0].Occupant == nil {
		t.Errorf("apply = %+v (err %v), want the file held for what arrived, on album %s", rep, err, album)
	}
}

// TestPlacingNamesAreChecked: names go to a track alone, and one that says nothing usable or an
// album elsewhere is refused before anything is planned.
func TestPlacingNamesAreChecked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, _, items, _ := twoLibraries(t)
	other, err := lib.Get(ctx, items[0])
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		kind  model.Kind
		place waxbin.AcquiredPlace
		code  waxerr.Code
	}{
		"a book":                      {model.KindBook, waxbin.AcquiredPlace{Album: "X"}, waxerr.CodeInvalid},
		"an episode":                  {model.KindEpisode, waxbin.AcquiredPlace{Album: "X"}, waxerr.CodeInvalid},
		"no release id":               {model.KindTrack, waxbin.AcquiredPlace{ReleaseID: "nonsense"}, waxerr.CodeInvalid},
		"a negative track":            {model.KindTrack, waxbin.AcquiredPlace{TrackNo: -1}, waxerr.CodeInvalid},
		"an unknown album":            {model.KindTrack, waxbin.AcquiredPlace{AlbumPID: "01NOSUCHALBUM"}, waxerr.CodeNotFound},
		"an album of another library": {model.KindTrack, waxbin.AcquiredPlace{AlbumPID: other.AlbumPID}, waxerr.CodeInvalid},
	} {
		f := stageSpec(t, "x.mp3", testaudio.MP3Spec{Title: "X", Artist: "Y", Audio: testaudio.AudioWithSeed(150)})
		f.Place = &c.place
		if _, err := lib.ImportAcquired(ctx, f, c.kind, waxbin.AcquiredMeta{}); !waxerr.Is(err, c.code) {
			t.Errorf("%s: err = %v, want %v", name, err, c.code)
		}
	}
}

// TestAFileRenamedByHandTakesItsNewName: the name WaxBin gave a file says nothing of its song, but
// one somebody gives it by hand does.
func TestAFileRenamedByHandTakesItsNewName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	f := stageSpec(t, "CD2/07 Delivered.mp3", testaudio.MP3Spec{Artist: "Someone"})
	f.Place = &waxbin.AcquiredPlace{Title: "Placed", TrackNo: 3, DiscNo: 1, Album: "Record"}
	_, out := importOne(t, ctx, lib, f)
	check := func(when, title string, disc, track int) {
		t.Helper()
		if v, err := lib.Get(ctx, out.ItemPID); err != nil || v.Title != title || v.DiscNo != disc || v.TrackNo != track {
			t.Errorf("%s: %q disc %d track %d (err %v), want %q disc %d track %d", when, v.Title, v.DiscNo, v.TrackNo, err, title, disc, track)
		}
	}
	if filepath.Base(out.Path) != "1-03 - Placed.mp3" {
		t.Fatalf("landed at %s, want the names it was placed by", out.Path)
	}
	check("landed", "Delivered", 2, 7)
	rescanAll(t, ctx, lib)
	check("read again", "Delivered", 2, 7)
	if err := os.Rename(out.Path, filepath.Join(filepath.Dir(out.Path), "05 - By Hand.mp3")); err != nil {
		t.Fatal(err)
	}
	rescanAll(t, ctx, lib)
	check("renamed by hand", "By Hand", 0, 5)
	rescanAll(t, ctx, lib)
	check("and read again", "By Hand", 0, 5)
}

// TestATaggedDownloadJoinsTheAlbumItsScanFinds: with no names of a host's, a download that names
// the release of an album the library holds by a match, dated by its reissue, is planned onto
// that album and into its folder, where the scan files it.
func TestATaggedDownloadJoinsTheAlbumItsScanFinds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root, album := operaLibrary(t, ctx, idMatched)
	planned, out := importOne(t, ctx, lib, stageSpec(t, "x.mp3", testaudio.MP3Spec{Title: "'39", Artist: "Queen", AlbumArtist: "Queen", Album: "A Night At The Opera",
		Year: 2011, Track: 5, Audio: testaudio.AudioWithSeed(140), TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: operaID}}}))
	v, err := lib.Get(ctx, out.ItemPID)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "Queen", "A Night at the Opera (1975)", "05 - '39.mp3"); out.Path != want || planned.AlbumPID != album || v.AlbumPID != album {
		t.Errorf("planned on %s, filed on %s at %s; want %s at %s", planned.AlbumPID, v.AlbumPID, out.Path, album, want)
	}
	if out.Verdict != scan.VerdictCreated {
		t.Errorf("verdict = %s, want a new item", out.Verdict)
	}
}

// TestADownloadStaysWithAnAlbumNotMovedYet: an album given another year in the catalog alone still
// lies in its old folder, which is all that ties a file of its names to it. The file goes
// there rather than into the folder an organize has yet to make.
func TestADownloadStaysWithAnAlbumNotMovedYet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root, album := operaLibrary(t, ctx, idNone)
	for _, title := range []string{"Death on Two Legs", "Lazing on a Sunday Afternoon"} {
		if err := lib.EditField(ctx, itemPIDByTitle(t, ctx, lib, title), "year", "1976", waxbin.EditOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	planned, out := importOne(t, ctx, lib, stageSpec(t, "x.mp3", testaudio.MP3Spec{Title: "'39", Artist: "Queen", AlbumArtist: "Queen", Album: "A Night at the Opera",
		Year: 1975, Track: 5, Audio: testaudio.AudioWithSeed(141)}))
	v, err := lib.Get(ctx, out.ItemPID)
	if err != nil || planned.AlbumPID != album || planned.AlbumYear != 1976 || v.AlbumPID != album || filepath.Dir(out.Path) != filepath.Join(root, "Queen", "A Night at the Opera (1975)") {
		t.Errorf("planned on %s of %d, filed on %s at %s (err %v); want %s in its folder", planned.AlbumPID, planned.AlbumYear, v.AlbumPID, out.Path, err, album)
	}
}

// TestFilesOfOneAlbumLieAnywhere: a host keeps the files of an upload wherever it likes, so they
// share a year and a title by what they name, while two albums of one title keep their own.
func TestFilesOfOneAlbumLieAnywhere(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	var files []waxbin.AcquiredFile
	for i, s := range []testaudio.MP3Spec{{Artist: "Queen", Year: 1981}, {Artist: "Queen feat. Bowie", Year: 1981}, {Artist: "Queen", Year: 2011},
		{Artist: "ABBA", Year: 1992}, {Artist: "ABBA", Year: 1992}} {
		s.Title, s.Album, s.Track, s.Audio = "Song "+string(rune('1'+i)), "Greatest Hits", i+1, testaudio.AudioWithSeed(byte(160+i))
		files = append(files, stageSpec(t, "track.mp3", s))
	}
	res, err := lib.ImportAcquiredUnit(ctx, files, model.KindTrack, waxbin.AcquiredMeta{})
	if err != nil {
		t.Fatal(err)
	}
	for i, a := range res.Plan.Actions {
		want := filepath.Join(root, "Queen", "Greatest Hits (1981)")
		if i > 2 {
			want = filepath.Join(root, "ABBA", "Greatest Hits (1992)")
		}
		if filepath.Dir(a.Dst) != want {
			t.Errorf("file %d goes to %s, want %s", i+1, filepath.Dir(a.Dst), want)
		}
	}
}

// TestAnAlbumGivenByItsIdIsHeldWhole: files placed on one release or one album land together or not
// at all, whatever album their own tags name.
func TestAnAlbumGivenByItsIdIsHeldWhole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, _, album := operaLibrary(t, ctx, idTagged)
	for name, place := range map[string]waxbin.AcquiredPlace{"the release": {ReleaseID: operaID}, "the album": {AlbumPID: album}} {
		var files []waxbin.AcquiredFile
		for i, own := range []string{"Uploads", "Queen Videos"} {
			f := stageSpec(t, "track.mp3", testaudio.MP3Spec{Title: "Song", Artist: "Queen", Album: own, Audio: testaudio.AudioWithSeed(byte(170 + i))})
			p := place
			p.Title, p.TrackNo = []string{"Death on Two Legs", "Seaside Rendezvous"}[i], []int{1, 7}[i]
			f.Place = &p
			files = append(files, f)
		}
		res, err := lib.ImportAcquiredUnit(ctx, files, model.KindTrack, waxbin.AcquiredMeta{HoldUnits: true})
		if err != nil || res.Files[0].Code != inbox.HoldExists || res.Files[1].Code != inbox.HoldAlbum {
			t.Errorf("%s: files = %+v (err %v), want the second held with the first", name, res.Files, err)
		}
	}
}

// TestAHostsNamesFindAnIdentifiedAlbum: an album whose files name its release answers to no names in
// a scan, but it does to an edit of a song beside it, which is what a host does with the names it
// placed the file by. So they find it for the plan too.
func TestAHostsNamesFindAnIdentifiedAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root, album := operaLibrary(t, ctx, idTagged)
	f := stageSpec(t, "v.mp3", testaudio.MP3Spec{Title: "Video", Artist: "Queen Official", Audio: testaudio.AudioWithSeed(110)})
	f.Place = &waxbin.AcquiredPlace{Artists: []string{"Queen"}, AlbumArtists: []string{"Queen"}, Album: "A Night At The Opera", Title: "Bohemian Rhapsody", TrackNo: 11, Year: 1975}
	planned, out := importOne(t, ctx, lib, f)
	if want := filepath.Join(root, "Queen", "A Night at the Opera (1975)", "11 - Bohemian Rhapsody.mp3"); planned.AlbumPID != album || planned.AlbumTitle != "A Night at the Opera" || out.Path != want {
		t.Errorf("planned on %q (%q) at %s, want %s at %s", planned.AlbumPID, planned.AlbumTitle, out.Path, album, want)
	}
	if err := lib.EditFields(ctx, out.ItemPID, map[string]string{"title": "Bohemian Rhapsody", "artist": "Queen", "album": planned.AlbumTitle, "album_artist": "Queen",
		"year": "1975", "track_no": "11"}, waxbin.EditOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	if v, err := lib.Get(ctx, out.ItemPID); err != nil || v.AlbumPID != album {
		t.Errorf("once written the song is on %s (err %v), want %s", v.AlbumPID, err, album)
	}
	if moves := organizeMoves(t, ctx, lib); len(moves) != 0 {
		t.Errorf("an organize would move %v", moves)
	}
}

// TestAnImportLandsWhereAnOrganizeLeavesIt: a file no host names is filed by its own album artist, or
// its first artist where it states none, whatever the album its release id leads to is filed
// under, since that is where an organize wants it.
func TestAnImportLandsWhereAnOrganizeLeavesIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id := []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: operaID}}
	for _, albumArtist := range []string{"Queen", ""} {
		root := t.TempDir()
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
		for i := range 2 {
			importOne(t, ctx, lib, stageSpec(t, "x.mp3", testaudio.MP3Spec{Title: "Song " + string(rune('A'+i)), Artist: "Artist " + string(rune('A'+i)), AlbumArtist: "Various Artists",
				Album: "Now 47", Year: 2000, Track: i + 1, Compilation: true, TXXX: id, Audio: testaudio.AudioWithSeed(byte(180 + i))}))
		}
		planned, _ := importOne(t, ctx, lib, stageSpec(t, "x.mp3", testaudio.MP3Spec{Title: "One Vision", Artist: "Queen", AlbumArtist: albumArtist, Album: "Now 47", Year: 1985, Track: 3,
			TXXX: id, Audio: testaudio.AudioWithSeed(190)}))
		if planned.AlbumPID == "" || planned.AlbumYear != 2000 {
			t.Errorf("album artist %q: planned on %+v, want the compilation", albumArtist, planned)
		}
		if moves := organizeMoves(t, ctx, lib); len(moves) != 0 {
			t.Errorf("album artist %q: an organize would move %v", albumArtist, moves)
		}
	}
}

// TestTwoAlbumsOfOneNameKeepTheirYears: an upload of two self-titled albums is two albums however the
// host keeps the files, since a disc has one song at each number. A song dated by a reissue
// lands with the album that has its number free.
func TestTwoAlbumsOfOneNameKeepTheirYears(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, apart := range []bool{true, false} {
		root, staging := t.TempDir(), t.TempDir()
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
		var files []waxbin.AcquiredFile
		want := map[string]string{}
		add := func(folder, title string, track, tagged, album int) {
			p := filepath.Join(staging, folder, title+".mp3")
			if !apart {
				p = filepath.Join(staging, title+".mp3")
			}
			writeFile(t, p, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: title, Artist: "Weezer", Album: "Weezer", Track: track, Year: tagged, Audio: testaudio.AudioWithSeed(byte(200 + len(files)))}))
			files = append(files, waxbin.AcquiredFile{Path: p})
			want[p] = filepath.Join(root, "Weezer", "Weezer ("+strconv.Itoa(album)+")")
		}
		add("Blue", "My Name Is Jonas", 1, 1994, 1994)
		add("Blue", "No One Else", 2, 1994, 1994)
		add("Blue", "The World Has Turned", 3, 2016, 1994)
		add("Green", "Don't Let Go", 1, 2001, 2001)
		add("Green", "Photograph", 2, 2001, 2001)
		add("Green", "Hash Pipe", 3, 2001, 2001)
		res, err := lib.ImportAcquiredUnit(ctx, files, model.KindTrack, waxbin.AcquiredMeta{})
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range res.Plan.Actions {
			if filepath.Dir(a.Dst) != want[a.Src] {
				t.Errorf("apart %v: %s goes to %s, want %s", apart, filepath.Base(a.Src), filepath.Dir(a.Dst), want[a.Src])
			}
		}
	}
}

// TestAnAlbumOfSeveralAlbumArtistsIsFiledByItsFirst: a song placed on an album whose files list two
// album artists lands in the folder an organize gives those, and the plan names both. Written as
// the plan names them, or as the first alone, the song is on the album.
func TestAnAlbumOfSeveralAlbumArtistsIsFiledByItsFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, all := range []bool{true, false} {
		root := t.TempDir()
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
		for i, title := range []string{"No Church in the Wild", "Lift Off"} {
			p := filepath.Join(root, "Jay-Z", "Watch the Throne (2011)", "0"+strconv.Itoa(i+1)+" - "+title+".mp3")
			writeFile(t, p, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: title, Artist: "Jay-Z", Album: "Watch the Throne", Year: 2011, Track: i + 1, Audio: testaudio.AudioWithSeed(byte(210 + i))}))
			tagFile(t, ctx, p, [][]string{{"ALBUMARTIST", "Jay-Z", "Kanye West"}})
		}
		scanLib(t, ctx, lib)
		if moves := organizeMoves(t, ctx, lib); len(moves) != 0 {
			t.Fatalf("the album is not where an organize has it: %v", moves)
		}
		album := onlyAlbumPID(t, ctx, lib)
		f := stageSpec(t, "v.mp3", testaudio.MP3Spec{Title: "Video", Artist: "Channel", Audio: testaudio.AudioWithSeed(220)})
		f.Place = &waxbin.AcquiredPlace{AlbumPID: album, Title: "Otis", TrackNo: 4}
		planned, out := importOne(t, ctx, lib, f)
		if want := filepath.Join(root, "Jay-Z", "Watch the Throne (2011)", "04 - Otis.mp3"); out.Path != want || planned.AlbumArtist != "Jay-Z" ||
			!slices.Equal(planned.AlbumArtists, []string{"Jay-Z", "Kanye West"}) {
			t.Errorf("landed at %s under %q (%q), want %s", out.Path, planned.AlbumArtist, planned.AlbumArtists, want)
		}
		names := map[string]string{"title": "Otis", "artist": "Jay-Z", "album": planned.AlbumTitle, "album_artist": planned.AlbumArtist, "year": "2011", "track_no": "4"}
		if err := lib.EditFields(ctx, out.ItemPID, names, waxbin.EditOptions{WriteBack: true}); err != nil {
			t.Fatal(err)
		}
		if all {
			if _, _, err := lib.SetCredits(ctx, out.ItemPID, model.RoleAlbumArtist, planned.AlbumArtists, waxbin.CreditEditOptions{WriteBack: true}); err != nil {
				t.Fatal(err)
			}
		}
		if v, err := lib.Get(ctx, out.ItemPID); err != nil || v.AlbumPID != album {
			t.Errorf("all %v: once written the song is on %s (err %v), want %s", all, v.AlbumPID, err, album)
		}
		if moves := organizeMoves(t, ctx, lib); len(moves) != 0 {
			t.Errorf("all %v: an organize would move %v", all, moves)
		}
	}
}

// TestASongLandsInTheFolderItsAlbumIsIn: an album nobody has organized lies in a folder of its own
// name. A download placed on it, by its pid or the release a match gave it, goes there, and the
// names the plan gives put it on the album.
func TestASongLandsInTheFolderItsAlbumIsIn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, byPID := range []bool{true, false} {
		root := t.TempDir()
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
		folder := filepath.Join(root, "Queen - Opera [FLAC]")
		for i, title := range []string{"Death on Two Legs", "Lazing"} {
			writeFile(t, filepath.Join(folder, "CD1", strconv.Itoa(i+1)+".mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: title, Artist: "Queen", AlbumArtist: "Queen",
				Album: "A Night at the Opera", Year: 1975, Track: i + 1, Audio: testaudio.AudioWithSeed(byte(100 + i))}))
		}
		scanLib(t, ctx, lib)
		album := onlyAlbumPID(t, ctx, lib)
		f := stageSpec(t, "v.mp3", testaudio.MP3Spec{Title: "Video", Artist: "Queen Official", Audio: testaudio.AudioWithSeed(110)})
		f.Place = &waxbin.AcquiredPlace{AlbumPID: album, Title: "Bohemian Rhapsody", TrackNo: 11}
		if !byPID {
			setAlbumID(t, ctx, lib, album, operaID, false)
			f.Place.AlbumPID, f.Place.ReleaseID = "", operaID
		}
		planned, out := importOne(t, ctx, lib, f)
		if want := filepath.Join(folder, "11 - Bohemian Rhapsody.mp3"); planned.AlbumPID != album || out.Path != want {
			t.Errorf("by pid %v: landed at %s on %s, want %s on %s", byPID, out.Path, planned.AlbumPID, want, album)
		}
		if err := lib.EditFields(ctx, out.ItemPID, map[string]string{"title": "Bohemian Rhapsody", "artist": "Queen", "album": planned.AlbumTitle, "album_artist": planned.AlbumArtist,
			"year": strconv.Itoa(planned.AlbumYear), "track_no": "11"}, waxbin.EditOptions{WriteBack: true}); err != nil {
			t.Fatal(err)
		}
		if v, err := lib.Get(ctx, out.ItemPID); err != nil || v.AlbumPID != album {
			t.Errorf("by pid %v: once written the song is on %s (err %v), want %s", byPID, v.AlbumPID, err, album)
		}
	}
}

// TestAnImportKeepsTheKindSomebodyPinned: a recording somebody made a book, deleted and downloaded
// again, is planned as the book the scan makes of it, on a book's path, and the plan names it.
func TestAnImportKeepsTheKindSomebodyPinned(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, staging := t.TempDir(), t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	s := testaudio.MP3Spec{Title: "Hour of the Dragon", Artist: "Robert E. Howard", Album: "Hour of the Dragon", Audio: testaudio.AudioWithSeed(1)}
	writeFile(t, filepath.Join(root, "a.mp3"), testaudio.BuildMP3FromSpec(s))
	scanLib(t, ctx, lib)
	item := itemPIDByTitle(t, ctx, lib, "Hour of the Dragon")
	if _, err := lib.SetItemKind(ctx, []model.PID{item}, model.KindBook, waxbin.KindOptions{}); err != nil {
		t.Fatal(err)
	}
	trashOne(t, ctx, lib, item, model.DeletePermanent)
	writeFile(t, filepath.Join(staging, "Upload", "a.mp3"), testaudio.BuildMP3FromSpec(s))
	plan, err := lib.PlanImport(ctx, waxbin.ImportRequest{Source: staging})
	if err != nil || len(plan.Actions) != 1 {
		t.Fatalf("plan = %+v (err %v)", plan, err)
	}
	if a := plan.Actions[0]; a.Kind != model.KindBook || a.Restores != item {
		t.Errorf("planned as a %s at %s restoring %q, want the book %s", a.Kind, a.RelDst, a.Restores, item)
	}
	rep, err := lib.ApplyImport(ctx, plan)
	if err != nil || rep.Imported != 1 || rep.Files[0].ItemPID != item {
		t.Fatalf("import = %+v (err %v), want %s back", rep, err, item)
	}
	if v, err := lib.Get(ctx, item); err != nil || v.Kind != model.KindBook {
		t.Errorf("item = %+v (err %v), want it a book", v, err)
	}
	if moves := organizeMoves(t, ctx, lib); len(moves) != 0 {
		t.Errorf("an organize would move %v", moves)
	}
}

// TestAPinnedTrackJoinsNoBook: a song somebody pinned as a track, deleted and staged again among the
// parts of a book its ALBUM names, is planned as the track the scan leaves it.
func TestAPinnedTrackJoinsNoBook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, staging := t.TempDir(), t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	theme := testaudio.MP3Spec{Title: "Main Theme", Artist: "Toto", Album: "Dune", Audio: testaudio.AudioWithSeed(1)}
	writeFile(t, filepath.Join(root, "theme.mp3"), testaudio.BuildMP3FromSpec(theme))
	scanLib(t, ctx, lib)
	item := itemPIDByTitle(t, ctx, lib, "Main Theme")
	if _, err := lib.SetItemKind(ctx, []model.PID{item}, model.KindTrack, waxbin.KindOptions{}); err != nil {
		t.Fatal(err)
	}
	trashOne(t, ctx, lib, item, model.DeletePermanent)
	writeFile(t, filepath.Join(staging, "Dune", "theme.mp3"), testaudio.BuildMP3FromSpec(theme))
	for i := 1; i <= 2; i++ {
		writeFile(t, filepath.Join(staging, "Dune", strconv.Itoa(i)+".mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Part " + strconv.Itoa(i), Artist: "Frank Herbert",
			Album: "Dune", Track: i, TXXX: []testaudio.TXXXFrame{{Desc: "NARRATOR", Value: "Reader"}}, Audio: testaudio.AudioWithSeed(byte(i + 1))}))
	}
	plan, err := lib.PlanImport(ctx, waxbin.ImportRequest{Source: staging})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range plan.Actions {
		if pinned := filepath.Base(a.Src) == "theme.mp3"; pinned != (a.Kind == model.KindTrack) {
			t.Errorf("%s is planned as a %s at %s", filepath.Base(a.Src), a.Kind, a.RelDst)
		}
	}
	if rep, err := lib.ApplyImport(ctx, plan); err != nil || rep.Imported != 3 {
		t.Fatalf("import = %+v (err %v)", rep, err)
	}
	if v, err := lib.Get(ctx, item); err != nil || v.Kind != model.KindTrack || v.State != model.StatePresent {
		t.Errorf("item = %+v (err %v), want the track back", v, err)
	}
}
