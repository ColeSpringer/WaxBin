package tests

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testcatalog"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/port"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
)

// A sequence puts a small library through edits, merges, renames, moves and the work of other
// programs, and checks after each step that the catalog is one a read of the files leaves alone.
// Which album a song is on has several answers (its release id, its group's, its names and
// folder, a fold), and most of what goes wrong between them takes a few steps to show.
//
// TestAlbumSequenceRange makes sequences up, and the weekly fuzz job has it make others each time.
// It prints one that fails as the two literals runSequence takes, to be pinned in
// albumsequence_pinned_test.go.

// seqFile is one MP3 of the library a sequence starts from.
type seqFile struct {
	Folder, Title  string
	Artists        []string
	AlbumArtist    string
	AlbumArtists   []string
	Album          string
	Compilation    bool
	Release, Group string
}

// seqStep is one thing done to the library. Songs are named by title.
//
//	edit           Songs' Field becomes Value, written back
//	resend         Songs[0]'s names are sent back as they are
//	credit         Songs[0]'s role Field becomes Values
//	rename artist  the artist called Field is called Value
//	rename album   Songs[0]'s album is called Value
//	merge artist   the artist called Field goes into the one called Value
//	merge album    Songs[0]'s album goes into Songs[1]'s
//	album id       Songs[0]'s album has the id Release, or none
//	group id       Songs[0]'s release group has the id Group, or none
//	organize       Songs, or everything
//	trash, restore Songs[0]
//	rename folder  Songs[0]'s folder is called Value, by hand
//	retag          Songs have the album title Value from another program
//	tag            Songs have the ids Release and Group from another program, or none
//	put on         Songs[0] is held on Songs[1]'s album, with the album title Value where there is one
//	take off       Songs[0] is taken off the album it is on
type seqStep struct {
	Kind           string
	Songs          []string
	Field, Value   string
	Values         []string
	Release, Group string
}

// seqRun is a sequence under way.
type seqRun struct {
	t       *testing.T
	ctx     context.Context
	root    string
	db      string
	profile string
	lock    bool
	lib     *waxbin.Library
	songs   []string
	pids    map[string]model.PID
	copies  int
}

// runSequence runs steps over a library of files and fails where one leaves a catalog that
// reading the files again changes. profile is what the library is organized by. With lock every
// edit locks what it sets. The files are read again after the last step alone, which is the one a
// sequence is pinned for: each such read costs a copy of the catalog.
func runSequence(t *testing.T, profile string, lock bool, files []seqFile, steps []seqStep) {
	t.Helper()
	r := startSequence(t, profile, lock, files)
	for i, st := range steps {
		if msg := r.step(st, i == len(steps)-1); msg != "" {
			t.Fatalf("step %d, %s: %s", i+1, st.Kind, msg)
		}
	}
	if msg := r.finish(); msg != "" {
		t.Fatal(msg)
	}
}

func startSequence(t *testing.T, profile string, lock bool, files []seqFile) *seqRun {
	t.Helper()
	r := &seqRun{t: t, ctx: context.Background(), root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db"),
		profile: profile, lock: lock, pids: map[string]model.PID{}}
	for i, f := range files {
		path := filepath.Join(r.root, f.Folder, f.Title+".mp3")
		writeFile(t, path, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: f.Title, Artist: f.Artists[0], AlbumArtist: f.AlbumArtist,
			Album: f.Album, Track: i + 1, Compilation: f.Compilation, Audio: testaudio.AudioWithSeed(byte(i + 1))}))
		var edits []meta.TagEdit
		if len(f.Artists) > 1 {
			edits = append(edits, meta.TagEdit{Key: "ARTIST", Values: f.Artists})
		}
		if len(f.AlbumArtists) > 0 {
			edits = append(edits, meta.TagEdit{Key: "ALBUMARTIST", Values: f.AlbumArtists})
		}
		if f.Release != "" || f.Group != "" {
			edits = append(edits, releaseTags(f.Release, f.Group)...)
		}
		if len(edits) > 0 {
			r.write(path, edits...)
		}
		r.songs = append(r.songs, f.Title)
	}
	r.lib = r.open(r.db)
	scanLib(t, r.ctx, r.lib)
	for _, s := range r.songs {
		r.pids[s] = itemPIDByTitle(t, r.ctx, r.lib, s)
	}
	return r
}

func (r *seqRun) open(db string) *waxbin.Library {
	r.t.Helper()
	lib, err := openSeeded(r.t, r.ctx, waxbin.Options{DBPath: db,
		Roots:    []config.Root{{Path: r.root, Mode: model.ModeManaged, Profile: r.profile}},
		Profiles: []config.ProfileDef{{Name: "by-artist", Music: "{artist}/{album}/{title}.{ext}"}}})
	if err != nil {
		r.t.Fatalf("open library: %v", err)
	}
	r.t.Cleanup(func() { _ = lib.Close() })
	return lib
}

// write changes tags of a file as another program would.
func (r *seqRun) write(path string, edits ...meta.TagEdit) {
	r.t.Helper()
	if _, err := meta.NewWriter().Apply(r.ctx, path, edits); err != nil {
		r.t.Fatalf("tag %s: %v", path, err)
	}
}

func releaseTags(release, group string) []meta.TagEdit {
	one := func(v string) []string {
		if v == "" {
			return nil
		}
		return []string{v}
	}
	return []meta.TagEdit{{Key: "MUSICBRAINZ_ALBUMID", Values: one(release)}, {Key: "MUSICBRAINZ_RELEASEGROUPID", Values: one(group)}}
}

// seqSong is a song as the catalog has it. path is empty for one in the trash. filedUnder is the
// artist its album is filed under.
type seqSong struct {
	title, path                string
	artist, album, albumArtist string
	filedUnder                 string
	albumPID, albumTitle       string
	groupPID                   string
	held                       bool
}

func readSongs(t *testing.T, db string) []seqSong {
	t.Helper()
	var out []seqSong
	catalogRows(t, db, `SELECT pi.title, COALESCE((SELECT f.path FROM item_file jf JOIN file f ON f.id = jf.file_id WHERE jf.item_id = pi.id AND jf.role = 'primary'), ''),
			t.artist, t.album, t.album_artist, COALESCE((SELECT name FROM artist WHERE id = t.album_artist_id), ''), COALESCE(al.pid, ''), COALESCE(al.title, ''), COALESCE(rg.pid, ''), t.album_held
		FROM track t JOIN playable_item pi ON pi.id = t.item_id LEFT JOIN album al ON al.id = t.album_id
		LEFT JOIN release_group rg ON rg.id = al.release_group_id ORDER BY pi.title`, func(v []string) {
		out = append(out, seqSong{v[0], v[1], v[2], v[3], v[4], v[5], v[6], v[7], v[8], v[9] == "1"})
	})
	return out
}

func (r *seqRun) song(title string) seqSong {
	r.t.Helper()
	songs := readSongs(r.t, r.db)
	i := slices.IndexFunc(songs, func(s seqSong) bool { return s.title == title })
	if i < 0 {
		r.t.Fatalf("no song %q", title)
	}
	return songs[i]
}

func (r *seqRun) artist(name string) (pid model.PID) {
	r.t.Helper()
	catalogRows(r.t, r.db, "SELECT pid FROM artist WHERE name = ?", func(v []string) { pid = model.PID(v[0]) }, name)
	return pid
}

func (r *seqRun) trashed() bool {
	return slices.ContainsFunc(readSongs(r.t, r.db), func(s seqSong) bool { return s.path == "" })
}

// catalogRows calls fn with each row q returns, read as text.
func catalogRows(t *testing.T, db, q string, fn func([]string), args ...any) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+db+"?mode=ro")
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	defer raw.Close()
	rows, err := raw.Query(q, args...)
	if err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		v, ptr := make([]string, len(cols)), make([]any, len(cols))
		for i := range v {
			ptr[i] = &v[i]
		}
		if err := rows.Scan(ptr...); err != nil {
			t.Fatalf("query %q: %v", q, err)
		}
		fn(v)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
}

// seqState is what a read of the files is to leave alone: every song with the album and artists
// it is on, and the albums and release groups that hold songs, with the folds of those albums.
func seqState(t *testing.T, db string) map[string]string {
	t.Helper()
	const credited = `COALESCE((SELECT GROUP_CONCAT(a.name || ' ' || a.pid, ' + ' ORDER BY c.position) FROM item_contributor c JOIN artist a ON a.id = c.artist_id
		WHERE c.item_id = t.item_id AND c.role = '%s'), '-')`
	const held = `EXISTS(SELECT 1 FROM track t WHERE t.album_id = al.id)`
	out := map[string]string{}
	for _, q := range []string{
		`SELECT 'song ' || pi.title, 'artist ' || t.artist || ', album artist ' || t.album_artist || ', album ' || t.album,
			CASE WHEN t.album_held THEN 'held ' ELSE '' END || 'on ' || COALESCE((SELECT title || ' ' || pid FROM album WHERE id = t.album_id), '-'),
			'by ' || ` + fmt.Sprintf(credited, "artist") + `, 'album by ' || ` + fmt.Sprintf(credited, "album_artist") + `, 'producer ' || ` + fmt.Sprintf(credited, "producer") + `
			FROM track t JOIN playable_item pi ON pi.id = t.item_id`,
		`SELECT 'album ' || al.pid, al.title, 'key ' || al.match_key, 'id ' || COALESCE(al.mbid, '-'), 'group ' || COALESCE((SELECT pid FROM release_group WHERE id = al.release_group_id), '-')
			FROM album al WHERE ` + held,
		`SELECT 'group ' || rg.pid, rg.title, 'key ' || rg.match_key, 'id ' || COALESCE(rg.mbid, '-'), 'by ' || COALESCE((SELECT name || ' ' || pid FROM artist WHERE id = rg.primary_artist_id), '-')
			FROM release_group rg WHERE EXISTS(SELECT 1 FROM album al WHERE al.release_group_id = rg.id AND ` + held + `)`,
		`SELECT CASE WHEN f.named THEN 'song fold ' ELSE 'fold ' END || f.key, 'into ' || f.entity_pid
			FROM entity_fold f JOIN album al ON al.pid = f.entity_pid WHERE f.entity_type = 'album' AND ` + held,
	} {
		catalogRows(t, db, q, func(v []string) {
			out[v[0]] = strings.Join(v[1:], "; ")
		})
	}
	return out
}

// reread is the state a read of the files left, less the folds it wrote for songs where they were. A
// song's names are folded into its album when it is read, unless another album answers to them
// then, so one that stopped answering since leaves that for the song's next read.
func reread(was, now map[string]string) map[string]string {
	for k := range now {
		if _, had := was[k]; !had && strings.HasPrefix(k, "song fold ") {
			delete(now, k)
		}
	}
	return now
}

// seqDiff lists what differs between two states, empty when nothing does.
func seqDiff(was, now map[string]string) string {
	var b strings.Builder
	keys := slices.Collect(maps.Keys(was))
	for k := range now {
		if _, ok := was[k]; !ok {
			keys = append(keys, k)
		}
	}
	for _, k := range slices.Sorted(slices.Values(keys)) {
		if was[k] != now[k] {
			fmt.Fprintf(&b, "\n  %s\n    was %s\n    now %s", k, was[k], now[k])
		}
	}
	return strings.ReplaceAll(b.String(), "\x1f", "|")
}

// step does one step and checks what it left, returning what is wrong or "". With reread it has
// copies of the catalog read the files again as well.
func (r *seqRun) step(st seqStep, reread bool) string {
	r.t.Helper()
	was := seqState(r.t, r.db)
	songs := readSongs(r.t, r.db)
	ids := r.albumIDs()
	apart := "" // a copy of the catalog from before another program tagged files
	if reread && (st.Kind == "tag" || st.Kind == "retag") {
		apart = r.copyCatalog()
	}
	shared := r.sharedFolder()
	err := r.do(st)
	var unwritten *waxbin.WriteBackError
	if errors.As(err, &unwritten) && r.trashed() {
		err = nil // a file in the trash is written once it is back
	}
	if err != nil {
		// A step the catalog refuses is one a person can ask for, and is to change nothing.
		if !waxerr.Is(err, waxerr.CodeInvalid) && !waxerr.Is(err, waxerr.CodeConflict) && !waxerr.Is(err, waxerr.CodeNotFound) {
			return err.Error()
		}
		if d := seqDiff(was, seqState(r.t, r.db)); d != "" {
			return "refused (" + err.Error() + ") and yet changed" + d
		}
		return ""
	}
	now := seqState(r.t, r.db)
	if rep, err := r.lib.VerifyDerived(r.ctx); err != nil || !rep.Consistent() {
		return fmt.Sprintf("db verify: %+v %v", rep, err)
	}
	if shared || r.sharedFolder() {
		return ""
	}
	switch st.Kind {
	case "edit", "credit", "detach", "take off", "resend":
		if d := r.guestsMoved(songs, ids, st.Songs); d != "" {
			return "a song put on an album, which the step does not name," + d
		}
		if (st.Kind == "edit" || st.Kind == "credit") && slices.Contains([]string{"album", "artist", "album_artist"}, st.Field) {
			if d := r.othersMoved(songs, ids, st.Songs); d != "" {
				return "a song of the album one was edited on, which the step does not name," + d
			}
		}
	}
	trashed := r.trashed()
	switch {
	case st.Kind == "resend":
		if d := seqDiff(was, now); d != "" {
			return "values sent back unchanged changed" + d
		}
	case st.Kind == "rename folder" && !trashed:
		if d := seqDiff(unmovedSongs(was, songs), unmovedSongs(now, songs)); d != "" {
			return "a folder renamed by hand changed" + d
		}
	case st.Kind == "merge artist":
		if d := albumsLeft(songs, readSongs(r.t, r.db), r.songs); d != "" {
			return "one artist in place of two moved" + d
		}
	case st.Kind == "put on":
		if s := r.song(st.Songs[0]); s.albumPID != r.song(st.Songs[1]).albumPID {
			return fmt.Sprintf("%s was put on the album of %s and is on %s %s", st.Songs[0], st.Songs[1], s.albumTitle, s.albumPID)
		}
		if d := albumsLeft(songs, readSongs(r.t, r.db), slices.DeleteFunc(slices.Clone(r.songs), func(s string) bool { return s == st.Songs[0] })); d != "" {
			return "one song put on another album moved" + d
		}
	case st.Kind == "take off":
		if r.song(st.Songs[0]).held {
			return st.Songs[0] + " was taken off its album and is held there"
		}
	case st.Kind == "edit" && st.Field == "album" && len(st.Songs) == 1 && !slices.ContainsFunc(songs, func(s seqSong) bool { return s.held && s.title == st.Songs[0] }):
		if s := r.song(st.Songs[0]); s.albumTitle != st.Value {
			return fmt.Sprintf("%s was given the album %q and is on %q", s.title, st.Value, s.albumTitle)
		}
	case st.Kind == "tag" && wholeAlbumAlone(songs, st) && !r.titleHeld(st.Songs):
		if d := albumsLeft(songs, readSongs(r.t, r.db), st.Songs); d != "" {
			return "a release given to a whole album moved" + d
		}
	}
	if trashed || !reread {
		return ""
	}
	if apart != "" {
		if d := r.readBackwards(apart, was, songs); d != "" {
			return d
		}
	}
	return r.readAgain(now)
}

// sharedFolder reports whether a folder holds two albums of one release group, with a file in it
// that names the group and no release. Such a file is on the group's album in its folder
// (albumOfGroupTx), and with two there, which one is the order they were read in. A sequence that
// gets there is checked for a sound catalog alone.
func (r *seqRun) sharedFolder() bool {
	type place struct{ group, dir string }
	albums, loose := map[place]map[string]bool{}, map[place]bool{}
	catalogRows(r.t, r.db, `SELECT rg.pid, al.pid, f.path, f.release_mbid = '' AND f.release_group_mbid <> '' FROM track t
		JOIN album al ON al.id = t.album_id JOIN release_group rg ON rg.id = al.release_group_id
		JOIN item_file jf ON jf.item_id = t.item_id AND jf.role = 'primary' JOIN file f ON f.id = jf.file_id`, func(v []string) {
		p := place{v[0], filepath.Dir(v[2])}
		if albums[p] == nil {
			albums[p] = map[string]bool{}
		}
		albums[p][v[1]] = true
		loose[p] = loose[p] || v[3] == "1"
	})
	for p, on := range albums {
		if len(on) > 1 && loose[p] {
			return true
		}
	}
	return false
}

// titleHeld reports whether one of the songs has an album title an edit locked. A release its file
// comes to name is then none of the song's unless an album of that title has it
// (disownReleaseIDsTx), so the song goes by its title.
func (r *seqRun) titleHeld(songs []string) bool {
	held := false
	for _, s := range songs {
		catalogRows(r.t, r.db, "SELECT 1 FROM field_provenance p JOIN playable_item pi ON pi.id = p.item_id WHERE pi.pid = ? AND p.field = 'album' AND p.locked = 1",
			func([]string) { held = true }, string(r.pids[s]))
	}
	return held
}

// mixedAlbums lists the albums whose songs state several titles. Such an album keeps the one it has
// while a song states it, and where the songs go to another row one by one the order they are
// read in may leave it another of theirs.
func mixedAlbums(songs []seqSong) map[string]bool {
	mixed, title := map[string]bool{}, map[string]string{}
	for _, s := range songs {
		if t, ok := title[s.albumPID]; ok && t != s.album {
			mixed[s.albumPID] = true
		}
		title[s.albumPID] = s.album
	}
	return mixed
}

// mixedCredits lists the albums whose songs name several album artists. Where their files name no
// release group, such an album given a new release is in the group of the artist read first, and an
// id the group it left held goes there with it.
func mixedCredits(songs []seqSong) map[string]bool {
	mixed, credit := map[string]bool{}, map[string]string{}
	for _, s := range songs {
		c := s.albumArtist
		if c == "" {
			c = s.filedUnder
		}
		if was, ok := credit[s.albumPID]; ok && was != c {
			mixed[s.albumPID] = true
		}
		credit[s.albumPID] = c
	}
	return mixed
}

// unmovedSongs is the part of a state that a folder renamed by hand leaves alone: the songs.
func unmovedSongs(state map[string]string, songs []seqSong) map[string]string {
	mixed, out := mixedAlbums(songs), map[string]string{}
	for _, s := range songs {
		v := state["song "+s.title]
		if mixed[s.albumPID] {
			names, rest, _ := strings.Cut(strings.Replace(v, "; held on ", "; on ", 1), "; on ")
			album, rest, _ := strings.Cut(rest, "; ")
			v = names + "; on " + album[strings.LastIndex(album, " ")+1:] + "; " + rest
		}
		out["song "+s.title] = v
	}
	return out
}

// albumsLeft lists those of the songs named that are on another album than they were.
func albumsLeft(was, now []seqSong, titles []string) string {
	var b strings.Builder
	for i, s := range was {
		if slices.Contains(titles, s.title) && now[i].albumPID != s.albumPID {
			fmt.Fprintf(&b, "\n  %s from %s %s to %s %s", s.title, s.albumTitle, s.albumPID, now[i].albumTitle, now[i].albumPID)
		}
	}
	return b.String()
}

// albumIDs is the release id each album holds, by its pid.
func (r *seqRun) albumIDs() map[string]string {
	r.t.Helper()
	ids := map[string]string{}
	catalogRows(r.t, r.db, "SELECT pid, COALESCE(mbid, '') FROM album", func(v []string) { ids[v[0]] = v[1] })
	return ids
}

// guestsMoved lists the songs put on an album, less those named, that are on another than they were, or
// whose album has another id, by those it was read with, or another title.
func (r *seqRun) guestsMoved(was []seqSong, ids map[string]string, named []string) string {
	r.t.Helper()
	now, is := readSongs(r.t, r.db), r.albumIDs()
	var b strings.Builder
	for i, s := range was {
		if !s.held || s.path == "" || slices.Contains(named, s.title) {
			continue
		}
		if n := now[i]; n.albumPID != s.albumPID || n.albumTitle != s.albumTitle || is[n.albumPID] != ids[s.albumPID] {
			fmt.Fprintf(&b, "\n  %s was on %s %s of id %q and is on %s %s of id %q", s.title, s.albumTitle, s.albumPID, ids[s.albumPID], n.albumTitle, n.albumPID, is[n.albumPID])
		}
	}
	return b.String()
}

// othersMoved is guestsMoved for every song of the albums that an edit of the names of some takes those
// off. An album one of its other songs already had the new names on goes by them with all it has.
func (r *seqRun) othersMoved(was []seqSong, ids map[string]string, named []string) string {
	r.t.Helper()
	now, is := readSongs(r.t, r.db), r.albumIDs()
	names := func(s seqSong) [2]string {
		return [2]string{identity.TitleKey(s.album), identity.NameKey(cmp.Or(s.albumArtist, s.artist))}
	}
	edited, whole := map[string]bool{}, map[string]bool{}
	for _, s := range was {
		edited[s.albumPID] = edited[s.albumPID] || slices.Contains(named, s.title)
	}
	for i, s := range was {
		for _, n := range now {
			if s.path != "" && !slices.Contains(named, s.title) && slices.Contains(named, n.title) && names(n) == names(now[i]) {
				whole[s.albumPID] = true
			}
		}
	}
	var b strings.Builder
	for i, s := range was {
		if s.path == "" || s.albumPID == "" || slices.Contains(named, s.title) || !edited[s.albumPID] || whole[s.albumPID] {
			continue
		}
		// The song edited may have been the last to state the title, which is then that of the rest.
		n := now[i]
		retitled := n.albumTitle != s.albumTitle && !slices.ContainsFunc(now, func(o seqSong) bool { return o.albumPID == n.albumPID && o.album == n.albumTitle })
		if n.albumPID != s.albumPID || retitled || is[n.albumPID] != ids[s.albumPID] {
			fmt.Fprintf(&b, "\n  %s was on %s %s of id %q and is on %s %s of id %q", s.title, s.albumTitle, s.albumPID, ids[s.albumPID], n.albumTitle, n.albumPID, is[n.albumPID])
		}
	}
	return b.String()
}

// wholeAlbumAlone reports whether a step gives every song of one album a release id made for it
// (freshRelease).
func wholeAlbumAlone(songs []seqSong, st seqStep) bool {
	if !strings.HasPrefix(st.Release, freshRelease) {
		return false
	}
	on := map[string]int{}
	for _, s := range songs {
		if slices.Contains(st.Songs, s.title) {
			on[s.albumPID]++
		}
	}
	if len(on) != 1 {
		return false
	}
	for _, s := range songs {
		if n, ok := on[s.albumPID]; ok {
			on[s.albumPID] = n - 1
		}
	}
	for _, n := range on {
		return n == 0
	}
	return false
}

// do does one step.
func (r *seqRun) do(st seqStep) error {
	r.t.Helper()
	lock := model.LockUnchanged
	if r.lock {
		lock = model.LockOn
	}
	edit := waxbin.EditOptions{WriteBack: true, Lock: lock, Force: model.ForceAll}
	rename := waxbin.RenameOptions{WriteBack: true, Lock: lock, Force: model.ForceAll}
	entity := waxbin.EntityEditOptions{WriteBack: true, Lock: lock, Force: model.ForceAll}
	names := func(s seqSong) map[string]string {
		return map[string]string{"artist": s.artist, "album": s.album, "album_artist": s.albumArtist}
	}
	switch st.Kind {
	case "edit":
		if len(st.Songs) == 1 {
			return r.lib.EditFields(r.ctx, r.pids[st.Songs[0]], map[string]string{st.Field: st.Value}, edit)
		}
		var pids []model.PID
		for _, s := range st.Songs {
			pids = append(pids, r.pids[s])
		}
		res, err := r.lib.EditManyFields(r.ctx, pids, map[string]string{st.Field: st.Value}, edit)
		if err != nil {
			return err
		}
		for _, failed := range res.WriteBackErrors {
			return failed
		}
		return nil
	case "resend":
		return r.lib.EditFields(r.ctx, r.pids[st.Songs[0]], names(r.song(st.Songs[0])), edit)
	case "credit":
		_, _, err := r.lib.SetCredits(r.ctx, r.pids[st.Songs[0]], model.ContributorRole(st.Field), st.Values,
			waxbin.CreditEditOptions{WriteBack: true, Lock: lock, Force: model.ForceAll})
		return err
	case "rename artist":
		_, err := r.lib.RenameEntity(r.ctx, model.MergeArtist, r.artist(st.Field), map[string]string{"name": st.Value}, rename)
		return err
	case "rename album":
		_, err := r.lib.RenameEntity(r.ctx, model.MergeAlbum, model.PID(r.song(st.Songs[0]).albumPID), map[string]string{"album": st.Value}, rename)
		return err
	case "merge artist":
		_, err := r.lib.Merge(r.ctx, model.MergeArtist, r.artist(st.Value), r.artist(st.Field))
		return err
	case "merge album":
		_, err := r.lib.Merge(r.ctx, model.MergeAlbum, model.PID(r.song(st.Songs[1]).albumPID), model.PID(r.song(st.Songs[0]).albumPID))
		return err
	case "album id":
		_, err := r.lib.EditEntity(r.ctx, model.MergeAlbum, model.PID(r.song(st.Songs[0]).albumPID), map[string]string{"mbid": st.Release}, entity)
		return err
	case "group id":
		_, err := r.lib.EditEntity(r.ctx, model.MergeReleaseGroup, model.PID(r.song(st.Songs[0]).groupPID), map[string]string{"mbid": st.Group}, entity)
		return err
	case "put on", "take off":
		edit.Album = model.AlbumTarget{Off: st.Kind == "take off"}
		if !edit.Album.Off {
			edit.Album.On = model.PID(r.song(st.Songs[1]).albumPID)
		}
		var fields map[string]string
		if st.Value != "" {
			fields = map[string]string{"album": st.Value}
		}
		return r.lib.EditFields(r.ctx, r.pids[st.Songs[0]], fields, edit)
	case "detach":
		_, err := r.lib.Detach(r.ctx, r.pids[st.Songs[0]], waxbin.DetachOptions{WriteBack: true})
		return err
	case "unfold":
		page, err := r.lib.EntityFolds(r.ctx, model.MergeAlbum, "", 1000)
		if err != nil {
			return err
		}
		var keys []string
		for _, f := range page.Folds {
			if f.EntityPID == model.PID(r.song(st.Songs[0]).albumPID) {
				keys = append(keys, f.Key)
			}
		}
		_, err = r.lib.Unfold(r.ctx, model.MergeAlbum, keys, waxbin.UnfoldOptions{ReResolve: true})
		return err
	case "organize":
		q := query.New(query.EntityItems)
		for _, s := range st.Songs {
			q = q.Where("title", query.OpIs, s)
		}
		plan, err := r.lib.PlanOrganize(r.ctx, q.Build(), waxbin.OrganizeOptions{})
		if err != nil {
			return err
		}
		rep, err := r.lib.ApplyOrganize(r.ctx, plan)
		if err == nil && rep.Errored > 0 {
			err = fmt.Errorf("organize: %+v", rep)
		}
		return err
	case "trash":
		trashOne(r.t, r.ctx, r.lib, r.pids[st.Songs[0]], model.DeleteTrash)
		return nil
	case "restore":
		gone, err := r.lib.Trash(r.ctx, false, 0)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(gone, func(e model.TrashEntry) bool { return e.ItemPID == r.pids[st.Songs[0]] })
		if i < 0 {
			return fmt.Errorf("%s is not in the trash", st.Songs[0])
		}
		if err := r.lib.RestoreTrash(r.ctx, gone[i].PID); err != nil {
			return err
		}
		// The file came back with the names it went with, and is written the ones given since.
		return r.lib.EditFields(r.ctx, r.pids[st.Songs[0]], names(r.song(st.Songs[0])), edit)
	case "rename folder":
		dir := filepath.Dir(r.song(st.Songs[0]).path)
		if err := os.Rename(dir, filepath.Join(filepath.Dir(dir), st.Value)); err != nil {
			return err
		}
		scanLib(r.t, r.ctx, r.lib)
		return nil
	case "retag", "tag":
		tags := []meta.TagEdit{{Key: "ALBUM", Values: []string{st.Value}}}
		if st.Kind == "tag" {
			tags = releaseTags(st.Release, st.Group)
		}
		for _, s := range st.Songs {
			r.write(r.song(s).path, tags...)
		}
		scanLib(r.t, r.ctx, r.lib)
		return nil
	}
	r.t.Fatalf("no such step: %q", st.Kind)
	return nil
}

// copyCatalog writes the catalog as it stands to a file of its own.
func (r *seqRun) copyCatalog() string {
	r.t.Helper()
	r.copies++
	// A seeded catalog has a thumbnail file beside it, which a backup leaves out and an open would
	// have to lay out, at eight disk flushes a copy.
	path := testcatalog.Seed(r.t, filepath.Join(filepath.Dir(r.db), fmt.Sprintf("copy%d.db", r.copies)))
	if err := os.Remove(path); err != nil {
		r.t.Fatal(err)
	}
	if err := r.lib.Backup(r.ctx, path, port.BackupOptions{}); err != nil {
		r.t.Fatalf("copy the catalog: %v", err)
	}
	return path
}

// readAgain reads every file again into a copy of the catalog, all of them and then a folder at
// a time with the last first, and returns what that changed. The catalog itself is left as it
// is, for a later step to find a fault in it that a full read would have mended.
func (r *seqRun) readAgain(was map[string]string) string {
	r.t.Helper()
	path := r.copyCatalog()
	lib := r.open(path)
	defer lib.Close()
	req := waxbin.ScanRequest{Force: true, ReResolve: true, IgnoreLocks: !r.lock}
	if _, err := lib.Scan(r.ctx, req); err != nil {
		return err.Error()
	}
	if d := seqDiff(was, reread(was, seqState(r.t, path))); d != "" {
		return "reading every file again changed" + d
	}
	for _, dir := range r.foldersBackwards() {
		req.SubPath = dir
		if _, err := lib.Scan(r.ctx, req); err != nil {
			return err.Error()
		}
	}
	if d := seqDiff(was, reread(was, seqState(r.t, path))); d != "" {
		return "reading every folder again, the last first, changed" + d
	}
	return ""
}

func (r *seqRun) foldersBackwards() []string {
	var dirs []string
	for _, s := range readSongs(r.t, r.db) {
		dirs = append(dirs, filepath.Dir(s.path))
	}
	slices.Sort(dirs)
	dirs = slices.Compact(dirs)
	slices.Reverse(dirs)
	return dirs
}

// readBackwards has the catalog at path, a copy from before another program tagged files, read
// them a folder at a time with the last first, and returns where that differs from what the scan
// in path order made of them. A row neither had before goes by what it says, not its pid. An
// album whose songs part for several folders or names is the one the last of them went to
// (store/sqlite/scanreconcile.go), so of such the order may say, and of one it joined there.
func (r *seqRun) readBackwards(path string, was map[string]string, songs []seqSong) string {
	r.t.Helper()
	lib := r.open(path)
	defer lib.Close()
	for _, dir := range r.foldersBackwards() {
		if _, err := lib.Scan(r.ctx, waxbin.ScanRequest{SubPath: dir}); err != nil {
			return err.Error()
		}
	}
	from, parted := map[string]string{}, map[string]map[string]bool{}
	for _, s := range songs {
		from[s.title], parted[s.albumPID] = s.albumPID, map[string]bool{}
	}
	const on = `SELECT pi.title, al.pid, al.title, 'key ' || al.match_key, 'id ' || COALESCE(al.mbid, '-'), f.release_mbid, COALESCE(rg.pid, ''), COALESCE('group id ' || rg.mbid, '-')
		FROM track t JOIN playable_item pi ON pi.id = t.item_id JOIN album al ON al.id = t.album_id LEFT JOIN release_group rg ON rg.id = al.release_group_id
		JOIN item_file jf ON jf.item_id = pi.id AND jf.role = 'primary' JOIN file f ON f.id = jf.file_id`
	catalogRows(r.t, r.db, on, func(v []string) {
		if v[5] == "" {
			parted[from[v[0]]][v[3]] = true
		}
	})
	byOrder := map[string]bool{}
	for _, keys := range parted {
		if len(keys) > 1 {
			maps.Copy(byOrder, keys)
		}
	}
	// The groups that hold an album of several album artists in either catalog (mixedCredits).
	byCredit := map[string]bool{}
	for _, db := range []string{r.db, path} {
		songs := readSongs(r.t, db)
		credits := mixedCredits(songs)
		for _, s := range songs {
			if credits[s.albumPID] {
				byCredit[s.groupPID] = true
			}
		}
	}
	state := func(db string) map[string]string {
		mixed, out, skipped := mixedAlbums(readSongs(r.t, db)), map[string]string{}, map[string]bool{}
		known := func(kind, pid string) string {
			if _, ok := was[kind+" "+pid]; !ok {
				return "a new one"
			}
			return pid
		}
		catalogRows(r.t, db, on, func(v []string) {
			if len(parted[from[v[0]]]) > 1 || byOrder[v[3]] {
				skipped[v[1]] = true
				return
			}
			group := v[6]
			v[6] = known("group", v[6])
			if mixed[v[1]] {
				v[2], v[6] = "one of its songs' titles", "in the group of that"
			}
			if byCredit[group] {
				v[6], v[7] = "in a group one of several artists names", ""
			}
			v[1] = known("album", v[1])
			out["song "+v[0]] = "on " + strings.Join(v[1:], "; ")
		})
		// The ids that lead to an album by a fold.
		catalogRows(r.t, db, `SELECT f.key, f.entity_pid FROM entity_fold f JOIN album al ON al.pid = f.entity_pid WHERE f.entity_type = 'album' AND f.key LIKE '%mbid:%'
			AND EXISTS(SELECT 1 FROM track t WHERE t.album_id = al.id)`, func(v []string) {
			if !skipped[v[1]] {
				out["fold "+v[0]] = "into " + known("album", v[1])
			}
		})
		return out
	}
	if d := seqDiff(state(r.db), state(path)); d != "" {
		return "reading the folders the last first came out otherwise" + d
	}
	return ""
}

// finish puts back what is in the trash, has another program change each file in turn, which is
// then read alone, and reads everything again.
func (r *seqRun) finish() string {
	r.t.Helper()
	for _, s := range readSongs(r.t, r.db) {
		if s.path == "" {
			if msg := r.step(seqStep{Kind: "restore", Songs: []string{s.title}}, false); msg != "" {
				return "restoring " + s.title + ": " + msg
			}
		}
	}
	if r.sharedFolder() {
		return ""
	}
	was := seqState(r.t, r.db)
	for _, s := range readSongs(r.t, r.db) {
		r.write(s.path, meta.TagEdit{Key: "COMMENT", Values: []string{"changed elsewhere"}})
		scanLib(r.t, r.ctx, r.lib)
		if d := seqDiff(was, reread(was, seqState(r.t, r.db))); d != "" {
			return "reading " + s.title + " alone changed" + d
		}
	}
	if msg := r.readAgain(was); msg != "" {
		return msg
	}
	return r.rebuilt()
}

// rebuilt has a new catalog read the files, and returns which of the songs that the compilation flag files
// it has under another artist. A merge, an album left in two folders and a song somebody put on an album are
// the catalog's alone to say, and so is what an edit locked, so with any of those it asks nothing.
func (r *seqRun) rebuilt() string {
	r.t.Helper()
	asks := false
	catalogRows(r.t, r.db, `SELECT EXISTS(SELECT 1 FROM track t WHERE t.compilation = 1 AND t.album_artist = '')
		AND NOT EXISTS(SELECT 1 FROM entity_fold) AND NOT EXISTS(SELECT 1 FROM track WHERE album_held = 1)`, func(v []string) { asks = v[0] == "1" })
	if !asks || r.lock {
		return ""
	}
	db := filepath.Join(r.t.TempDir(), "anew.db")
	scanLib(r.t, r.ctx, r.open(db))
	anew := map[string]string{}
	for _, s := range readSongs(r.t, db) {
		anew[s.title] = s.filedUnder
	}
	for _, s := range readSongs(r.t, r.db) {
		if s.albumArtist == "" && anew[s.title] != s.filedUnder {
			return fmt.Sprintf("%s is filed under %q, and by a catalog built of the files under %q", s.title, s.filedUnder, anew[s.title])
		}
	}
	return ""
}

// seqMix is what the sequences made up of one mix are made of.
type seqMix struct {
	name   string
	ids    bool // files that name releases
	groups bool // some of those name their release group alone
	twins  bool // folders of the same names
	merge  bool // the first step merges two albums
	hand   bool // folders renamed and files retitled by hand
	mbids  bool // ids given to albums and groups, and taken away
	tagger bool // another program writes ids
	undo   bool // songs detached, and the folds of an album forgotten
	lock   bool // every edit locks
	flags  bool // the compilation flag set and taken off, and album artists emptied
	hold   bool // songs put on the albums of others and taken off them
}

var seqMixes = []seqMix{
	{name: "plain"},
	{name: "merge", ids: true, merge: true, hand: true, mbids: true},
	{name: "mergegroups", ids: true, groups: true, merge: true, hand: true, mbids: true},
	{name: "twins", ids: true, twins: true, hand: true, mbids: true},
	{name: "tag", ids: true, tagger: true},
	{name: "tagmerge", ids: true, merge: true, hand: true, mbids: true, tagger: true},
	{name: "taggroups", ids: true, groups: true, hand: true, mbids: true, tagger: true},
	{name: "tagtwins", ids: true, twins: true, merge: true, tagger: true},
	{name: "tagall", ids: true, groups: true, twins: true, merge: true, hand: true, mbids: true, tagger: true},
	{name: "locks", ids: true, merge: true, hand: true, mbids: true, tagger: true, lock: true},
	{name: "undo", ids: true, groups: true, merge: true, hand: true, mbids: true, tagger: true, undo: true},
	{name: "undolocks", ids: true, merge: true, hand: true, mbids: true, tagger: true, undo: true, lock: true},
	{name: "flags", ids: true, hand: true, mbids: true, flags: true},
	{name: "hold", ids: true, groups: true, merge: true, hand: true, mbids: true, tagger: true, hold: true},
	{name: "holdlocks", ids: true, hand: true, mbids: true, tagger: true, hold: true, lock: true},
}

// picks draws choices from bytes, one a choice. A folder of files and a step each draw from bytes
// of their own (take), so that what one of them needs changes none of the rest.
type picks struct {
	b []byte
	i int
}

const (
	folderBytes = 32
	stepBytes   = 12
)

func (p *picks) n(k int) int {
	if p.i >= len(p.b) {
		return 0
	}
	p.i++
	return int(p.b[p.i-1]) % k
}

func (p *picks) take(n int) *picks {
	from := min(p.i, len(p.b))
	p.i = min(from+n, len(p.b))
	return &picks{b: p.b[from:p.i]}
}

func (p *picks) spent() bool { return p.i >= len(p.b) }

var (
	seqArtists = []string{"The X", "X", "Alpha", "Beta", "AC/DC", "Tyler, The Creator"}
	seqAlbums  = []string{"One", "Two", "Hits", "New"}
)

func (p *picks) of(list []string) string { return list[p.n(len(list))] }

// other picks one of list that is not v under any spelling.
func (p *picks) other(list []string, v string) string {
	return p.of(slices.DeleteFunc(slices.Clone(list), func(s string) bool { return identity.MatchKey(s) == identity.MatchKey(v) }))
}

const (
	fileRelease  = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f%02x"
	handRelease  = "7aa27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f%02x"
	freshRelease = "8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f" // and four digits nothing else has
)

// groupOf is the id of the release group a release is of.
func groupOf(release string) string {
	if release == "" {
		return ""
	}
	return release[:33] + "e" + release[34:]
}

// nextFiles makes up three folders of files, each an album.
func nextFiles(p *picks, mix seqMix) []seqFile {
	var out []seqFile
	var base, albumArtist, album string
	var albumArtists []string
	var compilation bool
	for a := range 3 {
		p := p.take(folderBytes)
		if twin := p.n(3) > 0; !mix.twins || a == 0 || !twin {
			base, albumArtist, albumArtists = p.of(seqArtists), "", nil
			if p.n(2) == 0 {
				albumArtist = base
			}
			if p.n(3) == 0 {
				albumArtists = []string{base, p.other(seqArtists, base)}
				albumArtist = base
			}
			album, compilation = p.of(seqAlbums[:3]), false
		}
		named, release := 0, ""
		if mix.ids {
			named = []int{0, 0, 1, 9, 9}[p.n(5)]
			release = fmt.Sprintf(fileRelease, a-a*p.n(2)*p.n(2))
		}
		for k := range 1 + p.n(3) {
			f := seqFile{Folder: fmt.Sprintf("f%d", a), Title: fmt.Sprintf("f%d-%d", a, k), Artists: []string{base},
				AlbumArtist: albumArtist, AlbumArtists: albumArtists, Album: album}
			if p.n(3) == 0 {
				one := p.of(seqArtists)
				switch p.n(5) {
				case 0:
					f.Artists = []string{one + " feat. " + p.other(seqArtists, one)}
				case 1:
					f.Artists = []string{one, p.other(seqArtists, one)}
				default:
					f.Artists = []string{one}
				}
			}
			if k < named {
				f.Release = release
				if a != 1 {
					f.Group = groupOf(release)
					if mix.groups {
						f.Release = ""
					}
				}
			}
			out = append(out, f)
		}
		// A guest in brackets, a title of symbols and a compilation that names no album artist,
		// drawn last so that the folders and songs above stay what a seed has always made them.
		here := out[len(out)-1:]
		if p.n(4) == 0 {
			one := here[0].Artists[0]
			if name, _, joint := strings.Cut(one, " feat. "); joint {
				one = name
			}
			here[0].Artists = []string{one + " (feat. " + p.other(seqArtists, one) + ")"}
		}
		if p.n(5) == 0 {
			album = "\u00f7"
		}
		compilation = compilation || albumArtist == "" && p.n(4) == 0
		for i := range out {
			if out[i].Folder == here[0].Folder {
				out[i].Album, out[i].Compilation = album, compilation
			}
		}
	}
	return out
}

// nextStep makes up the next step from what the catalog holds, ok false where the one picked has
// nothing to be done to.
func nextStep(t *testing.T, p *picks, mix seqMix, first bool, db string) (st seqStep, ok bool) {
	t.Helper()
	songs := readSongs(t, db)
	s := songs[p.n(len(songs))]
	of := func(same func(seqSong) bool) []string {
		var out []string
		for _, o := range songs {
			if same(o) {
				out = append(out, o.title)
			}
		}
		return out
	}
	onAlbum := func(o seqSong) bool { return o.albumPID == s.albumPID }
	var kinds []string
	switch hand, ids, tag := p.n(3) == 0, p.n(5) < 2, p.n(4) == 0; {
	case first && mix.merge:
		kinds = []string{"merge album"}
	case mix.undo && p.n(4) == 0:
		kinds = []string{"detach", "unfold"}
	case mix.hold && p.n(3) == 0:
		kinds = []string{"put on", "put on", "put on", "take off", "take off", "detach", "unfold"}
	case mix.flags && p.n(2) == 0:
		kinds = []string{"flag", "flag album", "no album artist", "guest in brackets"}
	case mix.tagger && tag:
		kinds = []string{"tag"}
	case mix.mbids && ids:
		kinds = []string{"set id", "clear id", "organize one"}
	case mix.hand && hand:
		kinds = []string{"rename folder", "retag", "album title", "album alone"}
	default:
		kinds = []string{"credit text", "resend", "edit album", "edit album", "rename artist", "rename artist", "rename album", "merge artist",
			"credit", "one name", "organize", "organize", "merge album", "trash", "restore"}
	}
	artists := func() []string {
		var out []string
		catalogRows(t, db, `SELECT name FROM artist a WHERE EXISTS(SELECT 1 FROM item_contributor WHERE artist_id = a.id)
			OR EXISTS(SELECT 1 FROM track WHERE album_artist_id = a.id) ORDER BY name`, func(v []string) { out = append(out, v[0]) })
		return out
	}
	one := []string{s.title}
	switch kind := p.of(kinds); kind {
	case "credit text":
		field, v := p.of([]string{"artist", "album_artist"}), p.of(seqArtists)
		if join := p.of([]string{"", " feat. ", "; ", " & ", ", "}); join != "" {
			v += join + p.other(seqArtists, v)
		}
		return seqStep{Kind: "edit", Songs: one, Field: field, Value: v}, true
	case "flag", "flag album":
		st = seqStep{Kind: "edit", Songs: one, Field: "compilation", Value: p.of([]string{"true", "true", "false"})}
		if kind == "flag album" {
			st.Songs = of(onAlbum)
		}
		return st, true
	case "no album artist":
		return seqStep{Kind: "edit", Songs: of(onAlbum), Field: "album_artist"}, true
	case "guest in brackets":
		v := p.of(seqArtists)
		return seqStep{Kind: "edit", Songs: one, Field: "artist", Value: v + " (feat. " + p.other(seqArtists, v) + ")"}, true
	case "resend":
		return seqStep{Kind: "resend", Songs: one}, true
	case "edit album":
		field := p.of([]string{"artist", "album", "album_artist"})
		v := p.of(seqArtists)
		if field == "album" {
			v = p.of(seqAlbums)
		}
		return seqStep{Kind: "edit", Songs: of(onAlbum), Field: field, Value: v}, true
	case "one name":
		st = seqStep{Kind: "edit", Songs: of(onAlbum), Field: "album_artist", Value: s.albumArtist}
		if p.n(2) == 0 {
			st = seqStep{Kind: "edit", Songs: one, Field: "artist", Value: s.artist}
		}
		if parts := strings.Split(st.Value, ", "); len(parts) > 1 {
			switch i := p.n(len(parts)); p.n(4) {
			case 0:
				parts = append(parts, p.of(seqArtists))
			case 1:
				parts = slices.Delete(parts, i, i+1)
			default:
				parts[i] = p.of(seqArtists)
			}
			st.Value = strings.Join(parts, ", ")
		}
		if identity.MatchKey(st.Value) == "" || creditsTwice(st.Value) {
			return st, false
		}
		return st, true
	case "rename artist":
		st = seqStep{Kind: kind, Field: p.of(artists()), Value: p.of(append(slices.Clone(seqArtists), "Gamma", "gamma"))}
		// The files of songs filed under Various Artists by the compilation flag alone spell that name
		// nowhere, so only a lock, which folds it, keeps them with the artist under another.
		byFlag := of(func(o seqSong) bool { return o.filedUnder == identity.VariousArtists && o.albumArtist == "" })
		return st, mix.lock || st.Field != identity.VariousArtists || len(byFlag) == 0
	case "rename album":
		return seqStep{Kind: kind, Songs: one, Value: p.of(seqAlbums)}, s.albumPID != ""
	case "merge artist":
		list := artists()
		st = seqStep{Kind: kind, Field: p.of(list), Value: p.of(list)}
		return st, st.Field != st.Value
	case "merge album":
		into := songs[p.n(len(songs))]
		return seqStep{Kind: kind, Songs: []string{s.title, into.title}}, s.albumPID != "" && into.albumPID != "" && s.albumPID != into.albumPID
	case "credit":
		first := p.of(seqArtists)
		role := p.of([]string{string(model.RoleArtist), string(model.RoleProducer), string(model.RoleAlbumArtist)})
		return seqStep{Kind: kind, Songs: one, Field: role, Values: []string{first, p.other(seqArtists, first)}}, true
	case "detach", "unfold":
		return seqStep{Kind: kind, Songs: one}, s.path != "" && s.albumPID != ""
	case "put on":
		onto := songs[p.n(len(songs))]
		st = seqStep{Kind: kind, Songs: []string{s.title, onto.title}}
		if p.n(3) == 0 {
			st.Value = onto.albumTitle
		}
		return st, s.title != onto.title && onto.albumPID != ""
	case "take off":
		held := of(func(o seqSong) bool { return o.held })
		if len(held) == 0 {
			return st, false
		}
		return seqStep{Kind: kind, Songs: []string{p.of(held)}}, true
	case "organize":
		return seqStep{Kind: kind}, true
	case "organize one":
		return seqStep{Kind: "organize", Songs: one}, s.path != ""
	case "trash":
		return seqStep{Kind: kind, Songs: one}, s.path != ""
	case "restore":
		gone := of(func(o seqSong) bool { return o.path == "" })
		if len(gone) == 0 {
			return st, false
		}
		return seqStep{Kind: kind, Songs: []string{p.of(gone)}}, true
	case "set id", "clear id":
		release := ""
		if kind == "set id" {
			release = fmt.Sprintf(handRelease, p.n(4))
			if p.n(3) == 0 {
				release = fmt.Sprintf(fileRelease, p.n(3))
			}
		}
		if p.n(3) == 0 {
			return seqStep{Kind: "group id", Songs: one, Group: groupOf(release)}, s.groupPID != ""
		}
		return seqStep{Kind: "album id", Songs: one, Release: release}, s.albumPID != ""
	case "rename folder":
		dir := filepath.Dir(s.path)
		if s.path == "" || strings.HasPrefix(filepath.Base(dir), "00") {
			return st, false
		}
		name := filepath.Base(dir)
		for i := 1; ; i++ {
			next := fmt.Sprintf("%s h%d", name, i)
			if _, err := os.Lstat(filepath.Join(filepath.Dir(dir), next)); err != nil {
				return seqStep{Kind: kind, Songs: one, Value: next}, true
			}
		}
	case "retag":
		st = seqStep{Kind: kind, Songs: one, Value: p.of(seqAlbums)}
		if p.n(2) == 0 {
			st.Songs = of(func(o seqSong) bool { return o.path != "" && filepath.Dir(o.path) == filepath.Dir(s.path) })
		}
		return st, s.path != ""
	case "album title":
		return seqStep{Kind: "edit", Songs: one, Field: "album", Value: s.albumTitle}, s.albumTitle != "" && s.albumTitle != s.album
	case "album alone":
		st = seqStep{Kind: "edit", Songs: one, Field: "album", Value: p.of(seqAlbums)}
		return st, st.Value != s.album
	case "tag":
		st = seqStep{Kind: kind, Songs: one}
		if p.n(3) > 0 {
			st.Songs = of(func(o seqSong) bool { return o.path != "" && onAlbum(o) })
		}
		switch p.n(4) {
		case 0:
		case 1:
			st.Release = fmt.Sprintf(fileRelease, p.n(3))
		default:
			var named int
			catalogRows(t, db, "SELECT COUNT(*) FROM change_log", func(v []string) { named, _ = strconv.Atoi(v[0]) })
			st.Release = freshRelease + fmt.Sprintf("%04x", named)
		}
		if p.n(2) == 0 {
			st.Group = groupOf(st.Release)
		}
		return st, s.path != "" && s.albumPID != ""
	}
	return st, false
}

// creditsTwice reports whether a credit names one artist two times, which nobody writes.
func creditsTwice(credit string) bool {
	seen := map[string]bool{}
	for _, name := range identity.SplitPerformerCredit(credit) {
		mk := identity.MatchKey(name)
		if seen[mk] {
			return true
		}
		seen[mk] = true
	}
	return false
}

// makeSequence runs a sequence made up from p, of mix and of at most n steps, and fails with it
// written out.
func makeSequence(t *testing.T, p *picks, mix seqMix, n int) {
	t.Helper()
	profile := []string{"waxbin-native", "by-artist"}[p.n(2)]
	files := nextFiles(p, mix)
	r := startSequence(t, profile, mix.lock, files)
	var steps []seqStep
	fail := func(msg string) {
		t.Fatalf("%s\n\nrunSequence(t, %q, %v, %s, %s)", msg, profile, mix.lock, literal(files), literal(steps))
	}
	for i := 0; i < n && !p.spent(); i++ {
		st, ok := nextStep(t, p.take(stepBytes), mix, i == 0, r.db)
		if !ok {
			continue
		}
		steps = append(steps, st)
		if msg := r.step(st, true); msg != "" {
			fail(msg)
		}
	}
	if msg := r.finish(); msg != "" {
		fail(msg)
	}
}

// literal writes files or steps as the Go of a pinned test, a line each, less the fields that say
// nothing.
func literal[T seqFile | seqStep](list []T) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[]%s{\n", strings.TrimPrefix(fmt.Sprintf("%T", *new(T)), "tests."))
	for _, v := range list {
		var fields []string
		field := func(name string, v any) {
			switch v := v.(type) {
			case bool:
				if v {
					fields = append(fields, name+": true")
				}
			case string:
				if v != "" {
					fields = append(fields, fmt.Sprintf("%s: %q", name, v))
				}
			case []string:
				if len(v) > 0 {
					fields = append(fields, fmt.Sprintf("%s: %#v", name, v))
				}
			}
		}
		switch v := any(v).(type) {
		case seqFile:
			field("Folder", v.Folder)
			field("Title", v.Title)
			field("Artists", v.Artists)
			field("AlbumArtist", v.AlbumArtist)
			field("AlbumArtists", v.AlbumArtists)
			field("Album", v.Album)
			field("Compilation", v.Compilation)
			field("Release", v.Release)
			field("Group", v.Group)
		case seqStep:
			field("Kind", v.Kind)
			field("Songs", v.Songs)
			field("Field", v.Field)
			field("Value", v.Value)
			field("Values", v.Values)
			field("Release", v.Release)
			field("Group", v.Group)
		}
		fmt.Fprintf(&b, "\t{%s},\n", strings.Join(fields, ", "))
	}
	return b.String() + "}"
}

// TestAlbumSequenceRange runs a range of sequences, by the seeds they are made from:
// WAXBIN_TEST_SEQUENCES=from,count,steps,mix, or all for every mix.
func TestAlbumSequenceRange(t *testing.T) {
	t.Parallel()
	const env = "WAXBIN_TEST_SEQUENCES"
	v := os.Getenv(env)
	if v == "" {
		t.Skip(env + " names no range of sequences")
	}
	var from, count, steps int
	part := strings.Split(v, ",")
	if len(part) != 4 {
		t.Fatalf("%s=%q, want from,count,steps,mix", env, v)
	}
	for i, n := range []*int{&from, &count, &steps} {
		var err error
		if *n, err = strconv.Atoi(part[i]); err != nil {
			t.Fatalf("%s=%q: %v", env, v, err)
		}
	}
	ran := false
	for _, mix := range seqMixes {
		if mix.name != part[3] && part[3] != "all" {
			continue
		}
		ran = true
		for seed := from; seed < from+count; seed++ {
			t.Run(fmt.Sprintf("%s/%d", mix.name, seed), func(t *testing.T) {
				t.Parallel()
				b := make([]byte, 1+3*folderBytes+steps*stepBytes)
				rand.New(rand.NewSource(int64(seed))).Read(b)
				makeSequence(t, &picks{b: b}, mix, steps)
			})
		}
	}
	if !ran {
		t.Fatalf("%s=%q: no mix %q", env, v, part[3])
	}
}
