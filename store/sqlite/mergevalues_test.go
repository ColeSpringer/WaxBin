package sqlite

import (
	"context"
	"testing"

	"github.com/colespringer/waxbin/model"
)

// TestAMergeKeepsEachValueWithItsRow: a side that locked or edited a value keeps it, the survivor's
// first but for one a person locked on the loser alone, and where neither did the survivor's value
// stands. Either way the row left says who gave the value it is beside.
func TestAMergeKeepsEachValueWithItsRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	service := model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}
	const found, byUser, byService, unlocked = "found", "user", "service", "unlocked"
	type side struct{ value, how string } // how: "" from the files (or the default type), found, or whose lock; unlocked is a person's edit
	for _, c := range []struct {
		name            string
		survivor, loser side
		value, row      string // of the survivor after the merge, the values "x" and "y"
	}{
		{"found onto the files'", side{"x", ""}, side{"y", found}, "x", "none"},
		{"found onto none", side{}, side{"y", found}, "y", "y by enrichment/musicbrainz"},
		{"the files' onto none", side{}, side{"y", ""}, "y", "none"},
		{"two found", side{"x", found}, side{"y", found}, "x", "x by enrichment/musicbrainz"},
		{"the files' onto found", side{"x", found}, side{"y", ""}, "x", "x by enrichment/musicbrainz"},
		{"locked onto found", side{"x", found}, side{"y", byUser}, "y", "y by user, locked by user"},
		{"found onto locked", side{"x", byUser}, side{"y", found}, "x", "x by user, locked by user"},
		{"locked onto the files'", side{"x", ""}, side{"y", byService}, "y", "y by enrichment/musicbrainz, locked by enrichment/musicbrainz"},
		{"edited onto the files'", side{"x", ""}, side{"y", unlocked}, "y", "y by user"},
		{"edited onto edited", side{"x", unlocked}, side{"y", unlocked}, "x", "x by user"},
		{"locked onto edited", side{"x", unlocked}, side{"y", byService}, "x", "x by user, locked by enrichment/musicbrainz"},
		{"a person's lock onto a service's", side{"x", byService}, side{"y", byUser}, "y", "y by user, locked by user"},
		{"a person's lock onto edited", side{"x", unlocked}, side{"y", byUser}, "y", "y by user, locked by user"},
		{"a person's lock onto a person's", side{"x", byUser}, side{"y", byUser}, "x", "x by user, locked by user"},
		{"a person's lock onto a service's without one", side{"", byService}, side{"y", byUser}, "y", "y by user, locked by user"},
		{"a person's lock without one onto a service's", side{"x", byService}, side{"", byUser}, "x", "x by enrichment/musicbrainz, locked by user"},
		{"a service's lock onto a person's", side{"x", byUser}, side{"y", byService}, "x", "x by user, locked by user"},
		{"locked without one onto the files'", side{"x", ""}, side{"", byUser}, "x", "none"},
		{"locked without one onto none", side{}, side{"", byUser}, "", " by user, locked by user"},
		{"the files' onto locked without one", side{"", byUser}, side{"y", ""}, "", " by user, locked by user"},
	} {
		for _, f := range []struct {
			et     model.MergeEntity
			field  string
			values map[string]string
		}{
			{model.MergeArtist, "mbid", map[string]string{"x": alphaID, "y": betaID, "": ""}},
			{model.MergeReleaseGroup, "mbid", map[string]string{"x": alphaID, "y": betaID, "": ""}},
			{model.MergeAlbum, "mbid", map[string]string{"x": alphaID, "y": betaID, "": ""}},
			{model.MergeReleaseGroup, "type", map[string]string{"x": "single", "y": "ep"}},
			{model.MergeAlbum, "label", map[string]string{"x": "Harvest", "y": "Capitol", "": ""}},
		} {
			if _, ok := f.values[c.loser.value]; !ok {
				continue // a group always has a type
			}
			if _, ok := f.values[c.survivor.value]; !ok || f.field == "type" && c.survivor.value == "" && c.survivor.how != "" {
				continue
			}
			t.Run(c.name+", "+string(f.et)+" "+f.field, func(t *testing.T) {
				t.Parallel()
				st, lib := entityFixture(t)
				put := func(n string, s side) model.PID {
					spec := xTrack("Artist "+n, "Album "+n, n)
					v := f.values[s.value]
					if s.how == "" {
						switch f.field {
						case "label":
							spec.label = v
						case "mbid":
							switch f.et {
							case model.MergeArtist:
								spec.mbArtists = []string{v}
							case model.MergeReleaseGroup:
								spec.mbReleaseGroup = v
							case model.MergeAlbum:
								spec.mbRelease = v
							}
						}
					}
					res := putTrack(t, st, lib.ID, spec)
					var pid model.PID
					switch f.et {
					case model.MergeArtist:
						pid = entityPID(t, st, "artist", spec.artist)
					case model.MergeReleaseGroup:
						pid = entityPIDByCol(t, st, "release_group", "title", spec.album)
					case model.MergeAlbum:
						pid = albumPIDByItem(t, st, res.ItemPID)
					}
					switch s.how {
					case found:
						switch {
						case f.et == model.MergeArtist:
							findArtistID(t, st, spec.artist, v)
						case f.field == "type":
							findGroup(t, st, spec.album, "", v)
						case f.et == model.MergeReleaseGroup:
							findGroup(t, st, spec.album, v, "")
						case f.field == "mbid":
							findAlbum(t, st, pid, v)
						default:
							findLabel(t, st, pid, v)
						}
					case unlocked:
						editEntity(t, st, f.et, pid, f.field, v, userAttr, model.LockUnchanged.By(nil))
					case byUser:
						editEntity(t, st, f.et, pid, f.field, v, userAttr, model.LockOn.By(nil))
					case byService:
						editEntity(t, st, f.et, pid, f.field, v, service, model.LockOn.By(nil))
					case "":
						if f.field == "type" && v != "" {
							if _, err := st.wdb().ExecContext(ctx, "UPDATE release_group SET type = ? WHERE pid = ?", v, string(pid)); err != nil {
								t.Fatal(err)
							}
						}
					}
					return pid
				}
				// Files that state a label stand over one the pass found.
				value, row := c.value, c.row
				if f.field == "label" && c.name == "the files' onto found" {
					value, row = "y", "none"
				}
				survivor, loser := put("1", c.survivor), put("2", c.loser)
				if _, err := st.MergeEntity(ctx, f.et, survivor, loser); err != nil {
					t.Fatal(err)
				}
				name := func(s string) string {
					for k, v := range f.values {
						if k != "" && len(s) >= len(v) && s[:len(v)] == v {
							return k + s[len(v):]
						}
					}
					return s
				}
				if got := name(scalarStr(t, st, "SELECT COALESCE("+f.field+", '') FROM "+string(f.et)+" WHERE pid = ?", string(survivor))); got != value {
					t.Errorf("the survivor's = %q, want %q", got, value)
				}
				if got := name(curationOf(t, st, f.et, survivor, f.field)); got != row {
					t.Errorf("the survivor's is %s, want %s", got, row)
				}
				assertVerifyClean(t, st)
			})
		}
	}
}

func findAlbum(t *testing.T, st *Store, pid model.PID, id string) {
	t.Helper()
	if err := st.ApplyAlbumReleaseMatch(context.Background(), model.AlbumReleaseMatch{
		AlbumID: entityIDByCol(t, st, "album", "pid", string(pid)), PID: pid, Matched: true, MBID: id,
	}); err != nil {
		t.Fatal(err)
	}
}

func findLabel(t *testing.T, st *Store, pid model.PID, label string) {
	t.Helper()
	if err := st.ApplyAlbumFields(context.Background(), model.AlbumFieldsEnrichment{
		AlbumID: entityIDByCol(t, st, "album", "pid", string(pid)), PID: pid, Matched: true, Provider: "musicbrainz",
		Fields: map[string]string{"label": label},
	}); err != nil {
		t.Fatal(err)
	}
}

// TestAGroupLockedAsAnAlbumStaysOne: a person's "album" holds against an EP merged into it, and
// against the type a pass found for the group that stays.
func TestAGroupLockedAsAnAlbumStaysOne(t *testing.T) {
	t.Parallel()
	for _, locked := range []string{"Album 1", "Album 2"} {
		st, lib := entityFixture(t)
		for _, n := range []string{"1", "2"} {
			putTrack(t, st, lib.ID, xTrack("Artist "+n, "Album "+n, n))
			pid := entityPIDByCol(t, st, "release_group", "title", "Album "+n)
			if locked == "Album "+n {
				editEntity(t, st, model.MergeReleaseGroup, pid, "type", "album", userAttr, model.LockOn.By(nil))
			} else {
				findGroup(t, st, "Album "+n, "", "ep")
			}
		}
		survivor := entityPIDByCol(t, st, "release_group", "title", "Album 1")
		if _, err := st.MergeEntity(context.Background(), model.MergeReleaseGroup, survivor, entityPIDByCol(t, st, "release_group", "title", "Album 2")); err != nil {
			t.Fatal(err)
		}
		if got := scalarStr(t, st, "SELECT type FROM release_group WHERE pid = ?", string(survivor)); got != "album" {
			t.Errorf("%s locked: type = %q, want album", locked, got)
		}
		if got := curationOf(t, st, model.MergeReleaseGroup, survivor, "type"); got != "album by user, locked by user" {
			t.Errorf("%s locked: the type is %s, want the person's", locked, got)
		}
	}
}

// TestAnIDAMergeReplacesTakesItsMatchAlong: the survivor's id gives way to the one a person locked
// on the loser. What enrichment matched on the old one goes, and each file listing it owes the one
// that stays.
func TestAnIDAMergeReplacesTakesItsMatchAlong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	one := xTrack("Alpha", "One", "1")
	one.mbArtists = []string{alphaID}
	file := putTrack(t, st, lib.ID, one).FilePID
	putTrack(t, st, lib.ID, xTrack("Alfa", "Two", "2"))
	if err := st.ApplyArtistEnrichment(ctx, model.ArtistEnrichment{ArtistID: entityIDByCol(t, st, "artist", "name", "Alpha"),
		PID: entityPID(t, st, "artist", "Alpha"), Matched: true, MBID: alphaID, Aliases: []string{"The Alphas"}}); err != nil {
		t.Fatal(err)
	}
	editEntity(t, st, model.MergeArtist, entityPID(t, st, "artist", "Alfa"), "mbid", gammaID, userAttr, model.LockOn.By(nil))
	if _, err := st.MergeEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "Alpha"), entityPID(t, st, "artist", "Alfa")); err != nil {
		t.Fatal(err)
	}
	if got := scalarStr(t, st, "SELECT mbid FROM artist WHERE name = 'Alpha'"); got != gammaID {
		t.Fatalf("the survivor's id = %q, want the locked one", got)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist_alias WHERE name = 'The Alphas'"); n != 0 {
		t.Error("an alias matched on the replaced id is still there")
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type = 'artist' AND entity_id = (SELECT id FROM artist WHERE name = 'Alpha')"); n != 0 {
		t.Error("the artist keeps the marker of a match on the replaced id")
	}
	strip := scalarStr(t, st, "SELECT strip FROM file_diagnostic d JOIN file f ON f.id = d.file_id WHERE d.tag_key = ? AND f.pid = ?", model.OwedArtistMBID, string(file))
	if got := parseOwedStrip(strip).Values; len(got) != 1 || got[0] != alphaID {
		t.Errorf("the file listing the replaced id owes the strip of %q, want it", got)
	}
	assertVerifyClean(t, st)
}
