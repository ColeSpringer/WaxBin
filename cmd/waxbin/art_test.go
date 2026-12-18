package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/art"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// TestArtRoleViewsJSON pins the `art roles --json` payload shape. The field names are
// part of the CLI contract, and the omitempty set is what makes a lock with no
// artifact readable: it arrives as a locked role with no image rather than one
// wearing a zero size and an empty format, which is the state the command exists to
// report and the only one no other JSON read can reach for a playlist or a podcast.
// roleLocked rides beside locked so a per-role pin control can tell an auxiliary slot
// held by its own pin from one held by the front cover's.
func TestArtRoleViewsJSON(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(artRoleViews([]model.ArtRoleInfo{
		{
			Role: model.ArtRoleBack, Format: "png", Width: 500, Height: 500,
			SourceHash: "h1", Attribution: model.Attribution{Source: model.SourceUser}, UpdatedAt: 7,
			Locked: true,
		},
		{Role: model.ArtRoleFront, Attribution: model.Attribution{Source: model.SourceUser},
			UpdatedAt: 9, Locked: true, RoleLocked: true},
		{Role: model.ArtRoleFront, Format: "jpeg", SourceHash: "h2", Placeholder: true,
			Attribution: model.Attribution{Source: model.SourceTag}, UpdatedAt: 11},
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"role":"back","format":"png","width":500,"height":500,"sourceHash":"h1",` +
		`"source":"user","updatedAt":"7","locked":true,"roleLocked":false},` +
		`{"role":"front","source":"user","updatedAt":"9","locked":true,"roleLocked":true},` +
		`{"role":"front","format":"jpeg","sourceHash":"h2","placeholder":true,"source":"tag","updatedAt":"11","locked":false,"roleLocked":false}]`
	if string(b) != want {
		t.Errorf("json = %s\nwant %s", b, want)
	}
}

// TestArtViewKeySet pins the `art --json` field names, which are the CLI contract. Both
// producers are checked against one list, so a field reaching one payload and not the
// other, or reaching either without a decision, fails here rather than in a consumer's
// parser. artView adding `box` was itself an unpinned change to this payload.
func TestArtViewKeySet(t *testing.T) {
	t.Parallel()
	want := []string{"box", "bytes", "derived", "format", "height", "level", "memberPid", "placeholder", "provider",
		"source", "sourceHash", "sourceUrl", "thumbnail", "updatedAt", "width"}
	views := map[string]map[string]any{
		"artView":         artView(&model.ArtProvenance{Format: "png"}, false, 0),
		"artViewFromBlob": artViewFromBlob(&model.ArtBlob{Format: "png", Box: 192, Thumbnail: true}),
	}
	for name, v := range views {
		got := make([]string, 0, len(v))
		for k := range v {
			got = append(got, k)
		}
		sort.Strings(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s keys = %v, want %v", name, got, want)
		}
	}
}

// TestArtViewReportsTheRungServed pins the field a client needs to make sense of a
// picture wider than the --size it asked for. The resolve rounds the box up to a
// ladder rung, so the width alone does not say which request would land on these same
// bytes; box does. A sizeless read asked for no rung and reports none.
func TestArtViewReportsTheRungServed(t *testing.T) {
	t.Parallel()
	sized := artView(&model.ArtProvenance{Format: "png", Width: 192, Height: 144}, true, 192)
	if got := sized["box"]; got != 192 {
		t.Errorf("box = %v, want 192 (the rung 187 rounds up to)", got)
	}
	sizeless := artView(&model.ArtProvenance{Format: "png", Width: 400, Height: 300}, false, 0)
	if got := sizeless["box"]; got != 0 {
		t.Errorf("box = %v, want 0 for a sizeless read", got)
	}
}

// TestParseArtLockRole pins the --role mapping on `art lock`/`art unlock`. An omitted
// flag is the front cover, whose lock is the entity's own; spelling "front" out is
// refused and points at dropping the flag, so there is one way to say it.
func TestParseArtLockRole(t *testing.T) {
	t.Parallel()
	if got, err := parseArtLockRole("lock", ""); err != nil || got != model.ArtRoleFront {
		t.Errorf("empty --role = %q (err %v), want front", got, err)
	}
	for _, role := range []model.ArtRole{model.ArtRoleBack, model.ArtRoleDisc,
		model.ArtRoleBooklet, model.ArtRoleBackground} {
		if got, err := parseArtLockRole("lock", string(role)); err != nil || got != role {
			t.Errorf("--role %s = %q (err %v), want it through", role, got, err)
		}
	}
	_, err := parseArtLockRole("lock", "front")
	if !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("--role front = %v, want CodeInvalid", err)
	}
	if !strings.Contains(err.Error(), "drop --role to lock it") {
		t.Errorf("refusal = %q, want it to point at dropping the flag", err)
	}
	if _, err := parseArtLockRole("unlock", "sleeve"); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("--role sleeve = %v, want CodeInvalid", err)
	}
}

// TestArtLockLine pins what `art lock`/`art unlock` reports. The unlock cases are the
// point: releasing an auxiliary role's pin while the entity's whole art pin stands opens
// nothing, and saying "unlocked" there leaves a user wondering why enrichment still skips
// the slot. Each such line names the command that would actually open it.
func TestArtLockLine(t *testing.T) {
	t.Parallel()
	const pid = model.PID("01ABC")
	cases := []struct {
		name   string
		change model.ArtLockChange
		lock   bool
		role   model.ArtRole
		want   string
	}{
		{
			name: "lock", change: model.ArtLockChange{Changed: true, StillLocked: true},
			lock: true, role: model.ArtRoleBack,
			want: "locked release_group back art for 01ABC\n",
		},
		{
			name: "lock again", change: model.ArtLockChange{StillLocked: true},
			lock: true, role: model.ArtRoleBack,
			want: "release_group back art for 01ABC was already locked\n",
		},
		{
			name: "unlock opens the slot", change: model.ArtLockChange{Changed: true},
			role: model.ArtRoleBack,
			want: "unlocked release_group back art for 01ABC\n",
		},
		{
			name: "unlock under the whole pin", change: model.ArtLockChange{Changed: true, StillLocked: true},
			role: model.ArtRoleBack,
			want: "unlocked release_group back art for 01ABC; the slot is still locked by the entity's whole art lock\n" +
				"(waxbin art unlock 01ABC --type release_group)\n",
		},
		{
			name: "unlock a role with no pin of its own", change: model.ArtLockChange{StillLocked: true},
			role: model.ArtRoleBack,
			want: "release_group back art for 01ABC had no lock of its own; the slot is still locked by the entity's whole art lock\n" +
				"(waxbin art unlock 01ABC --type release_group)\n",
		},
		{
			name: "unlock an already-open slot", change: model.ArtLockChange{},
			role: model.ArtRoleBack,
			want: "release_group back art for 01ABC had no lock of its own\n",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			past := "unlocked"
			if c.lock {
				past = "locked"
			}
			got := artLockLine(c.change, c.lock, past, model.ArtReleaseGroup, c.role, pid)
			if got != c.want {
				t.Errorf("line = %q\nwant %q", got, c.want)
			}
		})
	}
}

// TestArtHashesNamesTheCoverEachEntityDraws drives `art hashes` over a track with a
// cover, its album, which holds none of its own and answers with the track's, and a pid
// that names nothing: each line names the picture and the level that answered, and says
// when the album borrowed it from a member and when it stands in for a cover.
func TestArtHashesNamesTheCoverEachEntityDraws(t *testing.T) {
	t.Parallel()
	db, root, pid := creditCLIFixture(t)
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	cover := filepath.Join(t.TempDir(), "cover.png")
	if err := os.WriteFile(cover, img.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLIJSON(t, db, root, "art", "set", string(pid), "--file", cover); err != nil {
		t.Fatalf("art set: %v", err)
	}
	want := art.Hash(img.Bytes())

	const nobody = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	// Rows are read as maps, which tell a key left out from a false one: a row with a
	// cover carries every field, so a reader can select on a false one.
	type hashRow = map[string]any
	rows := func(args ...string) (string, []hashRow) {
		t.Helper()
		out, err := runCLIJSON(t, db, root, append([]string{"art", "hashes"}, args...)...)
		if err != nil {
			t.Fatalf("art hashes %v: %v", args, err)
		}
		var env struct {
			Data struct {
				Type   string    `json:"type"`
				Hashes []hashRow `json:"hashes"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatalf("art hashes printed %q: %v", out, err)
		}
		return env.Data.Type, env.Data.Hashes
	}
	if typ, h := rows(string(pid), nobody); typ != "track" || !reflect.DeepEqual(h, []hashRow{
		{"pid": string(pid), "sourceHash": want, "level": "track", "derived": false, "placeholder": false},
		{"pid": nobody},
	}) {
		t.Errorf("art hashes = %s %v, want the track's own cover and nothing for the unknown pid", typ, h)
	}

	shown, err := runCLIJSON(t, db, root, "show", string(pid))
	if err != nil {
		t.Fatalf("show: %v", err)
	}
	var item struct {
		Data struct {
			Item struct {
				AlbumPID string `json:"albumPid"`
			} `json:"item"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(shown), &item); err != nil || item.Data.Item.AlbumPID == "" {
		t.Fatalf("show printed %q (err %v), want the track's album pid", shown, err)
	}
	album := item.Data.Item.AlbumPID
	text, err := runCLIText(t, db, root, "art", "hashes", album, nobody, "--type", "album")
	if err != nil {
		t.Fatalf("art hashes --type album: %v", err)
	}
	if wantText := album + " " + want + " album derived\n" + nobody + " -\n"; text != wantText {
		t.Errorf("art hashes --type album printed %q, want %q", text, wantText)
	}

	// Marked a stand-in, the same picture still answers, and says so.
	if _, err := runCLIText(t, db, root, "art", "placeholder", string(pid)); err != nil {
		t.Fatalf("art placeholder: %v", err)
	}
	if _, h := rows(album, "--type", "album"); !reflect.DeepEqual(h, []hashRow{
		{"pid": album, "sourceHash": want, "level": "album", "derived": true, "placeholder": true},
	}) {
		t.Errorf("art hashes --type album = %v, want the member's cover marked a placeholder", h)
	}
	text, err = runCLIText(t, db, root, "art", "hashes", string(pid))
	if err != nil {
		t.Fatalf("art hashes: %v", err)
	}
	if wantText := string(pid) + " " + want + " track placeholder\n"; text != wantText {
		t.Errorf("art hashes printed %q, want %q", text, wantText)
	}

	// The album's card and its facet bucket carry the same hash.
	info, err := runCLIJSON(t, db, root, "entity", "info", "album", album)
	if err != nil {
		t.Fatalf("entity info: %v", err)
	}
	var card struct {
		Data entityInfoView `json:"data"`
	}
	if err := json.Unmarshal([]byte(info), &card); err != nil || card.Data.ArtHash != want {
		t.Errorf("entity info printed artHash %q (err %v), want %s", card.Data.ArtHash, err, want)
	}
	faceted, err := runCLIJSON(t, db, root, "facet", "--group-by", "album")
	if err != nil {
		t.Fatalf("facet: %v", err)
	}
	var facet struct {
		Data facetView `json:"data"`
	}
	if err := json.Unmarshal([]byte(faceted), &facet); err != nil || len(facet.Data.Buckets) != 1 ||
		facet.Data.Buckets[0].ArtHash != want {
		t.Errorf("facet printed %+v (err %v), want the album's bucket with artHash %s", facet.Data, err, want)
	}
	// And so do the track and the album a search finds.
	found, err := runCLIJSON(t, db, root, "search", "Song")
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	var hits struct {
		Data searchView `json:"data"`
	}
	if err := json.Unmarshal([]byte(found), &hits); err != nil || len(hits.Data.Tracks) != 1 || len(hits.Data.Albums) != 1 ||
		hits.Data.Tracks[0].ArtHash != want || hits.Data.Albums[0].ArtHash != want {
		t.Errorf("search printed %+v (err %v), want the track and its album with artHash %s", hits.Data, err, want)
	}
}

// TestArtPlaceholderMarksTheItemsCover marks a track's own cover by its pid and unmarks
// it by its hash, and `art roles` and `art --json` report the mark in between.
func TestArtPlaceholderMarksTheItemsCover(t *testing.T) {
	t.Parallel()
	db, root, pid := creditCLIFixture(t)
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	cover := filepath.Join(t.TempDir(), "cover.png")
	if err := os.WriteFile(cover, img.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLIJSON(t, db, root, "art", "set", string(pid), "--file", cover); err != nil {
		t.Fatalf("art set: %v", err)
	}
	hash := art.Hash(img.Bytes())
	text, err := runCLIText(t, db, root, "art", "placeholder", string(pid))
	if err != nil || text != "marked "+hash+" as a placeholder\n" {
		t.Fatalf("art placeholder printed %q (err %v)", text, err)
	}
	if text, err := runCLIText(t, db, root, "art", "placeholder", string(pid)); err != nil || text != hash+" was already marked\n" {
		t.Errorf("a second mark printed %q (err %v)", text, err)
	}
	roles, err := runCLIText(t, db, root, "art", "roles", string(pid))
	if err != nil || !strings.Contains(roles, "png 4x4 placeholder") {
		t.Errorf("art roles printed %q (err %v), want the front marked", roles, err)
	}
	out, err := runCLIJSON(t, db, root, "art", string(pid))
	if err != nil {
		t.Fatalf("art --json: %v", err)
	}
	var env struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || env.Data["placeholder"] != true {
		t.Errorf("art --json printed %s (err %v), want placeholder true", out, err)
	}
	if text, err := runCLIText(t, db, root, "art", "placeholder", "--hash", hash, "--off"); err != nil || text != "unmarked "+hash+"\n" {
		t.Errorf("art placeholder --off printed %q (err %v)", text, err)
	}
	if _, err := runCLIText(t, db, root, "art", "placeholder", string(pid), "--hash", hash); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("a pid and a hash = %v, want CodeInvalid", err)
	}
}

// TestArtPlaceholderNamesWhatIsMissing: the command takes a track or book pid or a
// --hash, and each wrong shape is told what it got wrong.
func TestArtPlaceholderNamesWhatIsMissing(t *testing.T) {
	t.Parallel()
	db, root, _ := creditCLIFixture(t)
	_, err := runCLIText(t, db, root, "art", "placeholder")
	if !waxerr.Is(err, waxerr.CodeInvalid) || strings.Contains(err.Error(), "not both") || !strings.Contains(err.Error(), "--hash") {
		t.Errorf("art placeholder with nothing named = %v, want it asked for a pid or a --hash", err)
	}
	_, err = runCLIText(t, db, root, "art", "placeholder", "01M8AJ40MQQYQZWV43E94G08PX", "--hash", "x")
	if !waxerr.Is(err, waxerr.CodeInvalid) || !strings.Contains(err.Error(), "not both") {
		t.Errorf("art placeholder with both named = %v, want it told to name one", err)
	}
}
