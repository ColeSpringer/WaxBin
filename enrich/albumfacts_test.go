package enrich_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/store/sqlite"
)

// editionDoc is a release as a lookup by its id returns it: two labels, one of them listed twice,
// on two CDs.
const editionDoc = `{"id":"` + relOneMBID + `","title":"Wish You Were Here","barcode":"` + relBarcode + `","country":"GB",
	"media":[{"format":"CD"},{"format":"CD"}],"label-info":[
		{"catalog-number":"SHVL 814","label":{"name":"Harvest"}},
		{"catalog-number":"PC-33453","label":{"name":"Columbia"}},
		{"catalog-number":"[none]","label":{"name":"Harvest"}},
		{"catalog-number":null,"label":null}]}`

// identified is a track whose file names the release relOneMBID, changed by set.
func identified(set func(*model.Track)) model.Track {
	tr := model.Track{Artist: "Pink Floyd", AlbumArtist: "Pink Floyd", Album: "Wish You Were Here", TrackNo: 1,
		MBReleaseGroupID: relRGMBID, MBReleaseID: relOneMBID}
	if set != nil {
		set(&tr)
	}
	return tr
}

// edition reads the album's five values, and curated the rows saying who gave them.
func edition(t *testing.T, db *sql.DB) string {
	t.Helper()
	return scalarStr(t, db, `SELECT COALESCE(label,'')||'|'||COALESCE(catalog_number,'')||'|'||COALESCE(barcode,'')||'|'||COALESCE(country,'')||'|'||COALESCE(media,'') FROM album`)
}

func curated(t *testing.T, db *sql.DB) string {
	t.Helper()
	return scalarStr(t, db, `SELECT COALESCE(GROUP_CONCAT(field||' '||source||'/'||COALESCE(provider,'')||CASE found WHEN 1 THEN ' found' ELSE '' END, ', ' ORDER BY field), '')
		FROM entity_curation WHERE entity_type = 'album' AND field <> 'mbid'`)
}

// TestAnIdentifiedAlbumTakesItsReleasesFacts: the release an album's id names says the rest of its
// edition, whoever gave the id. It is asked about once.
func TestAnIdentifiedAlbumTakesItsReleasesFacts(t *testing.T) {
	t.Parallel()
	const full = "Harvest; Columbia|SHVL 814; PC-33453|" + relBarcode + "|GB|CD"
	const found = "barcode enrichment/musicbrainz found, catalog_number enrichment/musicbrainz found, country enrichment/musicbrainz found, label enrichment/musicbrainz found, media enrichment/musicbrainz found"
	for _, c := range []struct {
		name  string
		track model.Track
		doc   string
		want  string
		rows  string
	}{
		{"its files name the release", identified(nil), editionDoc, full, found},
		{"matched by its barcode in the same pass", identified(func(tr *model.Track) { tr.MBReleaseID, tr.Barcode = "", relBarcode }), editionDoc, full,
			"catalog_number enrichment/musicbrainz found, country enrichment/musicbrainz found, label enrichment/musicbrainz found, media enrichment/musicbrainz found"},
		{"what the files say stands", identified(func(tr *model.Track) { tr.Label, tr.Media = "EMI", "SACD" }), editionDoc,
			"EMI|SHVL 814; PC-33453|" + relBarcode + "|GB|SACD",
			"barcode enrichment/musicbrainz found, catalog_number enrichment/musicbrainz found, country enrichment/musicbrainz found"},
		{"a set of a CD and a DVD", identified(nil), `{"id":"` + relOneMBID + `","media":[{"format":"CD"},{"format":"DVD"}]}`, "||||", ""},
		{"a disc of no known format", identified(nil), `{"id":"` + relOneMBID + `","media":[{"format":"CD"},{}]}`, "||||", ""},
		{"on no label", identified(nil), `{"id":"` + relOneMBID + `","barcode":"","country":"XW","media":[{"format":"Digital Media"}],
			"label-info":[{"catalog-number":"[none]","label":{"name":"[no label]"}}]}`, "|||XW|Digital Media",
			"country enrichment/musicbrainz found, media enrichment/musicbrainz found"},
		{"a barcode that is none", identified(nil), `{"id":"` + relOneMBID + `","barcode":"12345"}`, "||||", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			st, dbPath, lib := openStore(t)
			seedAlbumTrack(t, st, lib.ID, "ess-a", c.track)
			mb := newRelMock(t, "["+releaseDoc(relOneMBID, relBarcode, "")+"]")
			mb.known = map[string]string{relOneMBID: c.doc}
			svc := newRelService(st, mb.server.URL)
			res, err := svc.Run(ctx, enrich.RunOptions{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if res.AlbumFactsEnriched != 1 || res.AlbumFactsMatched != 1 || len(res.Reach.AlbumIDs) == 0 {
				t.Errorf("looked up %d releases and found %d, reaching %v, want the one album", res.AlbumFactsEnriched, res.AlbumFactsMatched, res.Reach.AlbumIDs)
			}
			db := roDB(t, dbPath)
			if got := edition(t, db); got != c.want {
				t.Errorf("the album has %q, want %q", got, c.want)
			}
			if got := curated(t, db); got != c.rows {
				t.Errorf("its values are given by %q, want %q", got, c.rows)
			}
			before := mb.requests
			if _, err := svc.Run(ctx, enrich.RunOptions{}, nil); err != nil {
				t.Fatal(err)
			}
			if mb.requests != before {
				t.Errorf("a second pass made %d requests, want none", mb.requests-before)
			}
		})
	}
}

// TestFactsLeaveWhatAPersonOrAnotherProviderGave: an edit, a lock on nothing and a label another
// provider found stand.
func TestFactsLeaveWhatAPersonOrAnotherProviderGave(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStore(t)
	seedAlbumTrack(t, st, lib.ID, "ess-a", identified(nil))
	db := roDB(t, dbPath)
	album := model.PID(scalarStr(t, db, "SELECT pid FROM album"))
	if err := st.ApplyAlbumFields(ctx, model.AlbumFieldsEnrichment{AlbumID: int64(scalarInt(t, db, "SELECT id FROM album")), PID: album, Matched: true, Provider: "discogs",
		Fields: map[string]string{"label": "Harvest Records"}}); err != nil {
		t.Fatal(err)
	}
	for field, e := range map[string]struct {
		value string
		lock  model.LockChange
	}{"country": {"US", model.LockUnchanged}, "catalog_number": {"", model.LockOn}} {
		if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{field: e.value}, model.Attribution{Source: model.SourceUser}, e.lock.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
	}
	mb := newRelMock(t, "[]")
	mb.known = map[string]string{relOneMBID: editionDoc}
	if _, err := newRelService(st, mb.server.URL).Run(ctx, enrich.RunOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := edition(t, db), "Harvest Records||"+relBarcode+"|US|CD"; got != want {
		t.Errorf("the album has %q, want %q", got, want)
	}
	if got, want := curated(t, db), "barcode enrichment/musicbrainz found, catalog_number user/, country user/, label enrichment/discogs found, media enrichment/musicbrainz found"; got != want {
		t.Errorf("its values are given by %q, want %q", got, want)
	}
}

// TestAReleaseMusicBrainzLacksIsAskedForAgainInAMonth: the marker of a miss falls due.
func TestAReleaseMusicBrainzLacksIsAskedForAgainInAMonth(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStore(t)
	seedAlbumTrack(t, st, lib.ID, "ess-a", identified(nil))
	mb := newRelMock(t, "[]")
	pass := func(retryAfter time.Duration) *enrich.Result {
		t.Helper()
		res, err := enrich.New(st, enrich.Config{Contact: "test@example.com", MinRequestInterval: time.Millisecond, MusicBrainzBaseURL: mb.server.URL,
			RetryMissesAfter: retryAfter}, nil).Run(ctx, enrich.RunOptions{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := pass(0); res.AlbumFactsEnriched != 1 || res.AlbumFactsMatched != 0 {
		t.Fatalf("the first pass looked up %d and found %d, want a miss", res.AlbumFactsEnriched, res.AlbumFactsMatched)
	}
	mb.known = map[string]string{relOneMBID: editionDoc}
	if res := pass(retryWindow); res.AlbumFactsEnriched != 0 {
		t.Error("a pass inside the window asked again")
	}
	backdateMisses(t, dbPath, retryAge)
	if res := pass(retryWindow); res.AlbumFactsMatched != 1 || res.Retried == 0 {
		t.Errorf("a pass past the window found %d releases and retried %d lookups, want the one", res.AlbumFactsMatched, res.Retried)
	}
	if got := scalarStr(t, roDB(t, dbPath), "SELECT label FROM album"); got != "Harvest; Columbia" {
		t.Errorf("label = %q, want both", got)
	}
}

// TestAScopedRunFillsAnAlbumAtOnce: an id pasted into the album editor, then a run on the album,
// which asks whatever an earlier pass found.
func TestAScopedRunFillsAnAlbumAtOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStore(t)
	seedAlbumTrack(t, st, lib.ID, "ess-a", identified(func(tr *model.Track) { tr.MBReleaseID = "" }))
	mb := newRelMock(t, "[]")
	svc := newRelService(st, mb.server.URL)
	if res, err := svc.Run(ctx, enrich.RunOptions{}, nil); err != nil || res.AlbumFactsEnriched != 0 {
		t.Fatalf("a pass looked up %d releases (err %v), want none for an album of no id", res.AlbumFactsEnriched, err)
	}
	db := roDB(t, dbPath)
	album := model.PID(scalarStr(t, db, "SELECT pid FROM album"))
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": relOneMBID}, model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	mb.known = map[string]string{relOneMBID: editionDoc}
	scope := &model.EnrichScope{AlbumIDs: []int64{int64(scalarInt(t, db, "SELECT id FROM album"))}}
	var last float64
	res, err := svc.Run(ctx, enrich.RunOptions{Scope: scope}, func(p float64, _ string) error { last = p; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if res.AlbumFactsMatched != 1 || last != 1 {
		t.Errorf("the run found %d releases and ended at %v", res.AlbumFactsMatched, last)
	}
	if got := edition(t, db); got != "Harvest; Columbia|SHVL 814; PC-33453|"+relBarcode+"|GB|CD" {
		t.Errorf("the album has %q", got)
	}
}

// TestAGuessedReleasesFactsAreCreditedToTheGuess: the edition tier picked the release by its medium
// and country, so what it brings is as much a guess as the id.
func TestAGuessedReleasesFactsAreCreditedToTheGuess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStore(t)
	seedAlbumTrack(t, st, lib.ID, "ess-a", identified(func(tr *model.Track) { tr.MBReleaseID, tr.Media, tr.Country = "", "CD", "GB" }))
	mb := newRelMock(t, "[]")
	mb.browsePages = []string{browsePage(2, browseDoc(relOneMBID, []string{"CD"}, "GB", ""), browseDoc(relTwoMBID, []string{"CD"}, "US", ""))}
	mb.known = map[string]string{relOneMBID: editionDoc}
	if _, err := newRelService(st, mb.server.URL).Run(ctx, enrich.RunOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	const guess = "enrichment/musicbrainz:edition found"
	if got, want := curated(t, roDB(t, dbPath)), "barcode "+guess+", catalog_number "+guess+", label "+guess; got != want {
		t.Errorf("the values are given by %q, want %q", got, want)
	}
}

// TestABookOnNoLabelHasNoPublisher: MusicBrainz names a self-published audiobook's label so.
func TestABookOnNoLabelHasNoPublisher(t *testing.T) {
	t.Parallel()
	for labels, want := range map[string]string{
		`{"label":{"name":"[no label]"}}`:                                      "",
		`{"label":{"name":"[no label]"}},{"label":{"name":"Audible Studios"}}`: "Audible Studios",
		`{"label":{"name":"Audible Studios"}},{"label":{"name":"Brilliance"}}`: "Audible Studios",
	} {
		t.Run(want+"/"+labels, func(t *testing.T) {
			t.Parallel()
			st, dbPath, lib := openStore(t)
			seedReleasedBook(t, st, lib.ID, relOneMBID)
			mb := newRelMock(t, "[]")
			mb.known = map[string]string{relOneMBID: `{"id":"` + relOneMBID + `","asin":"B002V0QUOC","label-info":[` + labels + `]}`}
			res, err := newRelService(st, mb.server.URL).Run(context.Background(), enrich.RunOptions{}, nil)
			if err != nil || res.BooksMatched != 1 {
				t.Fatalf("result %+v (err %v), want the book matched", res, err)
			}
			if got := scalarStr(t, roDB(t, dbPath), "SELECT publisher FROM book"); got != want {
				t.Errorf("publisher = %q, want %q", got, want)
			}
		})
	}
}

func seedReleasedBook(t *testing.T, st *sqlite.Store, libID int64, mbid string) {
	t.Helper()
	if _, err := st.PutScannedBook(context.Background(), model.PutScannedBookInput{
		LibraryID: libID,
		File: model.File{Path: []byte("/lib/book.m4b"), DisplayPath: "/lib/book.m4b", RelPath: []byte("book.m4b"), Kind: model.FileAudio, Size: 100, MTimeNS: 1,
			DurationMS: 300000, ContentHash: "c-book", EssenceHash: "book", ScanState: model.ScanIndexed},
		Item: model.PlayableItem{Kind: model.KindBook, State: model.StatePresent, Title: "The Hobbit", IdentityKey: "book:hobbit"},
		Book: model.Book{Author: "J.R.R. Tolkien", Authors: []string{"J.R.R. Tolkien"}, MBID: mbid},
	}); err != nil {
		t.Fatal(err)
	}
}
