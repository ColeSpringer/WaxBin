package tests

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"image/color"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testsock"
	"github.com/colespringer/waxbin/jobs"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/podcast"
	"github.com/colespringer/waxbin/port"
	"github.com/colespringer/waxbin/proxy"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
	"github.com/colespringer/waxbin/scan"
	"github.com/colespringer/waxbin/waxerr"
)

// asyncTestTimeout allows for race instrumentation and contended CI hosts.
// Successful operations still return as soon as their condition is satisfied.
const asyncTestTimeout = 30 * time.Second

// serveLib starts Serve on an already-open read-write library in the background and
// tears it down at cleanup.
func serveLib(t *testing.T, ctx context.Context, lib *waxbin.Library, sock string) {
	t.Helper()
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- lib.Serve(sctx, sock) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("serve returned: %v", err)
			}
		case <-time.After(asyncTestTimeout):
			t.Error("serve did not stop")
		}
		_ = lib.Close()
	})
}

// openServedRW opens a read-write managed library advertising a control socket
// (without scanning) and starts Serve. The caller drives the catalog.
func openServedRW(t *testing.T, ctx context.Context, db, root, sock string) *waxbin.Library {
	t.Helper()
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath:    db,
		Roots:     []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		IPCSocket: sock,
	})
	if err != nil {
		t.Fatalf("open served library: %v", err)
	}
	serveLib(t, ctx, lib, sock)
	return lib
}

// openServed opens a read-write managed library advertising a control socket,
// scans root, and starts Serve in the background. It returns the library and the
// socket path; the server is stopped and the library closed at cleanup.
func openServed(t *testing.T, ctx context.Context, db, root, sock string) *waxbin.Library {
	t.Helper()
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath:    db,
		Roots:     []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		IPCSocket: sock,
	})
	if err != nil {
		t.Fatalf("open served library: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		_ = lib.Close()
		t.Fatalf("scan: %v", err)
	}
	serveLib(t, ctx, lib, sock)
	return lib
}

// TestServeProxiedSetTagWriteBack: set_tags carries the write-back across the socket, and a
// committed tag whose file refused the write comes back as failures in the result rather
// than as a transport error, the way edit_fields reports one.
func TestServeProxiedSetTagWriteBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	sock := testsock.Path(t)
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3("Song", "Band", "Album", 1))
	lib := openServed(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root, sock)
	pid := itemPIDByTitle(t, ctx, lib, "Song")
	c := dialWhenReady(t, sock)
	mood := func() []string {
		t.Helper()
		fm, err := meta.NewReader().Read(ctx, src)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return fm.Tags.Custom["MOOD"]
	}

	res, err := c.SetTags(ctx, pid, []model.TagEdit{{Key: "mood", Values: []string{"calm"}}}, model.Attribution{}, model.LockOn.By(nil), model.ForceNone, true)
	if err != nil || len(res.Tags) != 1 || res.Tags[0].Key != "MOOD" || res.Tags[0].Stored != 1 || len(res.WriteBackFailures) != 0 {
		t.Fatalf("proxied set = %+v (err %v), want MOOD stored and written", res, err)
	}
	if got := mood(); !slices.Equal(got, []string{"calm"}) {
		t.Fatalf("MOOD on disk = %v, want [calm]", got)
	}

	setReadOnly(t, ctx, lib, libraryPIDFor(t, ctx, lib, root), true)
	res, err = c.SetTags(ctx, pid, []model.TagEdit{{Key: "MOOD", Values: []string{"tense"}}}, model.Attribution{}, model.LockOn.By(nil), model.ForceAll, true)
	if err != nil || len(res.Tags) != 1 || res.Tags[0].Stored != 1 || len(res.WriteBackFailures) != 1 || res.WriteBackFailures[0].Path != src {
		t.Fatalf("proxied set in a read-only library = %+v (err %v), want the file's refusal in the result", res, err)
	}
	if got := mood(); !slices.Equal(got, []string{"calm"}) {
		t.Errorf("MOOD on disk = %v, want the read-only file left at [calm]", got)
	}
	tags, err := lib.ItemTags(ctx, pid)
	if err != nil || len(tags) != 1 || !slices.Equal(tags[0].Values, []string{"tense"}) {
		t.Errorf("catalog tags = %+v (err %v), want the refused edit to stand as [tense]", tags, err)
	}
}

// TestServeProxiedSetTags: set_tags carries several keys across the socket in one call,
// each reported as stored, the file rewritten once, and a key the file's format refuses
// comes back as a failure naming it while the others are written.
func TestServeProxiedSetTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	sock := testsock.Path(t)
	src := filepath.Join(root, "song.mp3")
	// TCMP is the ID3 compilation frame, so a custom TCMP is refused as the MP3's own field.
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Artist: "Band", Album: "Album"}))
	lib := openServed(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root, sock)
	pid := itemPIDByTitle(t, ctx, lib, "Song")
	c := dialWhenReady(t, sock)
	mb := model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}

	res, err := c.SetTags(ctx, pid, []model.TagEdit{{Key: "mood", Values: []string{"calm"}}, {Key: "style", Values: []string{"lofi"}}},
		mb, model.LockOn.By(nil), model.ForceNone, true)
	if err != nil || res.Written != 1 || len(res.WriteBackFailures) != 0 ||
		!slices.Equal(res.Tags, []proxy.StoredTag{{Key: "MOOD", Stored: 1}, {Key: "STYLE", Stored: 1}}) {
		t.Fatalf("proxied set = %+v (err %v), want both keys stored and one rewrite", res, err)
	}
	fm, err := meta.NewReader().Read(ctx, src)
	if err != nil || !slices.Equal(fm.Tags.Custom["MOOD"], []string{"calm"}) || !slices.Equal(fm.Tags.Custom["STYLE"], []string{"lofi"}) {
		t.Fatalf("custom on disk = %v (err %v), want MOOD and STYLE", fm.Tags.Custom, err)
	}
	prov, err := lib.Provenance(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range prov {
		if p.Field == "tag.MOOD" && (p.Source != model.SourceEnrichment || p.Provider != "musicbrainz") {
			t.Errorf("tag.MOOD provenance = %+v, want the attribution carried", p)
		}
	}

	res, err = c.SetTags(ctx, pid, []model.TagEdit{{Key: "TCMP", Values: []string{"1"}}, {Key: "MOOD"}},
		model.Attribution{}, model.LockOn.By(nil), model.ForceAll, true)
	if err != nil || len(res.WriteBackFailures) != 1 || res.WriteBackFailures[0].Key != "TCMP" || res.Written != 1 {
		t.Fatalf("proxied set with a refused key = %+v (err %v), want TCMP named and MOOD's clear written", res, err)
	}
	if _, err := c.SetTags(ctx, pid, nil, model.Attribution{}, model.LockOn.By(nil), model.ForceNone, false); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("an empty proxied batch = %v, want CodeInvalid", err)
	}
}

// dialWhenReady dials the server socket, retrying until it answers a ping.
func dialWhenReady(t *testing.T, sock string) *proxy.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), asyncTestTimeout)
	defer cancel()
	var lastErr error
	for ctx.Err() == nil {
		c, err := proxy.Dial(sock)
		if err == nil {
			if perr := c.Ping(ctx); perr == nil {
				t.Cleanup(func() { _ = c.Close() })
				return c
			} else {
				lastErr = perr
			}
			_ = c.Close()
		} else {
			lastErr = err
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("server not ready on %s: %v", sock, lastErr)
	return nil
}

// TestServeProxiedMutations drives the fast-mutation proxy end to end: with a
// server holding the write lock, a client's edits, ratings, stars, and user
// creation all succeed through the socket instead of failing with CodeConflict.
func TestServeProxiedMutations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3("Original", "Old Artist", "Album", 1))

	lib := openServed(t, ctx, db, root, sock)
	pid := itemPIDByTitle(t, ctx, lib, "Original")

	// The lockfile advertises the socket, so a CLI can discover the server.
	if info, err := waxbin.ReadLockOwner(db); err != nil || info.IPCSocket != sock {
		t.Fatalf("lock owner = %+v (err %v), want IPCSocket %s", info, err, sock)
	}

	c := dialWhenReady(t, sock)

	// A field edit succeeds through the proxy while the server holds the lock.
	res, err := c.EditFields(ctx, pid, map[string]string{"artist": "New Artist"}, false,
		model.Attribution{}, model.LockOn.By(nil), model.ForceNone, model.AlbumTarget{}, nil)
	if err != nil {
		t.Fatalf("proxied edit: %v", err)
	}
	if len(res.WriteBackFailures) != 0 {
		t.Fatalf("unexpected write-back failures: %+v", res.WriteBackFailures)
	}
	// The catalog reflects it (read through the server's own library).
	if v, err := lib.Get(ctx, pid); err != nil || v.Artist != "New Artist" {
		t.Fatalf("catalog artist = %q (err %v), want New Artist", v.Artist, err)
	}
	// Provenance (read through the proxy) records a locked user edit.
	prov, err := c.Provenance(ctx, pid)
	if err != nil {
		t.Fatalf("proxied provenance: %v", err)
	}
	if len(prov) != 1 || prov[0].Field != "artist" || prov[0].Source != model.SourceUser || !prov[0].Locked {
		t.Fatalf("provenance = %+v, want one locked user artist row", prov)
	}

	// A scalar edit carries its attribution across the socket too: an embedder that
	// fetched the value is the other half of the bug the art fields close, and a
	// LockUnchanged write leaves the lock the first edit set.
	if _, err := c.EditFields(ctx, pid, map[string]string{"comment": "fetched"}, false,
		model.Attribution{Source: model.SourceEnrichment, Provider: "itunes"}, model.LockUnchanged.By(nil), model.ForceNone, model.AlbumTarget{}, nil); err != nil {
		t.Fatalf("proxied stamped edit: %v", err)
	}
	prov, err = c.Provenance(ctx, pid)
	if err != nil {
		t.Fatalf("proxied provenance: %v", err)
	}
	var comment *model.FieldProvenance
	for i := range prov {
		if prov[i].Field == "comment" {
			comment = &prov[i]
		}
	}
	if comment == nil || comment.Source != model.SourceEnrichment || comment.Provider != "itunes" || comment.Locked {
		t.Fatalf("comment provenance = %+v, want an unlocked itunes row", comment)
	}
	if prov[0].Field != "artist" || !prov[0].Locked {
		t.Errorf("artist row = %+v, want the earlier lock still standing", prov[0])
	}

	// Play-state mutations round-trip.
	rating := 80
	if _, err := c.SetRating(ctx, "", pid, &rating, nil); err != nil {
		t.Fatalf("proxied rating: %v", err)
	}
	if _, err := c.SetStar(ctx, "", pid, true, nil); err != nil {
		t.Fatalf("proxied star: %v", err)
	}
	st, err := c.PlayState(ctx, "", pid)
	if err != nil {
		t.Fatalf("proxied play state: %v", err)
	}
	if !st.HasRating || st.Rating != 80 || !st.Starred {
		t.Fatalf("play state = %+v, want rating 80 + starred", st)
	}

	// The as-of stamp rides the wire (asOfNs): an unstar recorded far in the past,
	// older than the server-now star just applied, is skipped as a stale replay, so
	// the item stays starred. This exercises the client encode, server decode, and
	// store recorded-time guard end to end.
	oldNS := int64(1_000_000_000) // 1970, older than the server-now star above
	if _, err := c.SetStar(ctx, "", pid, false, &oldNS); err != nil {
		t.Fatalf("proxied stale unstar: %v", err)
	}
	if st, err = c.PlayState(ctx, "", pid); err != nil {
		t.Fatalf("proxied play state after stale unstar: %v", err)
	}
	if !st.Starred {
		t.Fatalf("stale as-of unstar was applied over the wire, want skipped (still starred)")
	}

	// User creation round-trips and is visible in the listing.
	u, err := c.CreateUser(ctx, "Bob")
	if err != nil {
		t.Fatalf("proxied create user: %v", err)
	}
	users, err := c.Users(ctx)
	if err != nil {
		t.Fatalf("proxied users: %v", err)
	}
	if !hasUser(users, u.PID, "Bob") {
		t.Fatalf("users = %+v, want one named Bob", users)
	}
}

// TestServeProxiedCreditsBatch drives set_credits_batch end to end: several credits
// applied as one atomic batch over the wire, one item's two roles arriving as distinct
// result entries, a repeated (item, role) pair refused, and a locked entry either
// failing the batch or being reported as skipped with its role.
func TestServeProxiedCreditsBatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	writeFile(t, filepath.Join(root, "one.mp3"),
		testaudio.BuildMP3WithAudio("One", "Old Artist", "Album", 1, testaudio.AudioWithSeed(1)))
	writeFile(t, filepath.Join(root, "two.mp3"),
		testaudio.BuildMP3WithAudio("Two", "Old Artist", "Album", 2, testaudio.AudioWithSeed(2)))

	lib := openServed(t, ctx, db, root, sock)
	p1 := itemPIDByTitle(t, ctx, lib, "One")
	p2 := itemPIDByTitle(t, ctx, lib, "Two")
	c := dialWhenReady(t, sock)

	items := []proxy.ItemCreditsEdit{
		{ItemPID: string(p1), Role: string(model.RoleArtist), Names: []string{"New Artist"}},
		{ItemPID: string(p1), Role: string(model.RoleComposer), Names: []string{"New Composer"}},
		{ItemPID: string(p2), Role: string(model.RoleArtist), Names: []string{"New Artist"}},
	}
	res, err := c.SetCreditsBatch(ctx, items, false, model.Attribution{}, model.LockOn.By(nil), model.ForceNone, false)
	if err != nil {
		t.Fatalf("proxied credit batch: %v", err)
	}
	if len(res.Edited) != 3 || len(res.Skipped) != 0 {
		t.Fatalf("result = %+v, want all three entries edited", res)
	}
	// The first item was edited under two roles: the wire result names each entry's
	// role and stored names, which a pid list could not tell apart.
	p1Names := map[string][]string{}
	for _, e := range res.Edited {
		if e.ItemPID == string(p1) {
			p1Names[e.Role] = e.Names
		}
	}
	if len(p1Names) != 2 || len(p1Names[string(model.RoleArtist)]) != 1 ||
		len(p1Names[string(model.RoleComposer)]) != 1 || p1Names[string(model.RoleComposer)][0] != "New Composer" {
		t.Fatalf("edited = %+v, want the first item's artist and composer entries distinct with their stored names", res.Edited)
	}
	for _, pid := range []model.PID{p1, p2} {
		if v, err := lib.Get(ctx, pid); err != nil || v.Artist != "New Artist" {
			t.Fatalf("%s artist = %q (err %v), want New Artist", pid, v.Artist, err)
		}
	}

	// A repeated pair is a caller bug, refused before any write.
	if _, err := c.SetCreditsBatch(ctx, []proxy.ItemCreditsEdit{items[0], items[0]},
		false, model.Attribution{}, model.LockOn.By(nil), model.ForceAll, false); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("repeated pair = %v, want CodeInvalid", err)
	}

	// The first batch locked credit.artist, so a second run is refused, and skipLocked
	// reports it instead of failing.
	relock := []proxy.ItemCreditsEdit{
		{ItemPID: string(p1), Role: string(model.RoleArtist), Names: []string{"Another"}},
	}
	if _, err := c.SetCreditsBatch(ctx, relock, false, model.Attribution{}, model.LockOn.By(nil), model.ForceNone, false); !waxerr.Is(err, waxerr.CodeLocked) {
		t.Fatalf("locked entry = %v, want CodeLocked", err)
	}
	res, err = c.SetCreditsBatch(ctx, relock, false, model.Attribution{}, model.LockOn.By(nil), model.ForceNone, true)
	if err != nil {
		t.Fatalf("proxied skip-locked batch: %v", err)
	}
	if len(res.Edited) != 0 || len(res.Skipped) != 1 ||
		res.Skipped[0].ItemPID != string(p1) || res.Skipped[0].Role != string(model.RoleArtist) {
		t.Fatalf("result = %+v, want the locked entry skipped with its role", res)
	}
}

// albumPIDFromFacet returns the pid of the first album entity in the catalog, read
// through the album facet, the same enumeration WaxDeck uses to find one.
func albumPIDFromFacet(t *testing.T, ctx context.Context, lib *waxbin.Library) model.PID {
	t.Helper()
	fr, err := lib.Facet(ctx, query.New(query.EntityItems).Build(), read.GroupAlbum, "", 0, "")
	if err != nil {
		t.Fatalf("album facet: %v", err)
	}
	for _, b := range fr.Buckets {
		if b.EntityPID != "" {
			return b.EntityPID
		}
	}
	t.Fatal("no album entity pid from the album facet")
	return ""
}

// TestServeProxiedEntityStar drives set_entity_star / set_entity_rating end to end: an
// album entity is starred and rated over the wire and read back through the served
// library, and the as-of stamp rides asOfNs so a stale replay is skipped by the recorded
// time guard, the same wire fields and new methods WaxDeck's getStarred2 import uses.
func TestServeProxiedEntityStar(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3("Original", "Old Artist", "Album", 1))

	lib := openServed(t, ctx, db, root, sock)
	albumPID := albumPIDFromFacet(t, ctx, lib)
	c := dialWhenReady(t, sock)

	// Star and rate the album entity over the wire; read back through the served library
	// (entity state has no proxy read method by design, so the read is in-process).
	if _, err := c.SetEntityStar(ctx, "", model.MergeAlbum, albumPID, true, nil); err != nil {
		t.Fatalf("proxied entity star: %v", err)
	}
	rating := 90
	if _, err := c.SetEntityRating(ctx, "", model.MergeAlbum, albumPID, &rating, nil); err != nil {
		t.Fatalf("proxied entity rating: %v", err)
	}
	st, err := lib.EntityPlayState(ctx, "", model.MergeAlbum, albumPID)
	if err != nil {
		t.Fatalf("read entity state: %v", err)
	}
	if !st.Starred || !st.HasRating || st.Rating != 90 {
		t.Fatalf("entity state = %+v, want starred + rating 90", st)
	}

	// The as-of stamp rides asOfNs: an unstar recorded far in the past (older than the
	// server-now star above) is skipped as a stale replay, so the album stays starred.
	// This exercises the client encode, server decode, and store guard end to end.
	oldNS := int64(1_000_000_000) // 1970
	if _, err := c.SetEntityStar(ctx, "", model.MergeAlbum, albumPID, false, &oldNS); err != nil {
		t.Fatalf("proxied stale entity unstar: %v", err)
	}
	if st, err = lib.EntityPlayState(ctx, "", model.MergeAlbum, albumPID); err != nil {
		t.Fatalf("read entity state after stale unstar: %v", err)
	}
	if !st.Starred {
		t.Fatalf("stale as-of entity unstar was applied over the wire (state %+v), want skipped", st)
	}
}

// TestServeProxiedRecordedTime drives the two playback writes' as-of stamp over the
// wire: a recorded play time lands on last_played_at and a recorded checkpoint on
// last_progress_at, which is what the protocol bump to 18 protects.
func TestServeProxiedRecordedTime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3("Original", "Old Artist", "Album", 1))

	lib := openServed(t, ctx, db, root, sock)
	pid := itemPIDByTitle(t, ctx, lib, "Original")
	c := dialWhenReady(t, sock)

	played := int64(1_600_000_000_000_000_000)
	if err := c.MarkPlayed(ctx, "", pid, true, &played); err != nil {
		t.Fatalf("proxied mark_played: %v", err)
	}
	progress := played + 1_000_000_000
	if err := c.SetProgress(ctx, "", pid, 5000, &progress); err != nil {
		t.Fatalf("proxied set_progress: %v", err)
	}
	st, err := c.PlayState(ctx, "", pid)
	if err != nil {
		t.Fatal(err)
	}
	if st.PlayCount != 1 || !st.Finished || st.LastPlayedAt != played || st.PositionMS != 5000 || st.LastProgressAt != progress {
		t.Errorf("state over the wire = %+v, want the play at %d and the checkpoint at %d", st, played, progress)
	}

	// The listening log takes the same recorded time: a session logged at the play's
	// start lands in that year's review, not the current one.
	sess, err := c.RecordSession(ctx, "", pid, "test", played, 0, 240000)
	if err != nil {
		t.Fatalf("proxied record_session: %v", err)
	}
	if sess == "" {
		t.Fatal("proxied record_session returned no session pid")
	}
	yr, err := lib.YearInReview(ctx, "", time.Unix(0, played).UTC().Year(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if yr.Sessions != 1 || yr.MinutesPlayed != 4 {
		t.Errorf("year in review over the wire = %d sessions, %d minutes; want 1 session, 4 minutes", yr.Sessions, yr.MinutesPlayed)
	}
}

// TestServeProxiedChangedBool drives the changed bool of the star/rating methods and
// set_played over the wire: a real flip reports true, an immediate value-identical
// repeat reports false, for both the item and the entity twins. It also pins why the
// protocol version
// had to move: a version-4 frame carries no result payload, which would decode as
// changed=false and make every proxied write look like a no-op, so the server must refuse
// it outright rather than answer it.
func TestServeProxiedChangedBool(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3("Original", "Old Artist", "Album", 1))

	lib := openServed(t, ctx, db, root, sock)
	pid := itemPIDByTitle(t, ctx, lib, "Original")
	c := dialWhenReady(t, sock)

	rating := 80
	if changed, err := c.SetRating(ctx, "", pid, &rating, nil); err != nil || !changed {
		t.Fatalf("first proxied rating: changed=%v err=%v, want true", changed, err)
	}
	if changed, err := c.SetRating(ctx, "", pid, &rating, nil); err != nil || changed {
		t.Fatalf("identical proxied re-rate: changed=%v err=%v, want false", changed, err)
	}
	if changed, err := c.SetStar(ctx, "", pid, true, nil); err != nil || !changed {
		t.Fatalf("first proxied star: changed=%v err=%v, want true", changed, err)
	}
	if changed, err := c.SetStar(ctx, "", pid, true, nil); err != nil || changed {
		t.Fatalf("proxied re-star: changed=%v err=%v, want false", changed, err)
	}

	// set_played returns the same payload, so it rides the same assertion.
	if changed, err := c.SetPlayed(ctx, "", pid, true, true, nil, nil); err != nil || !changed {
		t.Fatalf("first proxied set_played: changed=%v err=%v, want true", changed, err)
	}
	if changed, err := c.SetPlayed(ctx, "", pid, true, true, nil, nil); err != nil || changed {
		t.Fatalf("identical proxied set_played: changed=%v err=%v, want false", changed, err)
	}

	albumPID := albumPIDFromFacet(t, ctx, lib)
	if changed, err := c.SetEntityStar(ctx, "", model.MergeAlbum, albumPID, true, nil); err != nil || !changed {
		t.Fatalf("first proxied entity star: changed=%v err=%v, want true", changed, err)
	}
	if changed, err := c.SetEntityStar(ctx, "", model.MergeAlbum, albumPID, true, nil); err != nil || changed {
		t.Fatalf("proxied entity re-star: changed=%v err=%v, want false", changed, err)
	}
	if changed, err := c.SetEntityRating(ctx, "", model.MergeAlbum, albumPID, &rating, nil); err != nil || !changed {
		t.Fatalf("first proxied entity rating: changed=%v err=%v, want true", changed, err)
	}
	if changed, err := c.SetEntityRating(ctx, "", model.MergeAlbum, albumPID, &rating, nil); err != nil || changed {
		t.Fatalf("identical proxied entity re-rate: changed=%v err=%v, want false", changed, err)
	}

	// A hand-built version-4 set_star frame: refused with a typed error, so a client
	// speaking the older protocol gets a distinct failure instead of a silent false.
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("raw dial: %v", err)
	}
	defer conn.Close()
	frame := fmt.Sprintf(`{"v":4,"method":%q,"params":{"userPid":"","itemPid":%q,"starred":false}}`+"\n",
		proxy.MethodSetStar, pid)
	if _, err := conn.Write([]byte(frame)); err != nil {
		t.Fatalf("raw write: %v", err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("raw read: %v", err)
	}
	var resp struct {
		OK    bool `json:"ok"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		t.Fatalf("unmarshal %q: %v", line, err)
	}
	if resp.OK || resp.Error.Code != string(waxerr.CodeInvalid) {
		t.Fatalf("v4 set_star response = %+v, want a CodeInvalid rejection", resp)
	}
	// The refused frame must not have unstarred the item.
	if st, err := c.PlayState(ctx, "", pid); err != nil || !st.Starred {
		t.Fatalf("play state after the refused v4 unstar = %+v (err %v), want still starred", st, err)
	}
}

// TestServeProxiedMarkMissing drives mark_missing over the wire, which is the point
// of proxying it at all: the server holds the write lock, so a client that finds a
// vanished file has no other way to tell the catalog while `waxbin serve` is up. The
// verification runs on the server's filesystem, so the refusal travels too.
func TestServeProxiedMarkMissing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	path := filepath.Join(root, "song.mp3")
	writeFile(t, path, testaudio.BuildMP3("Original", "Old Artist", "Album", 1))

	lib := openServed(t, ctx, db, root, sock)
	pid := itemPIDByTitle(t, ctx, lib, "Original")
	c := dialWhenReady(t, sock)

	outcome, err := c.MarkMissing(ctx, pid, false)
	if err != nil {
		t.Fatalf("proxied mark with the file present: %v", err)
	}
	if outcome != model.OutcomeFilesPresent {
		t.Fatalf("outcome = %q, want files-present", outcome)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if outcome, err = c.MarkMissing(ctx, pid, false); err != nil || outcome != model.OutcomeMarked {
		t.Fatalf("proxied mark after deletion = %q (err %v), want marked", outcome, err)
	}
	if st := stateOf(t, ctx, lib, pid); st != model.StateMissing {
		t.Fatalf("state = %q, want missing", st)
	}
	if outcome, err = c.MarkMissing(ctx, pid, true); err != nil || outcome != model.OutcomeAlreadyMissing {
		t.Fatalf("proxied forced re-mark = %q (err %v), want already-missing", outcome, err)
	}
}

// TestServeProxiedSmartPlaylistSetRule drives playlist_set_rule end to end: the
// rule is replaced under the same pid, membership follows on the next read, and a
// bad rule keeps its CodeInvalid class across the wire.
func TestServeProxiedSmartPlaylistSetRule(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3("Original", "Old Artist", "Album", 1))

	lib := openServed(t, ctx, db, root, sock)
	c := dialWhenReady(t, sock)

	// A rule matching nothing, replaced over the socket by one matching the
	// scanned track.
	empty := query.New(query.EntityItems).Where("title", query.OpContains, "Nothing").Build()
	pid, err := lib.Playlists().CreateSmart(ctx, "Mix", "", "", "", empty)
	if err != nil {
		t.Fatalf("create smart: %v", err)
	}
	if items, err := lib.Playlists().Items(ctx, pid, ""); err != nil || len(items) != 0 {
		t.Fatalf("initial membership = %d items (err %v), want 0", len(items), err)
	}

	match := query.New(query.EntityItems).Where("title", query.OpContains, "Origin").Build()
	doc, err := query.MarshalRule(match)
	if err != nil {
		t.Fatalf("marshal rule: %v", err)
	}
	if err := c.PlaylistSetRule(ctx, pid, doc); err != nil {
		t.Fatalf("proxied set-rule: %v", err)
	}
	items, err := lib.Playlists().Items(ctx, pid, "")
	if err != nil || len(items) != 1 || items[0].Title != "Original" {
		t.Fatalf("membership after proxied set-rule = %v (err %v), want [Original] under the same pid", items, err)
	}

	// A rule the store rejects keeps its class across the wire.
	bad, err := query.MarshalRule(query.New(query.EntityItems).Where("bogus", query.OpIs, "x").Build())
	if err != nil {
		t.Fatalf("marshal bad rule: %v", err)
	}
	if err := c.PlaylistSetRule(ctx, pid, bad); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("proxied bad rule err = %v, want CodeInvalid", err)
	}
}

// TestServeProxiedPlaylistDescription: a description travels on a proxied create of
// either kind and on an import, playlist_set_description replaces and clears it, and a
// description the store refuses keeps its class across the wire with nothing written.
func TestServeProxiedPlaylistDescription(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	song := filepath.Join(root, "song.mp3")
	writeFile(t, song, testaudio.BuildMP3("Original", "Old Artist", "Album", 1))

	lib := openServed(t, ctx, db, root, sock)
	c := dialWhenReady(t, sock)
	describedAs := func(pid model.PID, want string) {
		t.Helper()
		if pl, err := lib.Playlists().Get(ctx, pid); err != nil || pl.Description != want {
			t.Errorf("playlist %s = %+v (err %v), want description %q", pid, pl, err, want)
		}
	}

	static, err := c.PlaylistCreate(ctx, "Mix", "For the drive", "", "", nil)
	if err != nil {
		t.Fatalf("proxied create: %v", err)
	}
	describedAs(static, "For the drive")
	doc, err := query.MarshalRule(query.New(query.EntityItems).Where("title", query.OpContains, "Origin").Build())
	if err != nil {
		t.Fatalf("marshal rule: %v", err)
	}
	smart, err := c.PlaylistCreate(ctx, "Smart", "Rules\nall the way", "", "", doc)
	if err != nil {
		t.Fatalf("proxied smart create: %v", err)
	}
	describedAs(smart, "Rules\nall the way")
	res, err := c.PlaylistImportM3U8(ctx, "Imported", "From a file", "", "", []byte(song+"\n"))
	if err != nil {
		t.Fatalf("proxied import: %v", err)
	}
	describedAs(model.PID(res.PlaylistPID), "From a file")

	if err := c.PlaylistSetDescription(ctx, static, "Rewritten"); err != nil {
		t.Fatalf("proxied set description: %v", err)
	}
	describedAs(static, "Rewritten")
	if err := c.PlaylistSetDescription(ctx, static, ""); err != nil {
		t.Fatalf("proxied clear: %v", err)
	}
	describedAs(static, "")

	if err := c.PlaylistSetDescription(ctx, smart, "a\tb"); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("proxied set of a tab: err = %v, want CodeInvalid", err)
	}
	describedAs(smart, "Rules\nall the way")
	if _, err := c.PlaylistCreate(ctx, "Bad", "a\u202eb", "", "", nil); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("proxied create with an override: err = %v, want CodeInvalid", err)
	}
	if _, err := c.PlaylistImportM3U8(ctx, "Bad", "a\x00b", "", "", []byte(song+"\n")); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("proxied import with a NUL: err = %v, want CodeInvalid", err)
	}
	if pls, err := lib.Playlists().List(ctx, ""); err != nil || len(pls) != 3 {
		t.Errorf("playlists = %d (err %v), want the three described ones", len(pls), err)
	}
	if err := c.PlaylistSetDescription(ctx, "nope", "x"); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("proxied set on an unknown playlist: err = %v, want CodeNotFound", err)
	}
}

// TestServeProxiedPlaylistArt drives set_entity_art for a playlist over the socket:
// the entity type rides the existing wire field (no new method, no version bump), the
// cover resolves at the playlist's own level through the served library, and the
// ArtHash projection follows. This is the surface WaxDeck serves a synced playlist's
// cover from.
func TestServeProxiedPlaylistArt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)

	// A playlist cover needs no catalog behind it, so this one skips the scan.
	lib := openServedRW(t, ctx, db, t.TempDir(), sock)
	pid, err := lib.Playlists().CreateStatic(ctx, "Mix", "", "", "")
	if err != nil {
		t.Fatalf("create playlist: %v", err)
	}
	c := dialWhenReady(t, sock)

	cover := coverPNG(t)
	// Write-back is on to prove a playlist has no on-disk fan-out to fail at: there is
	// no file behind a playlist, so the flag is a clean no-op rather than an error.
	res, err := c.SetEntityArt(ctx, model.ArtPlaylist, pid, model.ArtRoleFront, cover, "",
		model.Attribution{}, model.LockOff.By(nil), model.ForceNone, true)
	if err != nil {
		t.Fatalf("proxied playlist art: %v", err)
	}
	if len(res.WriteBackFailures) != 0 {
		t.Fatalf("write-back failures for a playlist cover: %+v, want none", res.WriteBackFailures)
	}

	blob, err := lib.ResolveArt(ctx, model.EntityRef{Type: model.ArtPlaylist, PID: pid}, model.ArtRoleFront, 0)
	if err != nil {
		t.Fatalf("resolve playlist art: %v", err)
	}
	if blob.Level != model.ArtPlaylist || len(blob.Bytes) != len(cover) {
		t.Fatalf("resolved = %d bytes at level %s, want the %d-byte cover at level playlist",
			len(blob.Bytes), blob.Level, len(cover))
	}
	pl, err := lib.Playlists().Get(ctx, pid)
	if err != nil || pl.ArtHash != blob.SourceHash {
		t.Fatalf("playlist = %+v (err %v), want the cover's hash %s after the proxied cover set", pl, err, blob.SourceHash)
	}
}

// TestServeProxiedArtAttribution drives a stamped cover over the socket, which is the
// path an embedder's "enrich now" takes: the source, provider and fetch URL it supplies
// reach the stored mapping instead of arriving as a hand-set cover, and a lock
// instruction of "leave it alone" leaves the pin the entity already carries standing.
func TestServeProxiedArtAttribution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)

	lib := openServedRW(t, ctx, db, t.TempDir(), sock)
	pid, err := lib.Playlists().CreateStatic(ctx, "Mosaic", "", "", "")
	if err != nil {
		t.Fatalf("create playlist: %v", err)
	}
	c := dialWhenReady(t, sock)

	const url = "https://itunes.example/mosaic.png"
	attr := model.Attribution{Source: model.SourceEnrichment, Provider: "itunes", SourceURL: url}
	if _, err := c.SetEntityArt(ctx, model.ArtPlaylist, pid, model.ArtRoleFront, coverPNG(t), "",
		attr, model.LockOn.By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("proxied stamped cover: %v", err)
	}
	roles, err := lib.ArtRoles(ctx, model.EntityRef{Type: model.ArtPlaylist, PID: pid})
	if err != nil {
		t.Fatalf("art roles: %v", err)
	}
	if len(roles) != 1 || roles[0].Source != model.SourceEnrichment ||
		roles[0].Provider != "itunes" || roles[0].SourceURL != url || !roles[0].Locked {
		t.Fatalf("front slot = %+v, want a locked itunes cover", roles)
	}

	// A later write that says nothing about the lock leaves it standing, where before it
	// had to read the lock and pass it back with force set.
	if _, err := c.SetEntityArt(ctx, model.ArtPlaylist, pid, model.ArtRoleFront, coverPNG(t), "",
		model.Attribution{}, model.LockUnchanged.By(nil), model.ForceAll, false); err != nil {
		t.Fatalf("proxied forced cover: %v", err)
	}
	locked, err := lib.ArtLocked(ctx, model.ArtPlaylist, pid, model.ArtRoleFront)
	if err != nil || !locked {
		t.Fatalf("locked after a forced proxied set = %v (err %v), want the lock still standing", locked, err)
	}

	// An unknown lock instruction is refused at the boundary, the way an art role is.
	// The client passes the value through untouched, so this is what a non-Go client
	// sending nonsense looks like.
	if _, err := c.SetEntityArt(ctx, model.ArtPlaylist, pid, model.ArtRoleFront, coverPNG(t), "",
		model.Attribution{}, model.LockChange("yes").By(nil), model.ForceAll, false); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("unknown wire lock = %v, want CodeInvalid", err)
	}

	// A per-role lock over the socket: the back slot takes a row of its own and gives it
	// back, and the front's own lock is untouched by the round trip. The row is what is
	// read here rather than ArtLocked, which reports the effective lock and so answers
	// true for every role while the front's whole-entity lock stands.
	hasBackLock := func() bool {
		t.Helper()
		roles, err := lib.ArtRoles(ctx, model.EntityRef{Type: model.ArtPlaylist, PID: pid})
		if err != nil {
			t.Fatalf("art roles: %v", err)
		}
		for _, r := range roles {
			if r.Role == model.ArtRoleBack && r.Locked {
				return true
			}
		}
		return false
	}
	if _, err := c.SetArtLock(ctx, model.ArtPlaylist, pid, model.ArtRoleBack, true, model.Attribution{}); err != nil {
		t.Fatalf("proxied back lock: %v", err)
	}
	if !hasBackLock() {
		t.Error("the proxied back lock wrote no locked back slot")
	}
	if _, err := c.SetArtLock(ctx, model.ArtPlaylist, pid, model.ArtRoleBack, false, model.Attribution{}); err != nil {
		t.Fatalf("proxied back unlock: %v", err)
	}
	if hasBackLock() {
		t.Error("the proxied back unlock left the back lock standing")
	}
	if locked, err := lib.ArtLocked(ctx, model.ArtPlaylist, pid, model.ArtRoleFront); err != nil || !locked {
		t.Errorf("front lock after the back round trip = %v (err %v), want it standing", locked, err)
	}
}

// TestServeArtLockRefusesExplicitFrontRole: the front cover has one lock and one home,
// so the wire refuses a role that spells "front" out and points at the omitted form.
// Our own client normalizes, so this is what a non-Go client assembling the frame by
// hand meets; the omitted role still means front and still works.
func TestServeArtLockRefusesExplicitFrontRole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)

	lib := openServedRW(t, ctx, db, t.TempDir(), sock)
	pid, err := lib.Playlists().CreateStatic(ctx, "Pinned", "", "", "")
	if err != nil {
		t.Fatalf("create playlist: %v", err)
	}
	dialWhenReady(t, sock)

	lockFrame := func(role string) (code, message string) {
		t.Helper()
		params := fmt.Sprintf(`{"entityType":%q,"entityPid":%q,"lock":true}`,
			string(model.ArtPlaylist), string(pid))
		if role != "" {
			params = fmt.Sprintf(`{"entityType":%q,"entityPid":%q,"role":%q,"lock":true}`,
				string(model.ArtPlaylist), string(pid), role)
		}
		return rawFrame(t, sock, fmt.Sprintf(`{"v":%d,"method":%q,"params":%s}`+"\n",
			proxy.ProtocolVersion, proxy.MethodSetArtLock, params))
	}

	code, message := lockFrame("front")
	if code != string(waxerr.CodeInvalid) {
		t.Fatalf("explicit front role on the wire = %q, want CodeInvalid", code)
	}
	if !strings.Contains(message, "omit role") {
		t.Errorf("refusal = %q, want it to point at the omitted form", message)
	}
	if locked, lerr := lib.ArtLocked(ctx, model.ArtPlaylist, pid, model.ArtRoleFront); lerr != nil || locked {
		t.Errorf("the refused call still wrote a lock (%v, err %v)", locked, lerr)
	}
	// An unknown role is refused the same way, and the omitted role still locks the
	// front the way it did before roles existed.
	if code, _ := lockFrame("sleeve"); code != string(waxerr.CodeInvalid) {
		t.Errorf("unknown wire role = %q, want CodeInvalid", code)
	}
	if code, message := lockFrame(""); code != "" {
		t.Fatalf("omitted role = %q/%q, want it to succeed", code, message)
	}
	if locked, lerr := lib.ArtLocked(ctx, model.ArtPlaylist, pid, model.ArtRoleFront); lerr != nil || !locked {
		t.Errorf("front lock after the omitted-role call = %v (err %v), want true", locked, lerr)
	}
}

// rawFrame writes one hand-built request frame to the server socket and returns the
// response's error code and message (both empty on success). It is how a frame no Go
// client would assemble gets tested, the way the version-4 set_star frame above is.
func rawFrame(t *testing.T, sock, frame string) (code, message string) {
	t.Helper()
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("raw dial: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(frame)); err != nil {
		t.Fatalf("raw write: %v", err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("raw read: %v", err)
	}
	var resp struct {
		OK    bool `json:"ok"`
		Error struct {
			Code string `json:"code"`
			Msg  string `json:"msg"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		t.Fatalf("unmarshal %q: %v", line, err)
	}
	return resp.Error.Code, resp.Error.Msg
}

// TestServeProxiedArtFormatAndGeneratedSource drives the two v13 additions over the
// socket. A cover whose bytes no decoder here recognizes reaches the store under the
// media type the client fetched it with, instead of being refused as unrecognized, and
// a composed cover reports itself as generated rather than as one a hand chose.
func TestServeProxiedArtFormatAndGeneratedSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)

	root := t.TempDir()
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3("Song", "Artist", "Album", 1))
	lib := openServedRW(t, ctx, db, root, sock)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid, err := lib.Playlists().CreateStatic(ctx, "Composed", "", "", "")
	if err != nil {
		t.Fatalf("create playlist: %v", err)
	}
	c := dialWhenReady(t, sock)

	exotic := append([]byte("\x00exotic"), make([]byte, 60)...)
	if _, err := c.SetEntityArt(ctx, model.ArtPlaylist, pid, model.ArtRoleFront, exotic,
		"image/jxl; charset=binary", model.Attribution{Source: model.SourceGenerated},
		model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("proxied generated exotic cover: %v", err)
	}
	roles, err := lib.ArtRoles(ctx, model.EntityRef{Type: model.ArtPlaylist, PID: pid})
	if err != nil {
		t.Fatalf("art roles: %v", err)
	}
	if len(roles) != 1 || roles[0].Format != "jxl" || roles[0].Source != model.SourceGenerated {
		t.Fatalf("front slot = %+v, want a jxl cover sourced generated", roles)
	}

	// Without the hint the same bytes are still refused, so the field is doing the work
	// rather than the refusal having been dropped.
	other := append([]byte("\x00exotic"), make([]byte, 61)...)
	if _, err := c.SetEntityArt(ctx, model.ArtPlaylist, pid, model.ArtRoleBack, other, "",
		model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone, false); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("unnamed unreadable cover over the wire = %v, want CodeInvalid", err)
	}

	// set_item_art carries the field too, and nothing else observed it reaching the
	// store, so a handler wiring Format to the wrong params field would stay green.
	track := itemPIDByTitle(t, ctx, lib, "Song")
	if _, err := c.SetItemArt(ctx, track, model.ArtRoleBack, append([]byte("\x00exotic"), make([]byte, 62)...),
		"jxl", model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("proxied item cover with a format hint: %v", err)
	}
	itemRoles, err := lib.ArtRoles(ctx, model.EntityRef{Type: model.ArtTrack, PID: track})
	if err != nil {
		t.Fatalf("item art roles: %v", err)
	}
	found := false
	for _, r := range itemRoles {
		if r.Role == model.ArtRoleBack {
			found = r.Format == "jxl"
		}
	}
	if !found {
		t.Errorf("item back slot = %+v, want a jxl cover", itemRoles)
	}
}

// TestServeProxiedTranscript drives put_transcript and fetch_transcript over the
// socket: a supplied body is validated and reduced server-side, a fetch error
// keeps its class across the wire, and the stored transcript reads back through
// the server's own library.
func TestServeProxiedTranscript(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)

	lib := openServedRW(t, ctx, db, root, sock)
	show, err := lib.Podcasts().AddManual(ctx, "Proxied", podcast.ManualOptions{})
	if err != nil {
		t.Fatalf("add manual show: %v", err)
	}
	res, err := lib.Podcasts().AddEpisode(ctx, show.PID, model.FeedEpisode{Title: "Ep", GUID: "g1"}, true)
	if err != nil {
		t.Fatalf("add episode: %v", err)
	}
	ep := res.EpisodePID
	c := dialWhenReady(t, sock)

	srt := "1\n00:00:01,000 --> 00:00:04,000\nproxied transcript words\n"
	if err := c.PutTranscript(ctx, ep, "srt", []byte(srt), "https://h/t.srt"); err != nil {
		t.Fatalf("proxied put_transcript: %v", err)
	}
	tr, err := lib.Podcasts().Transcript(ctx, ep)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	if tr.Format != "srt" || tr.SourceURL != "https://h/t.srt" {
		t.Fatalf("transcript meta = %+v", tr)
	}
	// The reduction ran server-side: cue timecodes are gone, the words are there.
	if strings.Contains(tr.Body, "-->") || !strings.Contains(tr.Body, "proxied transcript words") {
		t.Fatalf("proxied body not reduced: %q", tr.Body)
	}

	// Validation errors keep their class across the wire.
	if err := c.PutTranscript(ctx, ep, "docx", []byte("x"), ""); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("proxied bad format = %v, want CodeInvalid", err)
	}
	// fetch_transcript on an episode with no declared URL: CodeInvalid, not a
	// transport failure (the fetch would run in the server process).
	if err := c.FetchTranscript(ctx, ep); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("proxied no-url fetch = %v, want CodeInvalid", err)
	}
}

// TestServeProxiedFetchChapters drives fetch_chapters over the socket: the fetch runs in
// the server process and the chapters land in its catalog, and an episode declaring none
// keeps its class across the wire.
func TestServeProxiedFetchChapters(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	doc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json+chapters")
		_, _ = io.WriteString(w, `{"version":"1.2.0","chapters":[{"startTime":0,"title":"Open"},{"startTime":30,"title":"Close"}]}`)
	}))
	t.Cleanup(doc.Close)
	sock := testsock.Path(t)
	lib := openServedRW(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir(), sock)
	show, err := lib.Podcasts().AddManual(ctx, "Proxied", podcast.ManualOptions{})
	if err != nil {
		t.Fatalf("add manual show: %v", err)
	}
	with, err := lib.Podcasts().AddEpisode(ctx, show.PID, model.FeedEpisode{Title: "With", GUID: "g1", ChaptersURL: doc.URL + "/c.json"}, true)
	if err != nil {
		t.Fatalf("add episode: %v", err)
	}
	without, err := lib.Podcasts().AddEpisode(ctx, show.PID, model.FeedEpisode{Title: "Without", GUID: "g2"}, true)
	if err != nil {
		t.Fatalf("add episode: %v", err)
	}
	c := dialWhenReady(t, sock)
	if err := c.FetchChapters(ctx, with.EpisodePID); err != nil {
		t.Fatalf("proxied fetch_chapters: %v", err)
	}
	d, err := lib.Podcasts().Episode(ctx, with.EpisodePID)
	if err != nil || len(d.Chapters) != 2 || d.Chapters[1].Title != "Close" {
		t.Fatalf("chapters after the proxied fetch = %+v (err %v), want Open and Close", d, err)
	}
	if err := c.FetchChapters(ctx, without.EpisodePID); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("proxied fetch for an episode declaring none = %v, want CodeInvalid", err)
	}
}

// TestServeProxiedRefreshCover drives refresh_cover over the socket: the server fetches the
// show's image and answers whether the cover changed, and a locked cover keeps its class.
func TestServeProxiedRefreshCover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var picture atomic.Value
	picture.Store(solidPNG(t, color.RGBA{R: 200, A: 255}))
	var base string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/art.png" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(picture.Load().([]byte))
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = io.WriteString(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Show</title><image><url>`+base+`/art.png</url></image>
<item><title>One</title><guid>one</guid></item></channel></rss>`)
	}))
	t.Cleanup(srv.Close)
	base = srv.URL
	sock := testsock.Path(t)
	lib := openServedRW(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir(), sock)
	show, err := lib.Podcasts().Add(ctx, srv.URL+"/feed.xml", podcast.AddOptions{})
	if err != nil || show.ArtHash == "" {
		t.Fatalf("add = %+v (err %v), want a covered show", show, err)
	}
	c := dialWhenReady(t, sock)
	if changed, err := c.RefreshCover(ctx, show.PID); err != nil || changed {
		t.Fatalf("the same picture = changed %t (err %v), want no change", changed, err)
	}
	picture.Store(solidPNG(t, color.RGBA{G: 200, A: 255}))
	if changed, err := c.RefreshCover(ctx, show.PID); err != nil || !changed {
		t.Fatalf("another picture = changed %t (err %v), want a change", changed, err)
	}
	if got, err := lib.Podcasts().Get(ctx, show.PID); err != nil || got.ArtHash == show.ArtHash {
		t.Fatalf("the server's show still draws %s (err %v)", got.ArtHash, err)
	}
	if _, err := lib.SetArtLock(ctx, model.ArtPodcast, show.PID, model.ArtRoleFront, true, waxbin.LockOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RefreshCover(ctx, show.PID); !waxerr.Is(err, waxerr.CodeLocked) {
		t.Fatalf("a locked cover = %v, want CodeLocked", err)
	}
}

// TestServeProxiedAddRoot drives add_root over the socket: the root lands in the
// server's catalog (the process that scans), a proxied run_scan catalogs a file
// under it, and a validation failure keeps its class across the wire.
func TestServeProxiedAddRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rootA := t.TempDir()
	rootB := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	writeFile(t, filepath.Join(rootB, "late.mp3"), testaudio.BuildMP3("Proxied Late", "Adder", "Runtime", 1))

	lib := openServedRW(t, ctx, db, rootA, sock)
	c := dialWhenReady(t, sock)

	added, err := c.AddRoot(ctx, proxy.AddRootParams{Path: rootB, Mode: "managed"})
	if err != nil {
		t.Fatalf("proxied add_root: %v", err)
	}
	if added.PID == "" || added.DisplayRoot != rootB || added.Mode != model.ModeManaged {
		t.Fatalf("proxied add_root row = %+v, want a managed row at %s", added, rootB)
	}
	// The server's own library sees it.
	if libs, err := lib.Libraries(ctx); err != nil || len(libs) != 2 {
		t.Fatalf("server libraries = %d (err %v), want 2", len(libs), err)
	}

	// A proxied scan (run in the server process) catalogs the new root's file.
	jobPID, err := c.RunScan(ctx, proxy.ScanParams{})
	if err != nil {
		t.Fatalf("run_scan after add_root: %v", err)
	}
	waitForJobDone(t, ctx, lib, jobPID)
	items, err := lib.Query(ctx, query.New(query.EntityItems).
		Where("title", query.OpIs, "Proxied Late").Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("track under the proxied-added root: err=%v len=%d, want 1", err, len(items))
	}

	// Validation runs server-side and keeps its class on the wire.
	if _, err := c.AddRoot(ctx, proxy.AddRootParams{Path: filepath.Join(rootA, "sub"), Mode: "managed"}); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("proxied overlapping add_root = %v, want CodeInvalid", err)
	}
}

// TestServeProxiedDetach drives the detach mutator through the socket while the server
// holds the write lock: the member moves onto its heuristic album and, because the
// write-back flag crossed the wire, its file loses the release tags that would put it
// back on the next rescan.
func TestServeProxiedDetach(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	const relMBID = "16161616-1616-1616-1616-161616161616"
	for i, title := range []string{"One", "Two"} {
		writeFile(t, filepath.Join(root, fmt.Sprintf("0%d.mp3", i+1)), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: title, Artist: "Alpha", AlbumArtist: "Alpha", Album: "Both", Track: i + 1,
			Audio: testaudio.AudioWithSeed(byte(i + 1)),
			TXXX:  []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: relMBID}},
		}))
	}

	lib := openServed(t, ctx, db, root, sock)
	pid := itemPIDByTitle(t, ctx, lib, "One")
	c := dialWhenReady(t, sock)

	res, err := c.Detach(ctx, pid, true)
	if err != nil {
		t.Fatalf("proxied detach: %v", err)
	}
	if len(res.WriteBackFailures) != 0 {
		t.Fatalf("unexpected write-back failures: %+v", res.WriteBackFailures)
	}
	if res.OldAlbumPID == "" || res.NewAlbumPID == "" || res.OldAlbumPID == res.NewAlbumPID {
		t.Fatalf("detach result = %+v, want the member on a different album", res)
	}
	after := catalogScalar[string](t, ctx, db,
		`SELECT al.pid FROM album al JOIN track t ON t.album_id = al.id
			JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?`, string(pid))
	if after != res.NewAlbumPID {
		t.Errorf("catalog album = %q, want the reported %q", after, res.NewAlbumPID)
	}
	fm, err := meta.NewReader().Read(ctx, filepath.Join(root, "01.mp3"))
	if err != nil {
		t.Fatalf("read the detached file: %v", err)
	}
	if fm.Tags.MBReleaseID != "" {
		t.Errorf("detached file still carries release id %q, want the write-back to have stripped it", fm.Tags.MBReleaseID)
	}
}

// TestServeProxiedError checks a domain error keeps its code across the proxy: a
// locked field edited without force returns CodeLocked, so the CLI exit code is the
// same as a local edit.
func TestServeProxiedError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3("Original", "Old Artist", "Album", 1))

	lib := openServed(t, ctx, db, root, sock)
	pid := itemPIDByTitle(t, ctx, lib, "Original")
	c := dialWhenReady(t, sock)

	// Lock the field, then a non-force edit of it must be refused with CodeLocked.
	if err := c.Lock(ctx, pid, model.Attribution{}, []string{"artist"}); err != nil {
		t.Fatalf("proxied lock: %v", err)
	}
	_, err := c.EditFields(ctx, pid, map[string]string{"artist": "Nope"}, false,
		model.Attribution{}, model.LockOff.By(nil), model.ForceNone, model.AlbumTarget{}, nil)
	if !waxerr.Is(err, waxerr.CodeLocked) {
		t.Fatalf("edit of a locked field = %v, want CodeLocked", err)
	}
}

// TestMaintenanceHandoffReopen drives the hand-off a foreground command takes from a
// running server: the server announces the suspend and the reopen to its host, the
// reopen lands the catalog row at the head of the feed, DataVersion moves even when
// nothing was written, and a proxied request waits for the host's reopen hook.
func TestMaintenanceHandoffReopen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3("Original", "Old Artist", "Album", 1))

	type reopened struct {
		seq, head int64
		err       error
	}
	var (
		lib      *waxbin.Library
		suspends atomic.Int32
		block    atomic.Bool
	)
	reopens := make(chan reopened, 4)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath:    db,
		Roots:     []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		IPCSocket: sock,
		OnSuspend: func(context.Context) { suspends.Add(1) },
		OnReopen: func(ctx context.Context, ev waxbin.ReopenEvent) {
			head, err := lib.LatestChangeSeq(ctx)
			if _, uerr := lib.Users(ctx); uerr != nil {
				err = uerr
			}
			reopens <- reopened{ev.Seq, head, err}
			if block.Load() {
				entered <- struct{}{}
				<-release
			}
		},
	})
	if err != nil {
		t.Fatalf("open served library: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		_ = lib.Close()
		t.Fatalf("scan: %v", err)
	}
	serveLib(t, ctx, lib, sock)
	c := dialWhenReady(t, sock)
	expectReopen := func(step string) {
		t.Helper()
		select {
		case r := <-reopens:
			if r.err != nil || r.seq == 0 || r.seq != r.head {
				t.Fatalf("%s: reopen hook saw seq %d, head %d (err %v), want the head read inside the hook", step, r.seq, r.head, r.err)
			}
		default:
			t.Fatalf("%s: the reopen hook did not fire", step)
		}
		if len(reopens) != 0 {
			t.Fatalf("%s: the reopen hook fired more than once", step)
		}
	}

	dvBefore, err := lib.DataVersion(ctx)
	if err != nil {
		t.Fatalf("data version: %v", err)
	}

	// Hand off: the server tells its host, then closes and releases the lock.
	if err := c.MaintenanceBegin(ctx); err != nil {
		t.Fatalf("maintenance begin: %v", err)
	}
	if n := suspends.Load(); n != 1 {
		t.Fatalf("suspend hook fired %d times before the foreground open, want once", n)
	}
	// Between the hooks the host's own calls are refused alike, reads included.
	if _, err := lib.Users(ctx); !waxerr.Is(err, waxerr.CodeUnsupported) {
		t.Errorf("a read during the hand-off: err %v, want CodeUnsupported", err)
	}
	if _, err := lib.DataVersion(ctx); !waxerr.Is(err, waxerr.CodeUnsupported) {
		t.Errorf("data version during the hand-off: err %v, want CodeUnsupported", err)
	}

	// A direct read-write open now succeeds, proving the lock was released.
	lib2, err := openSeeded(t, ctx, waxbin.Options{
		DBPath: db,
		Roots:  []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("direct open during maintenance should succeed: %v", err)
	}
	if _, err := lib2.CreateUser(ctx, "ViaMaintenance"); err != nil {
		_ = lib2.Close()
		t.Fatalf("foreground mutation: %v", err)
	}
	if err := lib2.Close(); err != nil { // release the lock
		t.Fatalf("close foreground lib: %v", err)
	}

	// End maintenance: the server reopens, reacquires the lock, and tells its host.
	if err := c.MaintenanceEnd(ctx); err != nil {
		t.Fatalf("maintenance end: %v", err)
	}
	expectReopen("first hand-off")

	// The reopened server sees the foreground write.
	users, err := lib.Users(ctx)
	if err != nil {
		t.Fatalf("users after reopen: %v", err)
	}
	if !hasUsernamed(users, "ViaMaintenance") {
		t.Fatalf("users after reopen = %+v, want ViaMaintenance", users)
	}
	// DataVersion advanced across the hand-off.
	if dvAfter, err := lib.DataVersion(ctx); err != nil || dvAfter == dvBefore {
		t.Fatalf("data version after reopen = %d (err %v), want != %d", dvAfter, err, dvBefore)
	}
	// The server can mutate again through the proxy.
	if _, err := c.CreateUser(ctx, "AfterReopen"); err != nil {
		t.Fatalf("proxied mutation after reopen: %v", err)
	}
	if users, _ := lib.Users(ctx); !hasUsernamed(users, "AfterReopen") {
		t.Fatalf("users = %+v, want AfterReopen", users)
	}

	// A hand-off with nothing written in between still moves DataVersion, since the
	// poller cannot tell a quiet hand-off from one that wrote.
	dvQuiet, err := lib.DataVersion(ctx)
	if err != nil {
		t.Fatalf("data version: %v", err)
	}
	if err := c.MaintenanceBegin(ctx); err != nil {
		t.Fatalf("second maintenance begin: %v", err)
	}
	if err := c.MaintenanceEnd(ctx); err != nil {
		t.Fatalf("second maintenance end: %v", err)
	}
	expectReopen("quiet hand-off")
	if dv, err := lib.DataVersion(ctx); err != nil || dv == dvQuiet {
		t.Fatalf("data version after a quiet hand-off = %d (err %v), want != %d", dv, err, dvQuiet)
	}

	// A proxied request issued while the reopen hook runs waits for it.
	block.Store(true)
	c2 := dialWhenReady(t, sock)
	if err := c.MaintenanceBegin(ctx); err != nil {
		t.Fatalf("third maintenance begin: %v", err)
	}
	ended := make(chan error, 1)
	go func() { ended <- c.MaintenanceEnd(ctx) }()
	<-entered
	answered := make(chan error, 1)
	go func() {
		_, err := c2.Users(ctx)
		answered <- err
	}()
	select {
	case err := <-answered:
		t.Fatalf("a proxied request was answered while the reopen hook ran (err %v)", err)
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	if err := <-ended; err != nil {
		t.Fatalf("third maintenance end: %v", err)
	}
	if err := <-answered; err != nil {
		t.Fatalf("proxied request after the hook: %v", err)
	}
	expectReopen("blocked hand-off")
	if n := suspends.Load(); n != 3 {
		t.Fatalf("suspend hook fired %d times over three hand-offs", n)
	}
}

// TestServerRunJobKeepsServerUp covers the core of the A6a design. A long job
// (scan/analyze/enrich/organize) submitted to a running server runs in the server's
// process, so the server never closes and stays available. The maintenance hand-off
// would pause it instead. A CLI-embedding host such as WaxDeck must keep serving
// while a submitted scan runs.
func TestServerRunJobKeepsServerUp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	writeFile(t, filepath.Join(root, "a.mp3"), testaudio.BuildMP3WithAudio("A", "Artist", "Album", 1, testaudio.AudioWithSeed(1)))
	writeFile(t, filepath.Join(root, "b.mp3"), testaudio.BuildMP3WithAudio("B", "Artist", "Album", 2, testaudio.AudioWithSeed(2)))
	writeFile(t, filepath.Join(root, "c.mp3"), testaudio.BuildMP3WithAudio("C", "Artist", "Album", 3, testaudio.AudioWithSeed(3)))

	lib := openServedRW(t, ctx, db, root, sock) // no initial scan; the server-run job does it
	c := dialWhenReady(t, sock)

	// Submit the scan as a server-run job; it returns a job PID immediately.
	jobPID, err := c.RunScan(ctx, proxy.ScanParams{})
	if err != nil {
		t.Fatalf("run_scan: %v", err)
	}
	if jobPID == "" {
		t.Fatal("run_scan returned an empty job pid")
	}

	// The server was NOT paused: a proxied fast mutation still succeeds (it would be
	// a CodeConflict "in maintenance" on the hand-off path), and the server's own
	// library handle is still open (it would error "store is closed" if maintenance
	// had closed it). This is the property the correction restores.
	if _, err := c.CreateUser(ctx, "DuringJob"); err != nil {
		t.Fatalf("proxied mutation while a server-run job runs: %v", err)
	}
	if _, err := lib.Users(ctx); err != nil {
		t.Fatalf("server library was closed during a server-run job: %v", err)
	}

	// Tail the job to completion through the (still-open) catalog.
	job := waitForJobDone(t, ctx, lib, jobPID)

	// The job actually ran the scan and recorded its result summary for the tailer.
	var res scan.Result
	if err := json.Unmarshal([]byte(job.Result), &res); err != nil {
		t.Fatalf("decode job result %q: %v", job.Result, err)
	}
	if res.ItemsCreated != 3 {
		t.Fatalf("scan result created = %d, want 3 (result=%q)", res.ItemsCreated, job.Result)
	}
	// The catalog reflects both the job's work and the concurrent proxied mutation.
	if n, err := lib.Count(ctx, query.New(query.EntityItems).Build(), ""); err != nil || n != 3 {
		t.Fatalf("catalog item count = %d (err %v), want 3", n, err)
	}
	if users, _ := lib.Users(ctx); !hasUsernamed(users, "DuringJob") {
		t.Fatalf("users = %+v, want DuringJob (the mutation served during the job)", users)
	}
}

// waitForJobDone polls a job until it reaches a terminal state and fails the test
// unless it finished successfully.
func waitForJobDone(t *testing.T, ctx context.Context, lib *waxbin.Library, jobPID model.PID) *model.Job {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 2*asyncTestTimeout)
	defer cancel()
	tick := time.NewTicker(15 * time.Millisecond)
	defer tick.Stop()
	for {
		job, err := lib.Job(ctx, jobPID)
		if err != nil {
			t.Fatalf("job read: %v", err)
		}
		switch job.State {
		case model.JobDone:
			return job
		case model.JobFailed, model.JobCrashed, model.JobCanceled:
			t.Fatalf("job ended %s: %s", job.State, job.Error)
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("job %s did not finish (last state %s): %v", jobPID, job.State, ctx.Err())
		}
	}
}

// TestMaintenanceRefusedWhileJobRuns verifies a maintenance hand-off is refused
// while a server-run job is in flight, rather than closing the store out from under
// the running scan (which would abort it partway). See BeginMaintenance's guard.
func TestMaintenanceRefusedWhileJobRuns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	// Enough distinct files that the scan is unmistakably still running when we check
	// (StartScan returns the moment the job row exists, before the work processes any
	// file, so the scan has all of these still to do).
	for i := range 24 {
		writeFile(t, filepath.Join(root, fmt.Sprintf("t%02d.mp3", i)),
			testaudio.BuildMP3WithAudio(fmt.Sprintf("S%d", i), "Artist", "Album", i+1, testaudio.AudioWithSeed(byte(i+1))))
	}
	lib := openManaged(t, ctx, db, root)

	jobPID, err := lib.StartScan(ctx, waxbin.ScanRequest{})
	if err != nil {
		t.Fatalf("start scan: %v", err)
	}
	if jobPID == "" {
		t.Fatal("empty job pid")
	}

	// A hand-off must be refused with CodeConflict while the job runs.
	if err := lib.BeginMaintenance(ctx); !waxerr.Is(err, waxerr.CodeConflict) {
		t.Fatalf("BeginMaintenance while a job runs = %v, want CodeConflict", err)
	}

	// The scan was not disturbed: it completes normally.
	job := waitForJobDone(t, ctx, lib, jobPID)
	var res scan.Result
	if err := json.Unmarshal([]byte(job.Result), &res); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if res.ItemsCreated != 24 {
		t.Fatalf("scan created = %d, want 24 (the refused hand-off must not abort it)", res.ItemsCreated)
	}
}

// TestSubscriberSurvivesMaintenance verifies an in-process change subscription
// survives a maintenance hand-off: BeginMaintenance suspends the store (keeping
// subscribers) rather than closing it, so after EndMaintenance the embedder's
// channel still delivers deltas for subsequent writes.
func TestSubscriberSurvivesMaintenance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3("Original", "Old Artist", "Album", 1))

	lib := openServed(t, ctx, db, root, sock)
	pid := itemPIDByTitle(t, ctx, lib, "Original")

	ch, cancel := lib.Subscribe()
	defer cancel()

	c := dialWhenReady(t, sock)
	if err := c.MaintenanceBegin(ctx); err != nil {
		t.Fatalf("maintenance begin: %v", err)
	}
	lib2, err := openSeeded(t, ctx, waxbin.Options{
		DBPath: db,
		Roots:  []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("foreground open: %v", err)
	}
	fgUser, err := lib2.CreateUser(ctx, "fg")
	if err != nil {
		_ = lib2.Close()
		t.Fatalf("foreground mutation: %v", err)
	}
	_ = lib2.Close()
	if err := c.MaintenanceEnd(ctx); err != nil {
		t.Fatalf("maintenance end: %v", err)
	}
	// The foreground write came from another process, so nothing here published it; the
	// reopen does, and the catalog is the same one, so it writes no catalog row.
	// MaintenanceEnd publishes all foreground rows before it returns.
	var got []model.Change
collect:
	for {
		select {
		case ch, ok := <-ch:
			if !ok {
				t.Fatal("subscription channel was closed by the maintenance hand-off")
			}
			got = append(got, ch)
		default:
			break collect
		}
	}
	if len(got) != 1 || got[0].EntityType != "user" || got[0].EntityPID != fgUser.PID {
		t.Fatalf("rows the reopen published = %+v, want the foreground's user row alone", got)
	}

	// A write through the reopened server library must still publish to the
	// subscription (the channel was not closed by the hand-off).
	if err := lib.EditField(ctx, pid, "genre", "PostMaint", waxbin.EditOptions{Lock: model.LockOn}); err != nil {
		t.Fatalf("post-maintenance edit: %v", err)
	}
	select {
	case _, ok := <-ch:
		if !ok {
			t.Fatal("subscription channel was closed by the maintenance hand-off")
		}
	default:
		t.Fatal("no change delivered after maintenance; the subscription was lost")
	}
}

// TestRestoreUnderMaintenanceServesTheRestoredCatalog: a restore taken through the
// hand-off replaces the catalog beneath a running server, which then serves the restored
// file. Its users are the backup's, a feed cursor from the old catalog is refused, the
// host hears of the reopen, and the podcast service forgets the library rowid it cached,
// so a later import lands in the restored podcast library rather than in whatever row
// the old id names there (here, a user library).
func TestRestoreUnderMaintenanceServesTheRestoredCatalog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	podDir := t.TempDir()
	importEpisode := func(lib *waxbin.Library, show model.PID, guid string) model.PID {
		t.Helper()
		ep, err := lib.Podcasts().AddEpisode(ctx, show, model.FeedEpisode{Title: guid, GUID: guid}, true)
		if err != nil {
			t.Fatalf("add episode %s: %v", guid, err)
		}
		src := filepath.Join(t.TempDir(), guid+".mp3")
		writeFile(t, src, testaudio.BuildMP3WithAudio(guid, "Host", "Show", 1, testaudio.AudioWithSeed(byte(len(guid)))))
		res, err := lib.Podcasts().ImportEpisodeFile(ctx, ep.EpisodePID, src, false)
		if err != nil {
			t.Fatalf("import episode %s: %v", guid, err)
		}
		return res.FilePID
	}
	podcastLibraryID := func(lib *waxbin.Library) int64 {
		t.Helper()
		libs, err := lib.Libraries(ctx)
		if err != nil {
			t.Fatalf("libraries: %v", err)
		}
		for _, l := range libs {
			if l.Mode == model.ModePodcast {
				return l.ID
			}
		}
		t.Fatal("no podcast library")
		return 0
	}

	// Backup B: two user libraries, then the podcast library, whose row is 3.
	libB, err := openSeeded(t, ctx, waxbin.Options{
		DBPath: filepath.Join(t.TempDir(), "b.db"),
		Roots: []config.Root{
			{Path: t.TempDir(), Mode: model.ModeManaged, Profile: "waxbin-native"},
			{Path: t.TempDir(), Mode: model.ModeManaged, Profile: "waxbin-native"},
		},
		Podcasts: config.PodcastConfig{Dir: podDir},
	})
	if err != nil {
		t.Fatalf("open b: %v", err)
	}
	if _, err := libB.CreateUser(ctx, "FromB"); err != nil {
		t.Fatalf("create user in b: %v", err)
	}
	showB, err := libB.Podcasts().AddManual(ctx, "Show B", podcast.ManualOptions{})
	if err != nil {
		t.Fatalf("add show in b: %v", err)
	}
	importEpisode(libB, showB.PID, "b1")
	if id := podcastLibraryID(libB); id != 3 {
		t.Fatalf("b's podcast library row = %d, want 3", id)
	}
	backup := filepath.Join(t.TempDir(), "backup.db")
	if err := libB.Backup(ctx, backup, port.BackupOptions{}); err != nil {
		t.Fatalf("backup b: %v", err)
	}
	if err := libB.Close(); err != nil {
		t.Fatal(err)
	}

	// Catalog A, served: one user library, then the podcast library at row 2, which the
	// open leaves cached in the podcast service.
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3("Original", "Artist", "Album", 1))
	var reopens atomic.Int32
	var reopenSeq atomic.Int64
	var replaced atomic.Bool
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath:    db,
		Roots:     []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		IPCSocket: sock,
		Podcasts:  config.PodcastConfig{Dir: podDir},
		OnReopen: func(_ context.Context, ev waxbin.ReopenEvent) {
			reopens.Add(1)
			reopenSeq.Store(ev.Seq)
			replaced.Store(ev.Replaced)
		},
	})
	if err != nil {
		t.Fatalf("open a: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		_ = lib.Close()
		t.Fatalf("scan a: %v", err)
	}
	for i := range 40 {
		if _, err := lib.CreateUser(ctx, fmt.Sprintf("FromA%d", i)); err != nil {
			_ = lib.Close()
			t.Fatalf("create user in a: %v", err)
		}
	}
	showA, err := lib.Podcasts().AddManual(ctx, "Show A", podcast.ManualOptions{})
	if err != nil {
		_ = lib.Close()
		t.Fatalf("add show in a: %v", err)
	}
	importEpisode(lib, showA.PID, "a1")
	if id := podcastLibraryID(lib); id != 2 {
		_ = lib.Close()
		t.Fatalf("a's podcast library row = %d, want 2", id)
	}
	serveLib(t, ctx, lib, sock)
	c := dialWhenReady(t, sock)
	cursor, err := lib.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatalf("latest seq: %v", err)
	}

	if err := c.MaintenanceBegin(ctx); err != nil {
		t.Fatalf("maintenance begin: %v", err)
	}
	if err := port.Restore(ctx, backup, db, true); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if err := c.MaintenanceEnd(ctx); err != nil {
		t.Fatalf("maintenance end: %v", err)
	}

	users, err := lib.Users(ctx)
	if err != nil {
		t.Fatalf("users: %v", err)
	}
	if !hasUsernamed(users, "FromB") || hasUsernamed(users, "FromA0") {
		t.Fatalf("users after the restore = %+v, want b's", users)
	}
	head, err := lib.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatalf("latest seq: %v", err)
	}
	if reopens.Load() != 1 || reopenSeq.Load() != head || !replaced.Load() {
		t.Fatalf("reopen hook fired %d times at seq %d (replaced %v), want once at the head %d with the catalog replaced",
			reopens.Load(), reopenSeq.Load(), replaced.Load(), head)
	}
	if rows, err := lib.Changes(ctx, head-1); err != nil || len(rows) != 1 || rows[0].EntityType != model.ChangeCatalog {
		t.Fatalf("head row = %+v (err %v), want the catalog row", rows, err)
	}
	if _, err := lib.Changes(ctx, cursor); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Fatalf("changes from a's cursor %d over b's head %d = %v, want CodeNotFound", cursor, head, err)
	}

	filePID := importEpisode(lib, showB.PID, "b2")
	f, err := lib.File(ctx, filePID)
	if err != nil {
		t.Fatalf("file: %v", err)
	}
	if want := podcastLibraryID(lib); f.LibraryID != want {
		t.Fatalf("episode imported after the restore landed in library %d, want b's podcast library %d", f.LibraryID, want)
	}
}

func hasUser(users []*model.User, pid model.PID, name string) bool {
	for _, u := range users {
		if u.PID == pid && u.Name == name {
			return true
		}
	}
	return false
}

func hasUsernamed(users []*model.User, name string) bool {
	for _, u := range users {
		if u.Name == name {
			return true
		}
	}
	return false
}

// TestServeProxiedPodcastUnfetchAndRemove drives the two v9 methods end to end. Both
// used to take the maintenance hand-off, which paused the whole server for what is a
// short leased mutation; over the socket the server stays up and the episode still
// comes back remote rather than archived.
func TestServeProxiedPodcastUnfetchAndRemove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	podDir := t.TempDir()
	acq := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)

	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath:    db,
		Roots:     []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		Podcasts:  config.PodcastConfig{Dir: podDir},
		IPCSocket: sock,
	})
	if err != nil {
		t.Fatalf("open served library: %v", err)
	}
	serveLib(t, ctx, lib, sock)
	c := dialWhenReady(t, sock)

	epFile := filepath.Join(acq, "ep.mp3")
	writeFile(t, epFile, testaudio.BuildMP3WithAudio("Ep One", "Host", "Show", 1, testaudio.AudioWithSeed(5)))
	res, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: epFile}, model.KindEpisode, waxbin.AcquiredMeta{
		ShowTitle: "Served Show", SourceType: model.SourceManual, Title: "Ep One",
	})
	if err != nil {
		t.Fatalf("import episode: %v", err)
	}
	before, err := lib.Podcasts().Episode(ctx, res.EpisodePID)
	if err != nil {
		t.Fatalf("Episode: %v", err)
	}
	path := before.Episode.DisplayPath

	got, err := c.Unfetch(ctx, res.EpisodePID)
	if err != nil {
		t.Fatalf("proxied unfetch: %v", err)
	}
	if !got.Unfetched || got.ReclaimedBytes <= 0 || got.DirsPruned != 1 {
		t.Errorf("proxied unfetch = %+v, want the bytes reclaimed and the show folder pruned", got)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Errorf("the episode's folder survives at %s", filepath.Dir(path))
	}
	after, err := lib.Podcasts().Episode(ctx, res.EpisodePID)
	if err != nil {
		t.Fatalf("Episode after: %v", err)
	}
	if after.Episode.Downloaded || after.Episode.State != model.StateRemote {
		t.Errorf("episode = %+v, want remote and not downloaded", after.Episode)
	}
	// A second unfetch is a no-op, not an error, and the flag is what says so.
	again, err := c.Unfetch(ctx, res.EpisodePID)
	if err != nil {
		t.Fatalf("second proxied unfetch: %v", err)
	}
	if again.Unfetched || again.ReclaimedBytes != 0 {
		t.Errorf("second proxied unfetch = %+v, want a no-op", again)
	}
	// An unknown episode keeps its class across the wire.
	if _, err := c.Unfetch(ctx, model.PID("no-such-episode")); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("proxied unfetch of an unknown episode = %v, want CodeNotFound", err)
	}

	if err := c.PodcastRemove(ctx, before.Episode.PodcastPID); err != nil {
		t.Fatalf("proxied podcast remove: %v", err)
	}
	if _, err := lib.Podcasts().Get(ctx, before.Episode.PodcastPID); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("show after proxied remove = %v, want CodeNotFound", err)
	}
	if err := c.PodcastRemove(ctx, before.Episode.PodcastPID); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("proxied remove of an already-removed show = %v, want CodeNotFound", err)
	}
}

// TestServeProxiedPlaylistLifecycle drives the four playlist lifecycle methods
// over the socket. Before they existed these commands took the maintenance
// hand-off, which stopped the server for the length of a single row write, so
// what this test really pins is that creating, renaming, importing and deleting
// a playlist no longer needs the server to stand down.
func TestServeProxiedPlaylistLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	song := filepath.Join(root, "song.mp3")
	writeFile(t, song, testaudio.BuildMP3("Original", "Old Artist", "Album", 1))

	lib := openServed(t, ctx, db, root, sock)
	c := dialWhenReady(t, sock)

	// Static create: the pid comes back over the wire, and the server that holds
	// the lock is the one that wrote the row.
	pid, err := c.PlaylistCreate(ctx, "Mix", "", "", "", nil)
	if err != nil {
		t.Fatalf("proxied create: %v", err)
	}
	pl, err := lib.Playlists().Get(ctx, pid)
	if err != nil || pl.Name != "Mix" || pl.Kind != model.PlaylistStatic {
		t.Fatalf("created playlist = %+v (err %v), want a static Mix", pl, err)
	}

	if err := c.PlaylistRename(ctx, pid, "Renamed"); err != nil {
		t.Fatalf("proxied rename: %v", err)
	}
	if pl, err := lib.Playlists().Get(ctx, pid); err != nil || pl.Name != "Renamed" {
		t.Fatalf("name after proxied rename = %+v (err %v), want Renamed", pl, err)
	}

	// Smart create: the rule travels as a marshaled document and is evaluated by
	// the server, so membership follows on the next read.
	rule := query.New(query.EntityItems).Where("title", query.OpContains, "Origin").Build()
	doc, err := query.MarshalRule(rule)
	if err != nil {
		t.Fatalf("marshal rule: %v", err)
	}
	smart, err := c.PlaylistCreate(ctx, "Smart", "", "", "", doc)
	if err != nil {
		t.Fatalf("proxied smart create: %v", err)
	}
	items, err := lib.Playlists().Items(ctx, smart, "")
	if err != nil || len(items) != 1 || items[0].Title != "Original" {
		t.Fatalf("smart membership = %v (err %v), want [Original]", items, err)
	}

	// A rule the store rejects keeps its class across the wire, and no playlist is
	// left behind.
	bad, err := query.MarshalRule(query.New(query.EntityItems).Where("bogus", query.OpIs, "x").Build())
	if err != nil {
		t.Fatalf("marshal bad rule: %v", err)
	}
	if _, err := c.PlaylistCreate(ctx, "Bad", "", "", "", bad); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("proxied bad rule err = %v, want CodeInvalid", err)
	}

	// Import: the document travels whole and the path matching happens on the
	// server, which is the side that has the catalog. The unmatched entry is
	// reported rather than invented.
	m3u := "#EXTM3U\n" + song + "\n" + filepath.Join(root, "missing.mp3") + "\n"
	res, err := c.PlaylistImportM3U8(ctx, "Imported", "", "", "", []byte(m3u))
	if err != nil {
		t.Fatalf("proxied import: %v", err)
	}
	if res.Matched != 1 || res.Unmatched != 1 || len(res.UnmatchedPaths) != 1 {
		t.Fatalf("import result = %+v, want 1 matched and 1 unmatched", res)
	}
	if items, err := lib.Playlists().Items(ctx, model.PID(res.PlaylistPID), ""); err != nil || len(items) != 1 {
		t.Fatalf("imported membership = %v (err %v), want the one matched track", items, err)
	}

	if err := c.PlaylistDelete(ctx, pid); err != nil {
		t.Fatalf("proxied delete: %v", err)
	}
	if _, err := lib.Playlists().Get(ctx, pid); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Fatalf("get after proxied delete = %v, want CodeNotFound", err)
	}
}

// TestServeProxiedPlaylistRemoveByIndex: removals by index go through the server against
// the listing as it stands, a batch against one snapshot, and a guarded removal of an
// entry holding another item is refused with nothing removed.
func TestServeProxiedPlaylistRemoveByIndex(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	for i, title := range []string{"One", "Two", "Three"} {
		writeFile(t, filepath.Join(root, title+".mp3"),
			testaudio.BuildMP3WithAudio(title, "Artist", "Album", i+1, testaudio.AudioWithSeed(byte(70+i))))
	}
	lib := openServed(t, ctx, db, root, sock)
	c := dialWhenReady(t, sock)
	pid := func(title string) model.PID { return itemPIDByTitle(t, ctx, lib, title) }
	one, two, three := pid("One"), pid("Two"), pid("Three")
	pl, err := c.PlaylistCreate(ctx, "Mix", "", "", "", nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := c.PlaylistAdd(ctx, pl, []model.PID{one, two, three, one, two}); err != nil {
		t.Fatalf("add: %v", err)
	}
	titles := func() []string {
		t.Helper()
		items, err := lib.Playlists().Items(ctx, pl, "")
		if err != nil {
			t.Fatalf("items: %v", err)
		}
		out := make([]string, len(items))
		for i, it := range items {
			out[i] = it.Title
		}
		return out
	}

	if err := c.PlaylistRemoveMany(ctx, pl, []int{4, 1}, nil); err != nil {
		t.Fatalf("remove many: %v", err)
	}
	if got := titles(); strings.Join(got, ",") != "One,Three,One" {
		t.Fatalf("after removing [4 1] = %v, want [One Three One]", got)
	}
	if err := c.PlaylistRemoveAt(ctx, pl, 1, one); !waxerr.Is(err, waxerr.CodeConflict) {
		t.Fatalf("guarded remove of Three as One = %v, want CodeConflict", err)
	}
	if err := c.PlaylistRemoveAt(ctx, pl, 1, three); err != nil {
		t.Fatalf("guarded remove of Three: %v", err)
	}
	if got := titles(); strings.Join(got, ",") != "One,One" {
		t.Fatalf("after removing index 1 = %v, want [One One]", got)
	}
	if err := c.PlaylistRemoveAt(ctx, pl, -1, ""); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("remove at -1 = %v, want CodeInvalid", err)
	}
	// A guard list of the wrong length is refused over the wire as it is in process.
	if err := c.PlaylistRemoveMany(ctx, pl, []int{0}, []model.PID{}); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("remove [0] with an empty guard list = %v, want CodeInvalid", err)
	}
	if got := titles(); strings.Join(got, ",") != "One,One" {
		t.Fatalf("after the refused removal = %v, want [One One]", got)
	}
}

// TestServeProxiedPlaylistSetOwner: an owner change goes through the server, and the
// playlist is the new user's afterwards.
func TestServeProxiedPlaylistSetOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	lib := openServedRW(t, ctx, db, root, sock)
	c := dialWhenReady(t, sock)
	bob, err := c.CreateUser(ctx, "bob")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	pl, err := c.PlaylistCreate(ctx, "Mix", "", "", "", nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := c.PlaylistSetOwner(ctx, pl, bob.PID); err != nil {
		t.Fatalf("set owner: %v", err)
	}
	if p, err := lib.Playlists().Get(ctx, pl); err != nil || p.OwnerPID != bob.PID {
		t.Fatalf("playlist = %+v (err %v), want bob's", p, err)
	}
	if err := c.PlaylistSetOwner(ctx, pl, "nobody"); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Fatalf("set owner to an unknown user = %v, want CodeNotFound", err)
	}
}

// TestServeProxiedRenameEntity checks the rename params reach the handler and the report
// comes back over the wire, including the outcome and member count a client reads to know
// which branch ran.
func TestServeProxiedRenameEntity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	for i, title := range []string{"One", "Two"} {
		writeFile(t, filepath.Join(root, fmt.Sprintf("0%d.mp3", i+1)), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: title, Artist: "Alpha", AlbumArtist: "Alpha", Album: "Old Title", Track: i + 1,
			Audio: testaudio.AudioWithSeed(byte(i + 1)),
		}))
	}
	openServed(t, ctx, db, root, sock)
	albumPID := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM album"))
	c := dialWhenReady(t, sock)

	res, err := c.RenameEntity(ctx, model.MergeAlbum, albumPID,
		map[string]string{"album": "New Title"}, true, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("proxied rename: %v", err)
	}
	if len(res.WriteBackFailures) != 0 {
		t.Fatalf("unexpected write-back failures: %+v", res.WriteBackFailures)
	}
	if res.Outcome != string(model.EntityRenamed) || res.Members != 2 {
		t.Fatalf("rename result = %+v, want a two-member rename in place", res)
	}
	if title := catalogScalar[string](t, ctx, db, "SELECT title FROM album WHERE pid = ?", string(albumPID)); title != "New Title" {
		t.Errorf("catalog album title = %q, want the renamed one", title)
	}
	fm, err := meta.NewReader().Read(ctx, filepath.Join(root, "01.mp3"))
	if err != nil {
		t.Fatalf("read the renamed file: %v", err)
	}
	if fm.Tags.Album != "New Title" {
		t.Errorf("file ALBUM = %q, want the write-back to have followed", fm.Tags.Album)
	}
}

// TestServeProxiedRenameNamesItsMerges: a proxied rename onto a title its artist already
// has, in the same folder, merges the album and its group, and both pairs come back over
// the wire.
func TestServeProxiedRenameNamesItsMerges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	for i, album := range []string{"Wrong", "Right"} {
		writeFile(t, filepath.Join(root, fmt.Sprintf("0%d.mp3", i+1)), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: album, Artist: "Alpha", AlbumArtist: "Alpha", Album: album, Track: i + 1,
			Audio: testaudio.AudioWithSeed(byte(i + 1)),
		}))
	}
	openServed(t, ctx, db, root, sock)
	pidOf := func(table, title string) string {
		return catalogScalar[string](t, ctx, db, "SELECT pid FROM "+table+" WHERE title = ?", title)
	}
	wrong, right := pidOf("album", "Wrong"), pidOf("album", "Right")
	want := []proxy.EntityMerge{
		{EntityType: "release_group", Loser: pidOf("release_group", "Wrong"), Survivor: pidOf("release_group", "Right")},
		{EntityType: "album", Loser: wrong, Survivor: right},
	}
	c := dialWhenReady(t, sock)

	res, err := c.RenameEntity(ctx, model.MergeAlbum, model.PID(wrong),
		map[string]string{"album": "Right"}, false, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("proxied rename: %v", err)
	}
	if res.Outcome != string(model.EntityRenameMerged) || res.MergedInto != right {
		t.Fatalf("rename result = %+v, want merged into %s", res, right)
	}
	if !slices.Equal(res.Merges, want) {
		t.Errorf("merges = %+v, want %+v", res.Merges, want)
	}
}

// TestServeProxiedEditEntityNamesMovedAlbums: a proxied release-group clear that settles a
// differently-titled edition under a group of its own names that album in the result, so
// the client knows to refetch it.
func TestServeProxiedEditEntityNamesMovedAlbums(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	const rgMBID = "40404040-4040-4040-4040-404040404040"
	for i, album := range []string{"One", "Two"} {
		writeFile(t, filepath.Join(root, album, "01.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: album, Artist: "Alpha", AlbumArtist: "Alpha", Album: album, Track: 1,
			Audio: testaudio.AudioWithSeed(byte(i + 1)),
			TXXX:  []testaudio.TXXXFrame{{Desc: "MusicBrainz Release Group Id", Value: rgMBID}},
		}))
	}
	openServed(t, ctx, db, root, sock)
	group := catalogScalar[string](t, ctx, db, "SELECT pid FROM release_group WHERE match_key = ?", "mbid:"+rgMBID)
	edition := catalogScalar[string](t, ctx, db, "SELECT pid FROM album WHERE title = 'Two'")
	c := dialWhenReady(t, sock)

	res, err := c.EditEntity(ctx, model.MergeReleaseGroup, model.PID(group), map[string]string{"mbid": ""},
		false, model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceNone, false)
	if err != nil {
		t.Fatalf("proxied clear: %v", err)
	}
	if !slices.Equal(res.MovedAlbums, []string{edition}) || len(res.Merges) != 0 {
		t.Errorf("result = %+v, want the edition %s moved and nothing merged", res, edition)
	}
	if res.StripsOwed != 2 {
		t.Errorf("strips owed = %d, want both members' files owing the catalog-only clear's strip", res.StripsOwed)
	}
}

// TestServeProxiedArtistIDSaysWhatItWrote: an artist's id set through a server is written there,
// and the answer counts the files it went into and names the one it could not.
func TestServeProxiedArtistIDSaysWhatItWrote(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db, sock := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db"), testsock.Path(t)
	for i, artist := range []string{"Alpha", "Alpha feat. Delta"} {
		writeCreditedSong(t, ctx, filepath.Join(root, artist, "song.mp3"), artist, artist, byte(i+1), []string{artist}, nil)
	}
	openServed(t, ctx, db, root, sock)
	c := dialWhenReady(t, sock)
	res, err := c.EditEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, db, "Alpha"), map[string]string{"mbid": gammaMBID},
		true, model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceNone, false)
	if err != nil {
		t.Fatalf("proxied edit: %v", err)
	}
	if res.Written != 1 || len(res.WriteBackFailures) != 1 || res.WriteBackFailures[0].Key != meta.ArtistIDTagKey || !strings.Contains(res.WriteBackFailures[0].Reason, "Delta") {
		t.Errorf("result = %+v, want one file written and Delta's reported", res)
	}
	if len(res.WriteBackFailures) == 1 && res.WriteBackFailures[0].Code != string(model.ReasonArtistIDUnknown) {
		t.Errorf("code = %q, want %q", res.WriteBackFailures[0].Code, model.ReasonArtistIDUnknown)
	}
}

// TestServeProxiedEditCarriesArtistIDs: the three edits of items give ids by name, and an artist's edit
// says that found ids count, over the wire as in process.
func TestServeProxiedEditCarriesArtistIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := artistIDLibrary{root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db")}
	sock := testsock.Path(t)
	for i, song := range []string{"one", "many", "batch", "found"} {
		writeCreditedSong(t, ctx, l.path(song), song, song, byte(i+1), []string{map[bool]string{true: "Alpha feat. Delta", false: "Zeta"}[song == "found"]}, nil)
	}
	openServed(t, ctx, l.db, l.root, sock)
	c := dialWhenReady(t, sock)
	song := func(name string) model.PID {
		return model.PID(catalogScalar[string](t, ctx, l.db, "SELECT pid FROM playable_item WHERE title = ?", name))
	}
	user, lock := model.Attribution{Source: model.SourceUser}, model.LockUnchanged.By(nil)
	if res, err := c.EditFields(ctx, song("one"), map[string]string{"artist": "Gamma"}, true, user, lock, model.ForceNone, model.AlbumTarget{}, map[string]string{"Gamma": gammaMBID}); err != nil || len(res.WriteBackFailures) > 0 {
		t.Fatalf("edit_fields: %+v (err %v)", res, err)
	}
	if res, err := c.EditManyFields(ctx, []model.PID{song("many")}, map[string]string{"artist": "Beta"}, true, user, lock, model.ForceNone, false, model.AlbumTarget{}, map[string]string{"Beta": betaMBID}); err != nil || len(res.WriteBackFailures) > 0 {
		t.Fatalf("edit_many_fields: %+v (err %v)", res, err)
	}
	if res, err := c.EditBatch(ctx, []proxy.ItemFieldsEdit{{ItemPID: string(song("batch")), ArtistIDs: map[string]string{"Zeta": alphaMBID}}}, true, user, lock, model.ForceNone, false); err != nil || len(res.WriteBackFailures) > 0 {
		t.Fatalf("edit_batch: %+v (err %v)", res, err)
	}
	// Once Gamma's is confirmed, another does not take its place.
	if err := c.LockEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, l.db, "Gamma"), user, []string{"mbid"}); err != nil {
		t.Fatal(err)
	}
	kept := proxy.KeptArtistID{Name: "Gamma", ArtistPID: string(artistPIDByName(t, ctx, l.db, "Gamma")), Given: deltaMBID, MBID: gammaMBID, Kept: string(model.ArtistIDLocked)}
	if res, err := c.EditFields(ctx, song("one"), nil, false, user, lock, model.ForceNone, model.AlbumTarget{}, map[string]string{"Gamma": deltaMBID}); err != nil || !slices.Equal(res.KeptIDs, []proxy.KeptArtistID{kept}) {
		t.Errorf("edit_fields: %+v (err %v), want Gamma's id named as kept", res, err)
	}
	if res, err := c.EditBatch(ctx, []proxy.ItemFieldsEdit{{ItemPID: string(song("one")), ArtistIDs: map[string]string{"Gamma": deltaMBID}}}, false, user, lock, model.ForceNone, false); err != nil || !slices.Equal(res.KeptIDs, []proxy.KeptArtistID{kept}) {
		t.Errorf("edit_batch: %+v (err %v), want Gamma's id named as kept", res, err)
	}
	l.wantIDs(t, ctx, "over the wire", "one", meta.ArtistIDTagKey, gammaMBID)
	l.wantIDs(t, ctx, "over the wire", "many", meta.ArtistIDTagKey, betaMBID)
	l.wantIDs(t, ctx, "over the wire", "batch", meta.ArtistIDTagKey, alphaMBID)
	if _, err := c.EditFields(ctx, song("found"), nil, false, user, lock, model.ForceNone, model.AlbumTarget{}, map[string]string{"Delta": deltaMBID}); err != nil {
		t.Fatal(err)
	}
	const epsilon = "e5e5e5e5-e5e5-e5e5-e5e5-e5e5e5e5e5e5"
	if res, err := c.EditEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, l.db, "Alpha"), map[string]string{"mbid": epsilon}, true, user, lock, model.ForceNone, true); err != nil || len(res.WriteBackFailures) > 0 {
		t.Fatalf("edit_entity: %+v (err %v)", res, err)
	}
	l.wantIDs(t, ctx, "with found ids", "found", meta.ArtistIDTagKey, epsilon, deltaMBID)
}

// TestServeProxiedPaymentReports: a payment over the wire writes what it can and says what it left and why.
func TestServeProxiedPaymentReports(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := artistIDLibrary{root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db")}
	sock := testsock.Path(t)
	writeCreditedSong(t, ctx, l.path("song"), "song", "One", 1, []string{"Alpha"}, nil)
	writeCreditedSong(t, ctx, l.path("song")+".mp3", "other", "One", 2, []string{"Alpha"}, nil)
	openServed(t, ctx, l.db, l.root, sock)
	c := dialWhenReady(t, sock)
	song := model.PID(catalogScalar[string](t, ctx, l.db, "SELECT pid FROM playable_item WHERE title = 'song'"))
	user, lock := model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil)
	if _, err := c.EditFields(ctx, song, map[string]string{"genre": "Rock"}, false, user, lock, model.ForceNone, model.AlbumTarget{}, nil); err != nil {
		t.Fatal(err)
	}
	album := model.PID(catalogScalar[string](t, ctx, l.db, "SELECT pid FROM album"))
	if _, err := c.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"mbid": alphaMBID}, false, user, lock, model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	res, err := c.PayOwed(ctx, []model.PID{song})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 1 || res.Files[0].Path != l.path("song") || !slices.Equal(res.Files[0].Paid, []string{"genre"}) ||
		len(res.Files[0].Unpaid) != 1 || res.Files[0].Unpaid[0].Key != model.OwedAlbumMBID || !strings.Contains(res.Files[0].Unpaid[0].Reason, "every member file") {
		t.Errorf("result = %+v, want the genre paid and the album's id left for the other song", res)
	}
	if got := rawTag(t, ctx, l.path("song"), "GENRE"); !slices.Equal(got, []string{"Rock"}) {
		t.Errorf("the file's genre = %q, want Rock", got)
	}
	if _, err := c.PayOwed(ctx, []model.PID{"01NOSUCHITEM"}); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("an unknown item: err = %v, want it not found", err)
	}
}

// TestServeAcquisitionCuration runs both acquisition verbs end to end over the socket:
// the correction, the clear's default lock, and the CodeLocked refusal surviving the
// wire so the CLI's exit code matches a local run.
func TestServeAcquisitionCuration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3("Ripped", "Artist", "Album", 1))
	if _, err := meta.NewWriter().Apply(ctx, src, []meta.TagEdit{
		{Key: "SOURCE_URL", Values: []string{"https://wrong.test/x"}},
		{Key: "SOURCE_ID", Values: []string{"wrong-1"}},
	}); err != nil {
		t.Fatalf("stamp acquisition tags: %v", err)
	}

	lib := openServed(t, ctx, db, root, sock)
	pid := itemPIDByTitle(t, ctx, lib, "Ripped")
	c := dialWhenReady(t, sock)

	if a, err := lib.Acquisition(ctx, pid); err != nil || a.SourceURL != "https://wrong.test/x" {
		t.Fatalf("scan did not derive the wrong origin first: %+v (err %v)", a, err)
	}
	if _, err := c.SetAcquisition(ctx, pid, model.AcquisitionInput{
		SourceType: model.SourceManual, SourceURL: "https://right.test/y",
	}, model.LockOn.By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("proxied set_acquisition: %v", err)
	}
	a, err := lib.Acquisition(ctx, pid)
	if err != nil {
		t.Fatalf("Acquisition: %v", err)
	}
	if a.SourceType != model.SourceManual || a.SourceURL != "https://right.test/y" || a.SourceID != "" {
		t.Errorf("proxied set = %+v, want the authoritative replace", a)
	}

	// The lock came back over the wire, so an unforced correction is refused with the
	// same code a local one would give.
	if _, err := c.SetAcquisition(ctx, pid, model.AcquisitionInput{SourceType: model.SourceRSS},
		model.LockUnchanged.By(nil), model.ForceNone, false); !waxerr.Is(err, waxerr.CodeLocked) {
		t.Fatalf("proxied set over a lock = %v, want CodeLocked", err)
	}
	if _, err := c.ClearAcquisition(ctx, pid, model.LockUnchanged.By(nil), model.ForceNone, false); !waxerr.Is(err, waxerr.CodeLocked) {
		t.Fatalf("proxied clear over a lock = %v, want CodeLocked", err)
	}

	if _, err := c.ClearAcquisition(ctx, pid, model.LockUnchanged.By(nil), model.ForceAll, false); err != nil {
		t.Fatalf("proxied forced clear: %v", err)
	}
	if _, err := lib.Acquisition(ctx, pid); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("proxied clear did not remove the row: %v", err)
	}
	// The clear's default lock reached the store, which is what keeps it across a scan.
	rows, err := lib.Provenance(ctx, pid)
	if err != nil {
		t.Fatalf("Provenance: %v", err)
	}
	var locked bool
	for _, r := range rows {
		if r.Field == "acquisition" && r.Locked {
			locked = true
		}
	}
	if !locked {
		t.Error("a proxied bare clear left the acquisition field unlocked")
	}
}

// TestSuspendHookJobRefusesTheHandoff: a job the host starts while its suspend hook
// runs is seen before the store closes, so the hand-off is refused rather than
// crashing the job, and the host hears it can resume.
func TestSuspendHookJobRefusesTheHandoff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.mp3"), testaudio.BuildMP3("One", "Artist", "Album", 1))
	asked, release := make(chan struct{}, 1), make(chan struct{})
	blocking := &enrich.Mock{ProviderName: "slow", Caps: enrich.CapLyrics,
		EnrichFunc: func(context.Context, enrich.Request) (*enrich.Candidate, error) {
			asked <- struct{}{}
			<-release
			return nil, nil
		}}
	var (
		lib     *waxbin.Library
		jobPID  model.PID
		reopens atomic.Int32
	)
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath:              filepath.Join(t.TempDir(), "catalog.db"),
		Roots:               []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		EnrichmentProviders: []enrich.Provider{blocking},
		OnSuspend: func(ctx context.Context) {
			if pid, err := lib.StartEnrich(ctx, waxbin.EnrichOptions{}); err == nil {
				jobPID = pid
				<-asked
			}
		},
		OnReopen: func(context.Context, waxbin.ReopenEvent) { reopens.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	scanLib(t, ctx, lib)

	err = lib.BeginMaintenance(ctx)
	close(release)
	if !waxerr.Is(err, waxerr.CodeConflict) {
		t.Fatalf("hand-off with a job started in the hook = %v, want CodeConflict", err)
	}
	if n := reopens.Load(); n != 1 {
		t.Fatalf("reopen hook fired %d times after the refusal, want once so the host resumes", n)
	}
	waitForJobDone(t, ctx, lib, jobPID)
}

// TestCanceledRefusalStillResumesTheHost: a hand-off refused because its context was
// canceled during OnSuspend still answers the hook, from the head read before it.
func TestCanceledRefusalStillResumesTheHost(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var seqs []int64
	lib, err := openSeeded(t, context.Background(), waxbin.Options{
		DBPath:    filepath.Join(t.TempDir(), "catalog.db"),
		OnSuspend: func(context.Context) { cancel() },
		OnReopen:  func(_ context.Context, ev waxbin.ReopenEvent) { seqs = append(seqs, ev.Seq) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	head, err := lib.LatestChangeSeq(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.BeginMaintenance(ctx); err == nil {
		t.Fatal("a hand-off whose context was canceled in the hook went ahead")
	}
	if len(seqs) != 1 || seqs[0] != head {
		t.Fatalf("reopen hook ran with %v, want once at the head %d", seqs, head)
	}
	if _, err := lib.Users(context.Background()); err != nil {
		t.Fatalf("library after the refused hand-off: %v", err)
	}
}

// TestUnannouncedReopenIsFinishedLater: a reopen that fails after the store came back
// owes the host its hook. The next Reopen, or the next hand-off before it suspends,
// finishes it, so each OnSuspend is answered before another begins.
func TestUnannouncedReopenIsFinishedLater(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "catalog.db")
	var hooks []string
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath:    db,
		OnSuspend: func(context.Context) { hooks = append(hooks, "suspend") },
		OnReopen: func(_ context.Context, ev waxbin.ReopenEvent) {
			hooks = append(hooks, fmt.Sprintf("reopen replaced=%v", ev.Replaced))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()

	// A restore renames another file into place, one that refuses the catalog row.
	if err := lib.BeginMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	blob, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(db+".new", blob, 0o600); err != nil {
		t.Fatal(err)
	}
	rawExec(t, db+".new", `CREATE TRIGGER refuse_catalog BEFORE INSERT ON change_log
		WHEN NEW.entity_type = 'catalog' BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	if err := os.Rename(db+".new", db); err != nil {
		t.Fatal(err)
	}
	if err := lib.Reopen(ctx); err == nil {
		t.Fatal("reopen wrote its catalog row through the trigger")
	}
	if want := []string{"suspend"}; !slices.Equal(hooks, want) {
		t.Fatalf("hooks after the failed reopen = %q, want %q", hooks, want)
	}
	rawExec(t, db, "DROP TRIGGER refuse_catalog")

	if err := lib.BeginMaintenance(ctx); err != nil {
		t.Fatalf("hand-off after the failed reopen: %v", err)
	}
	if err := lib.EndMaintenance(ctx); err != nil {
		t.Fatalf("end maintenance: %v", err)
	}
	want := []string{"suspend", "reopen replaced=true", "suspend", "reopen replaced=false"}
	if !slices.Equal(hooks, want) {
		t.Fatalf("hooks = %q, want %q", hooks, want)
	}
	head, err := lib.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := lib.Changes(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	catalogRows := 0
	for _, r := range rows {
		if r.EntityType == model.ChangeCatalog {
			catalogRows++
		}
	}
	if catalogRows != 1 || head == 0 {
		t.Fatalf("catalog rows = %d at head %d, want the one the finished reopen wrote", catalogRows, head)
	}
}

// TestReopenOfAnOpenLibraryAnnouncesNothing: Reopen on a library that was never
// suspended changes nothing, so it writes no catalog row and runs no hook, which would
// otherwise send every consumer through a full reload.
func TestReopenOfAnOpenLibraryAnnouncesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var reopens atomic.Int32
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath:   filepath.Join(t.TempDir(), "catalog.db"),
		OnReopen: func(context.Context, waxbin.ReopenEvent) { reopens.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	head, err := lib.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.Reopen(ctx); err != nil {
		t.Fatalf("reopen of an open library: %v", err)
	}
	if now, err := lib.LatestChangeSeq(ctx); err != nil || now != head || reopens.Load() != 0 {
		t.Fatalf("head %d -> %d (err %v), hook fired %d times; want nothing announced", head, now, err, reopens.Load())
	}
}

// TestDroppedHandoffStillAnnouncesTheReopen: a client that dies holding the hand-off
// reopens the server through the crash path, which runs the same reopen hook. The
// catalog is the one it suspended, so no catalog row is written.
func TestDroppedHandoffStillAnnouncesTheReopen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sock := testsock.Path(t)
	var reopens atomic.Int32
	var replaced atomic.Bool
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath: filepath.Join(t.TempDir(), "catalog.db"), IPCSocket: sock,
		OnReopen: func(_ context.Context, ev waxbin.ReopenEvent) {
			replaced.Store(ev.Replaced)
			reopens.Add(1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	serveLib(t, ctx, lib, sock)
	head, err := lib.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c := dialWhenReady(t, sock)
	if err := c.MaintenanceBegin(ctx); err != nil {
		t.Fatalf("maintenance begin: %v", err)
	}
	_ = c.Close()
	for deadline := time.Now().Add(asyncTestTimeout); reopens.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the server did not reopen after the client dropped the hand-off")
		}
	}
	if rows, err := lib.Changes(ctx, head); err != nil || len(rows) != 0 || replaced.Load() {
		t.Fatalf("changes after the drop = %+v (err %v), replaced %v; want none and the catalog kept", rows, err, replaced.Load())
	}
}

// TestServeProxiedRunSetKind: run_set_kind starts the kind change as a job in the server
// and hands back its pid; the finished job's result decodes to the KindReport, and a
// request the server refuses keeps its class on the wire without starting a job.
func TestServeProxiedRunSetKind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	for n := 1; n <= 2; n++ {
		librivoxPart(t, filepath.Join(root, "Jane Austen", "Persuasion", fmt.Sprintf("%02d.mp3", n)), n)
	}
	sock := testsock.Path(t)
	lib := openServed(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root, sock)
	c := dialWhenReady(t, sock)
	one, two := itemPIDByTitle(t, ctx, lib, "Chapter 01"), itemPIDByTitle(t, ctx, lib, "Chapter 02")

	if _, err := c.RunSetKind(ctx, proxy.SetKindParams{ItemPIDs: []string{"01ZZZZZZZZZZZZZZZZZZZZZZZZ"}, Kind: "book"}); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Fatalf("run_set_kind of an unknown item = %v, want CodeNotFound", err)
	}
	if _, err := c.RunSetKind(ctx, proxy.SetKindParams{ItemPIDs: []string{string(one)}, Kind: "episode"}); !waxerr.Is(err, waxerr.CodeInvalid) ||
		waxerr.ReasonOf(err) != waxbin.ReasonKindBadTarget {
		t.Fatalf("run_set_kind to an episode = %v (reason %q), want CodeInvalid naming the target kind", err, waxerr.ReasonOf(err))
	}
	jobPID, err := c.RunSetKind(ctx, proxy.SetKindParams{ItemPIDs: []string{string(one), string(two)}, Kind: "book", WriteBack: true,
		LockBy: &proxy.LockHolder{Source: string(model.SourceEnrichment), Provider: "musicbrainz"}})
	if err != nil {
		t.Fatalf("run_set_kind: %v", err)
	}
	job := waitForJobDone(t, ctx, lib, jobPID)
	if job.Kind != "set-kind" || job.TargetType != "item" || job.TargetPID != one {
		t.Errorf("job = %s on %s %s, want set-kind on item %s", job.Kind, job.TargetType, job.TargetPID, one)
	}
	var rep waxbin.KindReport
	if err := json.Unmarshal([]byte(job.Result), &rep); err != nil {
		t.Fatalf("job result %q: %v", job.Result, err)
	}
	if !slices.Equal(rep.Converted, []model.PID{one}) || rep.Absorbed[two] != one {
		t.Errorf("report = %+v, want chapter 1 converted and chapter 2 absorbed into it", rep)
	}
	if v, err := lib.Get(ctx, one); err != nil || v.Kind != model.KindBook {
		t.Errorf("item = %+v (err %v), want the book", v, err)
	}
	if row := kindRow(t, ctx, lib, one); row == nil || row.LockSource != model.SourceEnrichment || row.LockProvider != "musicbrainz" {
		t.Errorf("kind row = %+v, want it locked by the service the request named", row)
	}
}

// TestServeProxiedAddRootAllowsAnAbsentRoot: add_root refuses a root that does not exist
// unless the request allows it to be absent, the option reaching the server's AddRoot.
func TestServeProxiedAddRootAllowsAnAbsentRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sock := testsock.Path(t)
	lib := openServed(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir(), sock)
	c := dialWhenReady(t, sock)
	missing := filepath.Join(t.TempDir(), "later")
	if _, err := c.AddRoot(ctx, proxy.AddRootParams{Path: missing, Mode: "in-place"}); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("add_root of a missing folder = %v, want CodeInvalid", err)
	}
	added, err := c.AddRoot(ctx, proxy.AddRootParams{Path: missing, Mode: "in-place", AllowAbsent: true})
	if err != nil || added.DisplayRoot != missing {
		t.Fatalf("add_root allowing it absent = %+v, %v; want it registered", added, err)
	}
	if libs, err := lib.Libraries(ctx); err != nil || len(libs) != 2 {
		t.Fatalf("server libraries = %d (err %v), want the added root", len(libs), err)
	}
}

// TestServeProxiedRemoveRoot: run_remove_root removes a library from the server's catalog
// as a job whose result reports what it did, and the server's own configured root is
// refused unless forced, before any job starts.
func TestServeProxiedRemoveRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rootA, rootB := t.TempDir(), t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	writeFile(t, filepath.Join(rootB, "b.mp3"), testaudio.BuildMP3("In B", "Artist", "Album", 1))
	lib := openServedRW(t, ctx, db, rootA, sock)
	c := dialWhenReady(t, sock)
	b, err := c.AddRoot(ctx, proxy.AddRootParams{Path: rootB, Mode: "in-place"})
	if err != nil {
		t.Fatalf("add root: %v", err)
	}
	jobPID, err := c.RunScan(ctx, proxy.ScanParams{LibraryPID: string(b.PID)})
	if err != nil {
		t.Fatalf("run scan: %v", err)
	}
	waitForJobDone(t, ctx, lib, jobPID)

	jobPID, err = c.RunRemoveRoot(ctx, proxy.RemoveRootParams{LibraryPID: string(b.PID)})
	if err != nil {
		t.Fatalf("run remove root: %v", err)
	}
	job := waitForJobDone(t, ctx, lib, jobPID)
	var res model.RemoveRootReport
	if err := json.Unmarshal([]byte(job.Result), &res); err != nil || job.Kind != "remove-root" ||
		res.Root != rootB || res.FilesDetached != 1 || res.ItemsArchived != 1 {
		t.Errorf("job %s result = %+v (err %v), want the one file and item under %s", job.Kind, res, err, rootB)
	}
	libs, err := lib.Libraries(ctx)
	if err != nil || len(libs) != 1 || libs[0].DisplayRoot != rootA {
		t.Fatalf("server libraries = %+v (err %v), want only %s", libs, err, rootA)
	}
	if _, err := c.RunRemoveRoot(ctx, proxy.RemoveRootParams{LibraryPID: string(libs[0].PID)}); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("remove the server's configured root = %v, want CodeInvalid before any job starts", err)
	}
}

// TestServeSetsAPlaceholderMark marks a track's cover a placeholder over the socket and
// unmarks it again; a picture the catalog does not hold is not found.
func TestServeSetsAPlaceholderMark(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "Album", "Song.mp3"), testaudio.BuildMP3("Song", "Artist", "Album", 1))
	lib := openServedRW(t, ctx, db, root, sock)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatal(err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Song")
	if err := lib.SetItemArt(ctx, pid, model.ArtRoleFront, coverPNG(t), waxbin.ArtEditOptions{Lock: model.LockOff}); err != nil {
		t.Fatal(err)
	}
	ref := model.EntityRef{Type: model.ArtTrack, PID: pid}
	hash := frontOf(t, ctx, lib, ref)
	c := dialWhenReady(t, sock)
	for _, on := range []bool{true, false} {
		if changed, err := c.SetArtPlaceholder(ctx, hash, on); err != nil || !changed {
			t.Fatalf("proxied mark %v = %v (err %v), want it moved", on, changed, err)
		}
		if prov, err := lib.ArtProvenance(ctx, ref, model.ArtRoleFront); err != nil || prov.Placeholder != on {
			t.Errorf("after the proxied mark %v the cover reads %+v (err %v)", on, prov, err)
		}
	}
	if _, err := c.SetArtPlaceholder(ctx, "no-such-picture", true); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("an unknown picture = %v, want CodeNotFound", err)
	}
}

// TestServeProxiedCancelJob: cancel_job stops a job the server runs, whose row then says it
// was canceled on request with what it did so far; a job that has ended needs nothing, and
// an unknown pid is not found.
func TestServeProxiedCancelJob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	sock := testsock.Path(t)
	writeFile(t, filepath.Join(root, "a.mp3"), testaudio.BuildMP3("One", "Held Artist", "Held", 1))
	asked := make(chan struct{}, 1)
	held := &enrich.Mock{ProviderName: "fanart", Caps: enrich.CapArtistArt,
		EnrichFunc: func(ctx context.Context, _ enrich.Request) (*enrich.Candidate, error) {
			select {
			case asked <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}}
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath:              filepath.Join(t.TempDir(), "catalog.db"),
		Roots:               []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		IPCSocket:           sock,
		EnrichmentProviders: []enrich.Provider{held},
	})
	if err != nil {
		t.Fatalf("open served library: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatal(err)
	}
	serveLib(t, ctx, lib, sock)
	c := dialWhenReady(t, sock)
	phases := []string{string(model.EnrichPhaseArtistArt)}
	job, err := c.RunEnrich(ctx, proxy.EnrichParams{Phases: phases, ForcePhases: phases})
	if err != nil {
		t.Fatalf("run_enrich: %v", err)
	}
	<-asked
	if err := c.CancelJob(ctx, job); err != nil {
		t.Fatalf("cancel_job: %v", err)
	}
	deadline := time.Now().Add(asyncTestTimeout)
	var row *model.Job
	for {
		if row, err = lib.Job(ctx, job); err != nil {
			t.Fatal(err)
		}
		if row.State != model.JobRunning || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if row.State != model.JobCanceled || row.ErrorReason != jobs.ReasonCancelRequested || row.Result == "" {
		t.Fatalf("enrich after cancel_job = %+v, want canceled on request with its result", row)
	}
	if err := c.CancelJob(ctx, job); err != nil {
		t.Errorf("cancel_job of an ended job = %v, want nil", err)
	}
	if err := c.CancelJob(ctx, model.NewPID()); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("cancel_job of an unknown pid = %v, want CodeNotFound", err)
	}
}

// TestServeProxiedBookParts: run_book_parts files a part into a book as a job in the server,
// whose result is the report, and a refused change starts no job.
func TestServeProxiedBookParts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	sock := testsock.Path(t)
	for i := 1; i <= 2; i++ {
		writeFile(t, filepath.Join(root, "Author", "Tome", fmt.Sprintf("0%d.mp3", i)), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: fmt.Sprintf("Chapter %d", i), Artist: "Author", AlbumArtist: "Author", Album: "Tome", Track: i,
			TXXX: []testaudio.TXXXFrame{{Desc: "NARRATOR", Value: "Reader"}}, Audio: testaudio.AudioWithSeed(byte(i))}))
	}
	stray := filepath.Join(root, "Other", "stray.mp3")
	writeFile(t, stray, testaudio.BuildMP3WithAudio("Stray", "Someone", "Wrong", 9, testaudio.AudioWithSeed(30)))
	lib := openServed(t, ctx, db, root, sock)
	c := dialWhenReady(t, sock)
	tome := itemPIDByTitle(t, ctx, lib, "Tome")
	files, err := lib.ItemFiles(ctx, itemPIDByTitle(t, ctx, lib, "Stray"))
	if err != nil || len(files) != 1 {
		t.Fatalf("stray files = %+v (err %v)", files, err)
	}
	file := files[0].FilePID
	job, err := c.RunBookParts(ctx, proxy.BookPartsParams{Changes: []proxy.BookPartParams{{FilePID: string(file), BookPID: string(tome), Part: 3}}})
	if err != nil {
		t.Fatalf("run_book_parts: %v", err)
	}
	var rep waxbin.BookPartsReport
	if err := json.Unmarshal([]byte(waitForJobDone(t, ctx, lib, job).Result), &rep); err != nil || rep.Files[file] != tome {
		t.Fatalf("job result %+v (err %v), want the file in Tome", rep, err)
	}
	if _, err := c.RunBookParts(ctx, proxy.BookPartsParams{Changes: []proxy.BookPartParams{{FilePID: string(file), BookPID: string(file)}}}); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("a change naming no item = %v, want CodeNotFound", err)
	}
}

// TestServeCarriesWhoseLockItIs: each call that can lock takes the holder it names across the
// socket, and one that names nobody records its own.
func TestServeCarriesWhoseLockItIs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	sock := testsock.Path(t)
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3("Song", "Alpha", "Album", 1))
	writeFile(t, filepath.Join(root, "tome.mp3"), testaudio.BuildMP3WithAudio("Tome", "Beta", "Tome", 1, testaudio.AudioWithSeed(9)))
	lib := openServed(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root, sock)
	song := itemPIDByTitle(t, ctx, lib, "Song")
	book := itemPIDByTitle(t, ctx, lib, "Tome")
	if _, err := lib.SetItemKind(ctx, []model.PID{book}, model.KindBook, waxbin.KindOptions{}); err != nil {
		t.Fatal(err)
	}
	v, err := lib.Get(ctx, song)
	if err != nil {
		t.Fatal(err)
	}
	c := dialWhenReady(t, sock)

	service := model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}
	user := model.Attribution{Source: model.SourceUser}
	png := coverPNG(t)
	type call struct {
		name string
		do   func(lock model.LockWrite, by model.Attribution) error
		item model.PID         // whose field the lock is on
		et   model.MergeEntity // or the entity's
		pid  model.PID
		on   string
	}
	force := model.ForceAll
	for _, k := range []call{
		{name: "edit_fields", item: song, on: "title", do: func(l model.LockWrite, _ model.Attribution) error {
			_, err := c.EditFields(ctx, song, map[string]string{"title": "Song"}, false, user, l, force, model.AlbumTarget{}, nil)
			return err
		}},
		{name: "edit_many_fields", item: song, on: "year", do: func(l model.LockWrite, _ model.Attribution) error {
			_, err := c.EditManyFields(ctx, []model.PID{song}, map[string]string{"year": "2001"}, false, user, l, force, false, model.AlbumTarget{}, nil)
			return err
		}},
		{name: "edit_batch", item: song, on: "comment", do: func(l model.LockWrite, _ model.Attribution) error {
			_, err := c.EditBatch(ctx, []proxy.ItemFieldsEdit{{ItemPID: string(song), Fields: map[string]string{"comment": "x"}}}, false, user, l, force, false)
			return err
		}},
		{name: "set_credits", item: song, on: "credit.composer", do: func(l model.LockWrite, _ model.Attribution) error {
			_, err := c.SetCredits(ctx, song, "composer", []string{"Gamma"}, false, user, l, force, false)
			return err
		}},
		{name: "set_credits_batch", item: song, on: "credit.producer", do: func(l model.LockWrite, _ model.Attribution) error {
			_, err := c.SetCreditsBatch(ctx, []proxy.ItemCreditsEdit{{ItemPID: string(song), Role: "producer", Names: []string{"Gamma"}}}, false, user, l, force, false)
			return err
		}},
		{name: "set_lyrics", item: song, on: "lyrics", do: func(l model.LockWrite, _ model.Attribution) error {
			return c.SetLyrics(ctx, song, &model.Lyrics{Unsynced: "la"}, l, force)
		}},
		{name: "set_chapters", item: book, on: "chapters", do: func(l model.LockWrite, _ model.Attribution) error {
			return c.SetChapters(ctx, book, []model.Chapter{{Title: "One"}}, l, force)
		}},
		{name: "set_item_art", item: song, on: "art", do: func(l model.LockWrite, _ model.Attribution) error {
			_, err := c.SetItemArt(ctx, song, model.ArtRoleFront, png, "", user, l, force, false)
			return err
		}},
		{name: "set_tags", item: song, on: "tag.MOOD", do: func(l model.LockWrite, _ model.Attribution) error {
			_, err := c.SetTags(ctx, song, []model.TagEdit{{Key: "MOOD", Values: []string{"calm"}}}, user, l, force, false)
			return err
		}},
		{name: "set_acquisition", item: song, on: "acquisition", do: func(l model.LockWrite, _ model.Attribution) error {
			_, err := c.SetAcquisition(ctx, song, model.AcquisitionInput{SourceType: model.SourceManual}, l, force, false)
			return err
		}},
		{name: "clear_acquisition", item: book, on: "acquisition", do: func(l model.LockWrite, _ model.Attribution) error {
			if _, err := c.SetAcquisition(ctx, book, model.AcquisitionInput{SourceType: model.SourceManual}, model.LockUnchanged.By(nil), model.ForceAll, false); err != nil {
				return err
			}
			_, err := c.ClearAcquisition(ctx, book, l, force, false)
			return err
		}},
		{name: "rename_entity", item: song, on: "album", do: func(l model.LockWrite, _ model.Attribution) error {
			_, err := c.RenameEntity(ctx, model.MergeAlbum, v.AlbumPID, map[string]string{"album": "Album"}, false, user, l, force)
			return err
		}},
		{name: "lock", item: song, on: "isrc", do: func(_ model.LockWrite, by model.Attribution) error {
			return c.Lock(ctx, song, by, []string{"isrc"})
		}},
		{name: "set_art_lock", item: song, on: "art.back", do: func(_ model.LockWrite, by model.Attribution) error {
			_, err := c.SetArtLock(ctx, model.ArtTrack, song, model.ArtRoleBack, true, by)
			return err
		}},
		{name: "set_entity_art", et: model.MergeArtist, pid: v.ArtistPID, on: "art", do: func(l model.LockWrite, _ model.Attribution) error {
			_, err := c.SetEntityArt(ctx, model.ArtArtist, v.ArtistPID, model.ArtRoleFront, png, "", user, l, force, false)
			return err
		}},
		{name: "edit_entity", et: model.MergeArtist, pid: v.ArtistPID, on: "sort", do: func(l model.LockWrite, _ model.Attribution) error {
			_, err := c.EditEntity(ctx, model.MergeArtist, v.ArtistPID, map[string]string{"sort": "A"}, false, user, l, force, false)
			return err
		}},
		{name: "lock_entity", et: model.MergeArtist, pid: v.ArtistPID, on: "mbid", do: func(_ model.LockWrite, by model.Attribution) error {
			return c.LockEntity(ctx, model.MergeArtist, v.ArtistPID, by, []string{"mbid"})
		}},
	} {
		holder := func() model.Attribution {
			t.Helper()
			if k.et != "" {
				rows, err := lib.EntityCuration(ctx, k.et, k.pid)
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range rows {
					if r.Field == k.on && r.Locked {
						return model.Attribution{Source: r.LockSource, Provider: r.LockProvider}
					}
				}
				return model.Attribution{}
			}
			rows, err := lib.Provenance(ctx, k.item)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				if r.Field == k.on && r.Locked {
					return model.Attribution{Source: r.LockSource, Provider: r.LockProvider}
				}
			}
			return model.Attribution{}
		}
		if err := k.do(model.LockOn.By(&service), service); err != nil {
			t.Errorf("%s: %v", k.name, err)
		} else if got := holder(); got != service {
			t.Errorf("%s: the lock is %+v's, want the service's it named", k.name, got)
		}
		if err := k.do(model.LockOn.By(nil), model.Attribution{}); err != nil {
			t.Errorf("%s: %v", k.name, err)
		} else if got := holder(); got != user {
			t.Errorf("%s: the lock is %+v's, want the person's who made the call", k.name, got)
		}
		if strings.HasPrefix(k.name, "lock") || k.name == "set_art_lock" {
			continue // these set a lock and are refused by none
		}
		// The person's lock stands now: a force for services' alone meets it, and says so.
		force = model.ForceServices
		if err := k.do(model.LockUnchanged.By(nil), user); !waxerr.Is(err, waxerr.CodeLocked) || waxerr.ReasonOf(err) != model.ReasonUserLock {
			t.Errorf("%s: a force for services over a person's lock: %v, want it refused for that", k.name, err)
		}
		force = model.ForceAll
		if err := k.do(model.LockOn.By(&service), service); err != nil {
			t.Errorf("%s: %v", k.name, err)
		}
		force = model.ForceServices
		if err := k.do(model.LockUnchanged.By(nil), user); err != nil {
			t.Errorf("%s: a force for services over a service's lock: %v", k.name, err)
		}
		force = model.ForceAll
	}
	if err := c.UnlockEntity(ctx, model.MergeArtist, v.ArtistPID, []string{"mbid"}); err != nil {
		t.Fatal(err)
	}
	rows, err := lib.EntityCuration(ctx, model.MergeArtist, v.ArtistPID)
	if err != nil || slices.ContainsFunc(rows, func(r model.EntityCuration) bool { return r.Field == "mbid" }) {
		t.Errorf("rows after unlock_entity = %+v (err %v), want the id's gone", rows, err)
	}
}
