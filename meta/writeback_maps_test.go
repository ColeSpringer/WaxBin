package meta

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testimage"
	"github.com/colespringer/waxbin/model"
	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
)

// tinyPNG returns a small valid PNG for cover-embed tests.
func tinyPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatalf("png: %v", err)
	}
	return buf.Bytes()
}

// TestBookFieldTagKeys pins the book field-to-tag-key map an audiobook write-back uses.
// A book maps the same catalog fields to DIFFERENT tags than a track (title→ALBUM,
// author→ALBUMARTIST), so the two maps must stay distinct.
func TestBookFieldTagKeys(t *testing.T) {
	t.Parallel()
	want := map[string][]string{
		"title":       {"ALBUM"},
		"author":      {"ALBUMARTIST"},
		"narrator":    {"NARRATOR", "COMPOSER"},
		"genre":       {"GENRE"},
		"year":        {"RECORDINGDATE"},
		"date":        {"RECORDINGDATE"},
		"subtitle":    {"SUBTITLE"},
		"edition":     {"EDITION"},
		"description": {"DESCRIPTION"},
	}
	for field, wantKeys := range want {
		got, ok := BookFieldTagKeys(field)
		if !ok {
			t.Errorf("BookFieldTagKeys(%q): want a mapping", field)
			continue
		}
		if len(got) != len(wantKeys) {
			t.Errorf("BookFieldTagKeys(%q) = %v, want %v", field, got, wantKeys)
			continue
		}
		for i := range got {
			if got[i] != wantKeys[i] {
				t.Errorf("BookFieldTagKeys(%q)[%d] = %q, want %q", field, i, got[i], wantKeys[i])
			}
		}
	}
	// A book's title is ALBUM, not the track's TITLE. The two maps must not collude.
	if k, _ := BookFieldTagKeys("title"); k[0] == "TITLE" {
		t.Error("book title must map to ALBUM, not TITLE")
	}
	// series alone has no key here: it packs a name and a sequence into one GROUPING
	// value through BookSeriesTagKey. Every other book field round-trips; subtitle,
	// edition, and description were the last to gain a key PromoteBookFields reads back.
	if _, ok := BookFieldTagKeys("series"); ok {
		t.Error("BookFieldTagKeys(series): want no mapping (BookSeriesTagKey carries it)")
	}
	// The identifier trio must round-trip: every key written here is one
	// PromoteBookFields reads back, or a rescan silently clears the value.
	for field, want := range map[string]string{
		"asin": "ASIN", "isbn": "ISBN", "publisher": "LABEL", "mbid": "MUSICBRAINZ_ALBUMID"} {
		got, ok := BookFieldTagKeys(field)
		if !ok || len(got) != 1 || got[0] != want {
			t.Errorf("BookFieldTagKeys(%q) = %v (ok=%v), want [%s]", field, got, ok, want)
		}
	}
}

// TestEntityFieldTagKey pins the entity-curation field fan-out keys, per entity type, and
// that model.EntityFieldWritable, which decides what an entity edit owes its member
// files, names the same fields and an artist's id, which is written beside the credits.
func TestEntityFieldTagKey(t *testing.T) {
	t.Parallel()
	cases := []struct {
		et    model.MergeEntity
		field string
		want  string
		ok    bool
	}{
		{model.MergeAlbum, "sort", "ALBUMSORT", true},
		{model.MergeAlbum, "barcode", "BARCODE", true},
		{model.MergeAlbum, "label", "LABEL", true},
		{model.MergeAlbum, "catalog_number", "CATALOGNUMBER", true},
		// Country fans because every disc of a release shares one and WaxLabel v1.3.0
		// made RELEASECOUNTRY canonical; media does not, being a per-medium tag the
		// fan-out would stamp over a DVD medium's tracks.
		{model.MergeAlbum, "country", "RELEASECOUNTRY", true},
		{model.MergeAlbum, "media", "", false},
		{model.MergeArtist, "sort", "ARTISTSORT", true},
		// An album's and a group's id fan, since a scan joins the row holding the id in its
		// column. An artist's has no tag of its own: a file lists it with everybody else's in
		// the credit. A release group's sort and type stay DB-only.
		{model.MergeAlbum, "mbid", "MUSICBRAINZ_ALBUMID", true},
		{model.MergeReleaseGroup, "mbid", "MUSICBRAINZ_RELEASEGROUPID", true},
		{model.MergeArtist, "mbid", "", false},
		{model.MergeReleaseGroup, "sort", "", false},
		{model.MergeReleaseGroup, "type", "", false},
	}
	for _, c := range cases {
		got, ok := EntityFieldTagKey(c.et, c.field)
		if got != c.want || ok != c.ok {
			t.Errorf("EntityFieldTagKey(%s, %q) = %q, %v; want %q, %v", c.et, c.field, got, ok, c.want, c.ok)
		}
		listed := c.et == model.MergeArtist && c.field == "mbid"
		if w := model.EntityFieldWritable(c.et, c.field); w != (c.ok || listed) {
			t.Errorf("model.EntityFieldWritable(%s, %q) = %v, want %v", c.et, c.field, w, c.ok || listed)
		}
	}
}

// TestRetargetedTagKeysMatchWaxLabel: model.RetargetedTagKeys, which decides that a custom
// tag under a key owes its file nothing, lists exactly the custom keys WaxLabel's edit
// aliases write onto another field on every format, and RetargetedTagKey names that field.
// A spelling only one format treats as a field is ApplyCustomTag's to refuse.
func TestRetargetedTagKeysMatchWaxLabel(t *testing.T) {
	t.Parallel()
	var want []string
	for _, k := range tag.KnownKeys() {
		for _, alias := range tag.KeyAliases(k) {
			canon, ok := model.CanonicalTagKey(alias)
			if !ok || model.IsReservedTagKey(canon) {
				continue
			}
			want = append(want, canon)
			if to, ok := RetargetedTagKey(canon); !ok || to != string(k) {
				t.Errorf("RetargetedTagKey(%q) = %q, %v; want %q, true", canon, to, ok, k)
			}
		}
	}
	slices.Sort(want)
	if got := model.RetargetedTagKeys(); !slices.Equal(got, want) {
		t.Errorf("model.RetargetedTagKeys() = %v, want WaxLabel's custom-key aliases %v", got, want)
	}
	for _, k := range []string{"MOOD", "RELEASESTATUS", "TITLESORT", "TIT3"} {
		if to, ok := RetargetedTagKey(k); ok {
			t.Errorf("RetargetedTagKey(%q) = %q, want it written as itself", k, to)
		}
		if model.IsRetargetedTagKey(k) {
			t.Errorf("model.IsRetargetedTagKey(%q) = true, want false", k)
		}
	}
}

// TestFileStampsAreNoCustomTags: every key model holds back as a file stamp is one WaxLabel
// says describes the file and not the work, so none is a tag a user would miss, and a file
// as ffmpeg converts one from an MP4 reads with the tags a person gave it alone.
func TestFileStampsAreNoCustomTags(t *testing.T) {
	t.Parallel()
	stamps := model.FileStampTagKeys()
	if len(stamps) == 0 {
		t.Fatal("no file stamps")
	}
	for _, k := range stamps {
		if !tag.Key(k).DescribesOwnAudio() {
			t.Errorf("%s is reserved as a file stamp, and WaxLabel copies it as metadata of the work", k)
		}
		if canon, ok := model.CanonicalTagKey(k); !ok || canon != k || !model.IsReservedTagKey(k) {
			t.Errorf("%s: canonical %q, reserved %v; want itself, reserved", k, canon, model.IsReservedTagKey(k))
		}
	}
	p := writeTemp(t, "converted.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Video", TXXX: []testaudio.TXXXFrame{
		{Desc: "major_brand", Value: "isom"}, {Desc: "minor_version", Value: "512"}, {Desc: "compatible_brands", Value: "isomiso2avc1mp41"},
		{Desc: "handler_name", Value: "SoundHandler"}, {Desc: "BPS-eng", Value: "128000"}, {Desc: "_STATISTICS_TAGS-eng", Value: "BPS DURATION"},
		{Desc: "MP3GAIN_MINMAX", Value: "089,179"}, {Desc: "R128_TRACK_GAIN", Value: "-1280"}, {Desc: "MOOD", Value: "calm"},
	}}))
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string][]string{"MOOD": {"calm"}}; !maps.EqualFunc(fm.Tags.Custom, want, slices.Equal) {
		t.Errorf("custom tags = %v, want %v", fm.Tags.Custom, want)
	}
}

// TestPackSeriesGroupingRoundTrip checks PackSeriesGrouping is the inverse of the
// scanner's parseSeries, so a series+sequence written to GROUPING reads back unchanged.
func TestPackSeriesGroupingRoundTrip(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, seq string }{
		{"Foundation", "2"},
		{"Foundation", "1.5"},
		{"Middle-earth", ""},
		{"Area 51", ""},  // a name ending in a number, no sequence
		{"Area 51", "3"}, // a name ending in a number, with a sequence
	}
	for _, c := range cases {
		packed := PackSeriesGrouping(c.name, c.seq)
		gotName, gotSeq := parseSeries(packed)
		if gotName != c.name || gotSeq != c.seq {
			t.Errorf("PackSeriesGrouping(%q,%q)=%q -> parseSeries=(%q,%q), want (%q,%q)",
				c.name, c.seq, packed, gotName, gotSeq, c.name, c.seq)
		}
	}
	// An empty name clears the tag.
	if got := PackSeriesGrouping("", "5"); got != "" {
		t.Errorf("PackSeriesGrouping(empty name) = %q, want empty", got)
	}
}

// TestApplyPictureRoundTrip embeds a front cover and reads it back, and confirms a
// re-embed of identical bytes is a no-op and the audio essence is preserved.
func TestApplyPictureRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "song.mp3")
	if err := os.WriteFile(path, testaudio.BuildMP3("Song", "Artist", "Album", 1), 0o644); err != nil {
		t.Fatal(err)
	}
	r := NewReader()
	before, err := r.Read(ctx, path)
	if err != nil {
		t.Fatalf("read before: %v", err)
	}

	cover := tinyPNG(t)
	w := NewWriter()
	res, err := w.ApplyPicture(ctx, path, PictureEdit{Data: cover})
	if err != nil {
		t.Fatalf("apply picture: %v", err)
	}
	if !res.Changed || res.ContentHash == "" {
		t.Fatalf("picture write result = %+v, want changed", res)
	}
	// The write says what a read of the file takes as its cover from here on.
	sameAsARead := func(when string, said *model.ArtImage) {
		t.Helper()
		fm, err := r.Read(ctx, path)
		if err != nil {
			t.Fatalf("%s: read: %v", when, err)
		}
		switch {
		case said == nil || fm.CoverArt == nil:
			if said != nil || fm.CoverArt != nil {
				t.Errorf("%s: the write says cover %v and a read finds %v", when, said != nil, fm.CoverArt != nil)
			}
		case !bytes.Equal(said.Data, fm.CoverArt.Data) || said.Source != model.SourceTag:
			t.Errorf("%s: the write names another picture than the one a read finds", when)
		}
	}
	sameAsARead("after the embed", res.Cover)

	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		t.Fatalf("reparse: %v", err)
	}
	pics := doc.Pictures()
	if len(pics) != 1 || pics[0].Type != waxlabel.PicFrontCover || len(pics[0].Data) == 0 {
		t.Fatalf("embedded pictures = %+v, want one front cover", pics)
	}

	// The tag/picture write must not alter the audio essence.
	after, err := r.Read(ctx, path)
	if err != nil {
		t.Fatalf("read after: %v", err)
	}
	if before.EssenceHash == "" || after.EssenceHash != before.EssenceHash {
		t.Errorf("essence changed by picture write: before=%s after=%s", before.EssenceHash, after.EssenceHash)
	}

	// Re-embedding the same bytes is a no-op.
	res2, err := w.ApplyPicture(ctx, path, PictureEdit{Data: cover})
	if err != nil {
		t.Fatalf("apply picture no-op: %v", err)
	}
	if res2.Changed {
		t.Error("identical re-embed reported Changed=true")
	}

	// Embed a second, non-front picture directly (file now has a front + a back cover),
	// then clear via ApplyPicture: the clear must remove ONLY the front cover.
	doc3, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		t.Fatalf("reparse for back cover: %v", err)
	}
	plan, err := doc3.Edit().
		AddPicture(waxlabel.Picture{Type: waxlabel.PicBackCover, Data: tinyPNG(t)}).
		Prepare(waxlabel.WithVerifyEssence())
	if err != nil {
		t.Fatalf("prepare back cover: %v", err)
	}
	if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
		t.Fatalf("embed back cover: %v", err)
	}
	cleared, err := w.ApplyPicture(ctx, path, PictureEdit{Clear: true})
	if err != nil {
		t.Fatalf("clear picture: %v", err)
	}
	pics2 := mustPictures(t, ctx, path)
	if len(pics2) != 1 || pics2[0].Type != waxlabel.PicBackCover {
		t.Errorf("pictures after front-cover clear = %+v, want only the back cover to survive", pics2)
	}
	// A read falls back to the back cover, and the write says so, where taking the file
	// for bare would leave the catalog recording a cover no read finds.
	if cleared.Cover == nil {
		t.Error("the clear says the file holds no picture a read would take, with a back cover left in it")
	}
	sameAsARead("after the clear", cleared.Cover)
	again, err := w.ApplyPicture(ctx, path, PictureEdit{Clear: true})
	if err != nil || again.Changed {
		t.Fatalf("a second clear = %+v (err %v), want a no-op", again, err)
	}
	sameAsARead("after a clear that changed nothing", again.Cover)
}

// TestApplyPictureKeepsTheCoverInPlace: a new front cover takes the place of the old one,
// so a file holding a front and a back cover still opens with the front, which a player
// that shows the first picture it finds puts on screen.
func TestApplyPictureKeepsTheCoverInPlace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name string
		data []byte
	}{
		{"song.mp3", testaudio.BuildMP3("Song", "Artist", "Album", 1)},
		{"song.flac", testaudio.EncodeAs(t, "flac", "", 8000, testaudio.ReferenceSignal(8000, time.Second))},
	} {
		path := filepath.Join(t.TempDir(), c.name)
		if err := os.WriteFile(path, c.data, 0o644); err != nil {
			t.Fatal(err)
		}
		doc, err := waxlabel.ParseFile(ctx, path)
		if err != nil {
			t.Fatalf("%s: parse: %v", c.name, err)
		}
		plan, err := doc.Edit().
			AddPicture(waxlabel.Picture{Type: waxlabel.PicFrontCover, Data: testimage.TexturedPNG(t, 8, 8, 1)}).
			AddPicture(waxlabel.Picture{Type: waxlabel.PicBackCover, Data: testimage.TexturedPNG(t, 8, 8, 2)}).
			Prepare(waxlabel.WithVerifyEssence())
		if err != nil {
			t.Fatalf("%s: prepare: %v", c.name, err)
		}
		if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
			t.Fatalf("%s: stage the covers: %v", c.name, err)
		}

		cover := testimage.TexturedPNG(t, 8, 8, 3)
		if _, err := NewWriter().ApplyPicture(ctx, path, PictureEdit{Data: cover}); err != nil {
			t.Fatalf("%s: apply picture: %v", c.name, err)
		}
		pics := mustPictures(t, ctx, path)
		if len(pics) != 2 || pics[0].Type != waxlabel.PicFrontCover || !bytes.Equal(pics[0].Data, cover) ||
			pics[1].Type != waxlabel.PicBackCover {
			var got []string
			for _, p := range pics {
				got = append(got, p.Type.String())
			}
			t.Errorf("%s: pictures after the cover change = %v, want the new front cover first and the back cover after it", c.name, got)
		}
	}
}

// TestApplyPictureOverALegacyCover: a write keeps a legacy container, so on an MP3 whose
// only cover is in its APEv2 tag a clear has nothing of the file's own to remove: it says
// a read still finds that cover and reports the clear lost. A set gives the file a cover
// of its own, which a read takes from then on.
func TestApplyPictureOverALegacyCover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	legacy := testimage.TexturedPNG(t, 8, 8, 7)
	path := filepath.Join(t.TempDir(), "ape.mp3")
	if err := os.WriteFile(path, append(testaudio.DefaultAudio(), testaudio.APEv2Tag(
		testaudio.APEv2Item("Cover Art (Front)", true, append([]byte("cover.png\x00"), legacy...)))...), 0o644); err != nil {
		t.Fatal(err)
	}
	w := NewWriter()
	cleared, err := w.ApplyPicture(ctx, path, PictureEdit{Clear: true})
	if err != nil || cleared.Changed || cleared.Cover == nil || !bytes.Equal(cleared.Cover.Data, legacy) {
		t.Fatalf("clear = %+v (err %v), want no rewrite and the legacy cover still read", cleared, err)
	}
	if !slices.ContainsFunc(cleared.Warnings, func(wn model.TagWriteWarning) bool {
		return wn.Unrepresented && wn.Code == LegacyCoverWarningCode
	}) {
		t.Errorf("clear warnings = %+v, want the kept legacy cover reported lost", cleared.Warnings)
	}
	cover := testimage.TexturedPNG(t, 8, 8, 9)
	set, err := w.ApplyPicture(ctx, path, PictureEdit{Data: cover})
	if err != nil || !set.Changed || set.Cover == nil || !bytes.Equal(set.Cover.Data, cover) {
		t.Fatalf("set = %+v (err %v), want the new cover written and named", set, err)
	}
	if fm, err := NewReader().Read(ctx, path); err != nil || fm.CoverArt == nil || !bytes.Equal(fm.CoverArt.Data, cover) {
		t.Errorf("read after the set: cover %+v (err %v), want the file's own new cover", fm.CoverArt, err)
	}
}

func mustPictures(t *testing.T, ctx context.Context, path string) []waxlabel.Picture {
	t.Helper()
	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		t.Fatalf("reparse %s: %v", path, err)
	}
	return doc.Pictures()
}

// TestDerivedSortPairsFollowTheKind: a track's title spelling is TITLESORT and its album's
// ALBUMSORT, while a book's title spelling is ALBUMSORT, since its title is the album tag.
func TestDerivedSortPairsFollowTheKind(t *testing.T) {
	t.Parallel()
	tagOf := func(kind model.Kind, field string) []string {
		var out []string
		for _, p := range DerivedSortPairs(kind) {
			if p.Field == field {
				out = append(out, p.TagKey)
			}
		}
		return out
	}
	for _, c := range []struct {
		kind  model.Kind
		field string
		want  []string
	}{
		{model.KindTrack, "title", []string{"TITLESORT"}},
		{model.KindTrack, "album", []string{"ALBUMSORT"}},
		{model.KindTrack, "album_artist", []string{"ALBUMARTISTSORT"}},
		{model.KindBook, "title", []string{"ALBUMSORT"}},
		{model.KindBook, "author", []string{"ALBUMARTISTSORT", "ARTISTSORT"}},
		{model.KindEpisode, "title", nil},
	} {
		if got := tagOf(c.kind, c.field); !slices.Equal(got, c.want) {
			t.Errorf("%s %s pairs = %v, want %v", c.kind, c.field, got, c.want)
		}
	}
}
