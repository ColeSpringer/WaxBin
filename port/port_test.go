package port_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/port"
	"github.com/colespringer/waxbin/waxerr"
)

func TestSnapshotRoundTrip(t *testing.T) {
	t.Parallel()
	libs := []*model.Library{{PID: "L1", DisplayRoot: "/music", Mode: model.ModeManaged, Profile: "waxbin-native"}}
	items := []*model.ItemView{{PID: "I1", Kind: model.KindTrack, State: model.StatePresent, Title: "Song", Artist: "A",
		MBID: "rec-1", ISRC: "USRC17607839", BPM: 128, Media: "CD", Label: "Harvest; EMI", CatalogNumber: "SHVL 804", Barcode: "077774600125", Country: "GB", Year: 2011, Date: "2011-09-26", OriginalDate: "1973-03"}}
	rating := 80
	plays := []model.PlayState{{UserPID: "U1", ItemPID: "I1", PlayCount: 2, Starred: true, HasRating: true, Rating: rating}}
	sessions := []model.PlaySession{
		{PID: "S1", UserPID: "U1", ItemPID: "I1", StartedAt: 1 << 60, EndedAt: 1<<60 + 5, MsPlayed: 240000, Client: "lastfm"},
		{PID: "S2", UserPID: "U1", ItemPID: "I1", StartedAt: 1<<60 + 9}, // still open
	}

	snap := port.BuildSnapshot(12, 1700000000, libs, items, plays, sessions, nil, nil)
	if snap.Manifest.Format != port.ExportFormat || snap.Manifest.Items != 1 || snap.Manifest.PlayStates != 1 || snap.Manifest.PlaySessions != 2 {
		t.Fatalf("manifest wrong: %+v", snap.Manifest)
	}

	var buf bytes.Buffer
	if err := port.WriteSnapshot(&buf, snap); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := port.ReadSnapshot(&buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(got.Items) != 1 || got.Items[0].Title != "Song" {
		t.Fatalf("items round-trip wrong: %+v", got.Items)
	}
	if got.Items[0].MBID != "rec-1" || got.Items[0].ISRC != "USRC17607839" {
		t.Errorf("item ids round-trip wrong: %+v", got.Items[0])
	}
	if got.Items[0].BPM != 128 {
		t.Errorf("bpm round-trip = %d, want 128", got.Items[0].BPM)
	}
	if got.Manifest.Version != port.ExportVersion {
		t.Errorf("manifest version = %d, want %d", got.Manifest.Version, port.ExportVersion)
	}
	if got.Items[0].Media != "CD" || got.Items[0].OriginalDate != "1973-03" {
		t.Errorf("medium and original date round-trip = %q and %q, want CD and 1973-03", got.Items[0].Media, got.Items[0].OriginalDate)
	}
	if got.Items[0].Year != 2011 || got.Items[0].Date != "2011-09-26" {
		t.Errorf("year and date round-trip = %d and %q, want 2011 and 2011-09-26", got.Items[0].Year, got.Items[0].Date)
	}
	if got := got.Items[0]; got.Label != "Harvest; EMI" || got.CatalogNumber != "SHVL 804" || got.Barcode != "077774600125" || got.Country != "GB" {
		t.Errorf("edition round-trip = %q, %q, %q, %q", got.Label, got.CatalogNumber, got.Barcode, got.Country)
	}
	if port.ExportVersion != 16 {
		t.Errorf("ExportVersion = %d, want 16 now that a track's edition is carried", port.ExportVersion)
	}
	if got.PlayState[0].Rating == nil || *got.PlayState[0].Rating != 80 {
		t.Fatalf("rating round-trip wrong: %+v", got.PlayState[0])
	}
	if len(got.PlaySessions) != 2 {
		t.Fatalf("sessions round-trip wrong: %+v", got.PlaySessions)
	}
	if s := got.PlaySessions[0]; s.PID != "S1" || s.UserPID != "U1" || s.ItemPID != "I1" ||
		s.StartedAtNS != 1<<60 || s.EndedAtNS != 1<<60+5 || s.MsPlayed != 240000 || s.Client != "lastfm" {
		t.Errorf("session round-trip = %+v, want every recorded value back", s)
	}
	if s := got.PlaySessions[1]; s.EndedAtNS != 0 || s.MsPlayed != 0 {
		t.Errorf("open session round-trip = %+v, want no end and no play time", s)
	}
}

// TestSnapshotCarriesTotalsAndSortSpellings: version 9 carries a track's track and disc
// totals, a book's part total, and the sort spellings as stated, each left out when empty.
func TestSnapshotCarriesTotalsAndSortSpellings(t *testing.T) {
	t.Parallel()
	items := []*model.ItemView{
		{PID: "T1", Kind: model.KindTrack, State: model.StatePresent, Title: "Prelude", TrackNo: 3, TrackTotal: 12,
			DiscNo: 1, DiscTotal: 2, ArtistSort: "Gould, Glenn", ComposerSort: "Bach, Johann Sebastian",
			TitleSort: "Prelude, The", AlbumSort: "Bach, Goldberg", AlbumArtistSort: "Gould, Glenn"},
		{PID: "B1", Kind: model.KindBook, State: model.StatePresent, Title: "Earthsea", PartTotal: 9,
			AuthorSort: "Le Guin, Ursula K.", TitleSort: "Earthsea Cycle"},
		{PID: "T2", Kind: model.KindTrack, State: model.StatePresent, Title: "Bare"},
	}
	snap := port.BuildSnapshot(12, 1700000000, nil, items, nil, nil, nil, nil)
	var buf bytes.Buffer
	if err := port.WriteSnapshot(&buf, snap); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := port.ReadSnapshot(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if tr := got.Items[0]; tr.TrackTotal != 12 || tr.DiscTotal != 2 || tr.ArtistSort != "Gould, Glenn" ||
		tr.ComposerSort != "Bach, Johann Sebastian" || tr.TitleSort != "Prelude, The" || tr.AlbumSort != "Bach, Goldberg" ||
		tr.AlbumArtistSort != "Gould, Glenn" {
		t.Errorf("track = %+v, want its totals and spellings", tr)
	}
	if bk := got.Items[1]; bk.PartTotal != 9 || bk.AuthorSort != "Le Guin, Ursula K." || bk.TitleSort != "Earthsea Cycle" {
		t.Errorf("book = %+v, want its part total and its author and title spellings", bk)
	}
	var raw struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(buf.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"trackTotal", "discTotal", "partTotal", "artistSort", "composerSort", "authorSort"} {
		if _, ok := raw.Items[2][k]; ok {
			t.Errorf("a bare track encoded %s: %v", k, raw.Items[2])
		}
	}
}

// TestSnapshotCarriesTheArchiveReason: version 11 carries what archived an item, and an
// item that is not archived encodes none.
func TestSnapshotCarriesTheArchiveReason(t *testing.T) {
	t.Parallel()
	items := []*model.ItemView{
		{PID: "A1", Kind: model.KindTrack, State: model.StateArchived, ArchiveReason: model.ArchiveRootRemoved, Title: "Gone"},
		{PID: "P1", Kind: model.KindTrack, State: model.StatePresent, Title: "Here"},
	}
	var buf bytes.Buffer
	if err := port.WriteSnapshot(&buf, port.BuildSnapshot(12, 1700000000, nil, items, nil, nil, nil, nil)); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := port.ReadSnapshot(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got.Items[0].ArchiveReason != "root-removed" {
		t.Errorf("archived item = %+v, want its reason", got.Items[0])
	}
	if strings.Count(buf.String(), "archiveReason") != 1 {
		t.Errorf("snapshot = %s, want archiveReason on the archived item alone", buf.String())
	}
}

// TestSnapshotSessionTimesEncodeAsStrings pins the listening log's timestamps to the
// same quoted decimal encoding as every other unix-ns field, and keeps an open
// session's absent end out of the document rather than writing it as "0".
func TestSnapshotSessionTimesEncodeAsStrings(t *testing.T) {
	t.Parallel()
	sessions := []model.PlaySession{
		{PID: "S1", UserPID: "U1", ItemPID: "I1", StartedAt: 1 << 60, EndedAt: 1<<60 + 5, MsPlayed: 10},
		{PID: "S2", UserPID: "U1", ItemPID: "I1", StartedAt: 1<<60 + 9},
	}
	snap := port.BuildSnapshot(12, 1700000000, nil, nil, nil, sessions, nil, nil)
	var buf bytes.Buffer
	if err := port.WriteSnapshot(&buf, snap); err != nil {
		t.Fatalf("write: %v", err)
	}
	var raw struct {
		PlaySessions []map[string]any `json:"playSessions"`
	}
	if err := json.Unmarshal(buf.Bytes(), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if raw.PlaySessions[0]["startedAtNs"] != "1152921504606846976" || raw.PlaySessions[0]["endedAtNs"] != "1152921504606846981" {
		t.Errorf("session times encoded as %v, want quoted decimal strings", raw.PlaySessions[0])
	}
	if _, ok := raw.PlaySessions[1]["endedAtNs"]; ok {
		t.Errorf("an open session encoded an end: %v", raw.PlaySessions[1])
	}
}

// TestItemExportCarriesNoLibraryHandle pins the intent in ItemExport's doc comment.
// ItemView now projects a library pid, so copying it across is a change someone could
// reasonably make; this is what says it would be wrong.
func TestItemExportCarriesNoLibraryHandle(t *testing.T) {
	t.Parallel()
	libs := []*model.Library{{PID: "L1", DisplayRoot: "/music", Mode: model.ModeManaged, Profile: "waxbin-native"}}
	items := []*model.ItemView{{PID: "I1", Kind: model.KindTrack, State: model.StatePresent,
		Title: "Song", LibraryPID: "L1"}}

	snap := port.BuildSnapshot(12, 1700000000, libs, items, nil, nil, nil, nil)
	// Marshal the items alone, so the library pid in the top-level Libraries array
	// cannot mask a leak here.
	encoded, err := json.Marshal(snap.Items)
	if err != nil {
		t.Fatalf("marshal items: %v", err)
	}
	if strings.Contains(string(encoded), "L1") {
		t.Errorf("marshalled items carry the library pid: %s", encoded)
	}
	if len(snap.Libraries) != 1 || snap.Libraries[0].PID != "L1" {
		t.Errorf("libraries = %+v, want the one root as a top-level entry", snap.Libraries)
	}
}

// TestItemExportCarriesNoSplitArtistCredit is the sibling of the library-handle test
// above, for the same reason: a track's credit now fans out to one artist row each,
// and copying that list into the flat per-item record is a change someone could
// reasonably make. Only the combined display crosses.
func TestItemExportCarriesNoSplitArtistCredit(t *testing.T) {
	t.Parallel()
	items := []*model.ItemView{{PID: "I1", Kind: model.KindTrack, State: model.StatePresent,
		Title: "Empire State of Mind", Artist: "Jay-Z feat. Alicia Keys"}}

	snap := port.BuildSnapshot(12, 1700000000, nil, items, nil, nil, nil, nil)
	encoded, err := json.Marshal(snap.Items)
	if err != nil {
		t.Fatalf("marshal items: %v", err)
	}
	for _, key := range []string{"artists", "credits", "contributors"} {
		if strings.Contains(string(encoded), `"`+key+`"`) {
			t.Errorf("marshalled items carry a %q key: %s", key, encoded)
		}
	}
	if snap.Items[0].Artist != "Jay-Z feat. Alicia Keys" {
		t.Errorf("exported artist = %q, want the combined display", snap.Items[0].Artist)
	}
}

func TestReadSnapshotRejectsForeignJSON(t *testing.T) {
	t.Parallel()
	_, err := port.ReadSnapshot(strings.NewReader(`{"manifest":{"format":"something-else"}}`))
	if !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("want CodeInvalid for a non-WaxBin export, got %v", err)
	}
}

func TestValidateBackupRejectsNonCatalog(t *testing.T) {
	t.Parallel()
	f := filepath.Join(t.TempDir(), "notdb.txt")
	if err := os.WriteFile(f, []byte("not a database"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := port.ValidateBackup(context.Background(), f); err == nil {
		t.Fatal("validating a non-catalog file should fail")
	}
}

// TestSnapshotCarriesAcquisitionSource pins both halves of the export's source field:
// an acquired item carries its type, and a locally scanned one omits the key entirely.
// The omission is the assertion that needs the explicit SourceLocal skip, since the read
// side is a COALESCE ending in 'local' and so never hands back an empty string for
// omitempty to drop.
func TestSnapshotCarriesAcquisitionSource(t *testing.T) {
	t.Parallel()
	items := []*model.ItemView{
		{PID: "I1", Kind: model.KindTrack, State: model.StatePresent, Title: "Acquired", Source: model.SourceYouTube},
		{PID: "I2", Kind: model.KindTrack, State: model.StatePresent, Title: "Scanned", Source: model.SourceLocal},
	}
	snap := port.BuildSnapshot(12, 1700000000, nil, items, nil, nil, nil, nil)
	if snap.Items[0].Source != string(model.SourceYouTube) {
		t.Errorf("acquired item source = %q, want youtube", snap.Items[0].Source)
	}
	if snap.Items[1].Source != "" {
		t.Errorf("scanned item source = %q, want the field left empty", snap.Items[1].Source)
	}

	var buf bytes.Buffer
	if err := port.WriteSnapshot(&buf, snap); err != nil {
		t.Fatalf("write: %v", err)
	}
	var raw struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(buf.Bytes(), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if raw.Items[0]["source"] != string(model.SourceYouTube) {
		t.Errorf("encoded acquired source = %v, want youtube", raw.Items[0]["source"])
	}
	if _, ok := raw.Items[1]["source"]; ok {
		t.Errorf("a locally scanned item encoded a source key: %v", raw.Items[1])
	}
}

// TestSnapshotWriterStreamsSessions pins the incremental writer: a document written
// header first and one session at a time is byte for byte the one WriteSnapshot
// produces from the whole snapshot, an empty log is an empty array, and a row count
// the manifest did not announce is refused at Close rather than written as a lie.
func TestSnapshotWriterStreamsSessions(t *testing.T) {
	t.Parallel()
	libs := []*model.Library{{PID: "L1", DisplayRoot: "/music", Mode: model.ModeManaged, Profile: "waxbin-native"}}
	items := []*model.ItemView{{PID: "I1", Kind: model.KindTrack, State: model.StatePresent, Title: "Song"}}
	plays := []model.PlayState{{UserPID: "U1", ItemPID: "I1", PlayCount: 2}}
	sessions := []model.PlaySession{
		{PID: "S1", UserPID: "U1", ItemPID: "I1", StartedAt: 1 << 60, EndedAt: 1<<60 + 5, MsPlayed: 240000, Client: "lastfm"},
		{PID: "S2", UserPID: "U1", ItemPID: "I1", StartedAt: 1<<60 + 9},
	}
	var whole bytes.Buffer
	if err := port.WriteSnapshot(&whole, port.BuildSnapshot(12, 1700000000, libs, items, plays, sessions, nil, nil)); err != nil {
		t.Fatalf("write whole: %v", err)
	}

	head := port.BuildSnapshot(12, 1700000000, libs, items, plays, nil, nil, nil)
	head.Manifest.PlaySessions = len(sessions)
	var streamed bytes.Buffer
	sw := port.NewSnapshotWriter(&streamed)
	if err := sw.Begin(head); err != nil {
		t.Fatalf("begin: %v", err)
	}
	for _, s := range sessions {
		if err := sw.Session(port.SessionExport(s)); err != nil {
			t.Fatalf("session: %v", err)
		}
	}
	if err := sw.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if streamed.String() != whole.String() {
		t.Errorf("streamed document differs from the whole one:\n%s\n---\n%s", streamed.String(), whole.String())
	}
	got, err := port.ReadSnapshot(&streamed)
	if err != nil {
		t.Fatalf("read streamed: %v", err)
	}
	if len(got.PlaySessions) != 2 || got.PlaySessions[0].PID != "S1" || got.PlaySessions[1].PID != "S2" || got.Manifest.PlaySessions != 2 {
		t.Errorf("streamed sessions read back as %+v under manifest %+v", got.PlaySessions, got.Manifest)
	}

	var empty bytes.Buffer
	if err := port.WriteSnapshot(&empty, port.BuildSnapshot(12, 1700000000, libs, items, plays, nil, nil, nil)); err != nil {
		t.Fatalf("write empty: %v", err)
	}
	if !strings.Contains(empty.String(), `"playSessions": []`) {
		t.Errorf("an empty log should encode as an empty array, got:\n%s", empty.String())
	}

	var short bytes.Buffer
	sw = port.NewSnapshotWriter(&short)
	if err := sw.Begin(head); err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := sw.Session(port.SessionExport(sessions[0])); err != nil {
		t.Fatalf("session: %v", err)
	}
	if err := sw.Close(); !waxerr.Is(err, waxerr.CodeInternal) {
		t.Errorf("closing with one row under a manifest announcing two: got %v, want CodeInternal", err)
	}
}

// TestBuildSnapshotCarriesCredits: the credit list is the item's own attribute, so it
// rides beside Artist rather than as a relational handle, and an item with none keeps
// the shape it had.
func TestBuildSnapshotCarriesCredits(t *testing.T) {
	t.Parallel()
	items := []*model.ItemView{
		{PID: "I1", Kind: model.KindTrack, State: model.StatePresent, Title: "Song", Artist: "A & B"},
		{PID: "I2", Kind: model.KindTrack, State: model.StatePresent, Title: "Bare"},
	}
	credits := map[model.PID][]port.CreditExport{
		"I1": {{Role: "artist", Name: "A"}, {Role: "artist", Name: "B"}, {Role: "producer", Name: "P"}},
	}
	snap := port.BuildSnapshot(12, 1700000000, nil, items, nil, nil, nil,
		func(pid model.PID) []port.CreditExport { return credits[pid] })
	if snap.Manifest.Version != port.ExportVersion {
		t.Errorf("manifest version = %d, want %d", snap.Manifest.Version, port.ExportVersion)
	}

	var buf bytes.Buffer
	if err := port.WriteSnapshot(&buf, snap); err != nil {
		t.Fatalf("write: %v", err)
	}
	if !strings.Contains(buf.String(), `"credits"`) {
		t.Fatalf("the export carries no credits:\n%s", buf.String())
	}
	got, err := port.ReadSnapshot(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	want := []port.CreditExport{{Role: "artist", Name: "A"}, {Role: "artist", Name: "B"}, {Role: "producer", Name: "P"}}
	if len(got.Items[0].Credits) != len(want) {
		t.Fatalf("credits = %+v, want %+v", got.Items[0].Credits, want)
	}
	for i := range want {
		if got.Items[0].Credits[i] != want[i] {
			t.Errorf("credits[%d] = %+v, want %+v", i, got.Items[0].Credits[i], want[i])
		}
	}
	if got.Items[1].Credits != nil {
		t.Errorf("an item with no credits carries %+v, want none", got.Items[1].Credits)
	}
	// A credit-less item must not gain a key, so an older consumer sees no change.
	if strings.Count(buf.String(), `"credits"`) != 1 {
		t.Errorf("the credits key appears more than once:\n%s", buf.String())
	}
}
