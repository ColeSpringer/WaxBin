package sqlite

import (
	"context"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
)

// TestEnrichWalksReadOnlyWhatTheyPage: a page of any walk, with an exclusion rule or with
// none, is read in id order from where the last page ended and judges the rule on the
// candidates it pages. A walk that sorted or scanned the whole catalog on every page
// would cost the square of its size over a first run.
func TestEnrichWalksReadOnlyWhatTheyPage(t *testing.T) {
	t.Parallel()
	st, lib := benchStore(t)
	ctx := context.Background()
	for i := range 300 {
		in := benchTrack(lib.ID, i)
		in.Track.Barcode = "0075992739429"
		if i%10 == 0 {
			in.CustomTags = map[string][]string{"RELEASESTATUS": {"unofficial"}}
		}
		if _, err := st.PutScannedTrack(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	rule := query.New(query.EntityItems).Where("tag.RELEASESTATUS", query.OpIs, "unofficial").Build()
	both := model.ArtSlots{Front: true, Aux: true}
	for _, r := range []*query.Query{nil, &rule} {
		for _, p := range model.EnrichPhases() {
			w, err := phaseWalk(p, model.EnrichQueueOptions{Exclude: r}, nil, both)
			if err != nil {
				t.Fatal(err)
			}
			stmt, args := w.page("1", "", nil, 0, 100)
			rows, err := st.rdb().QueryContext(ctx, "EXPLAIN QUERY PLAN "+stmt, args...)
			if err != nil {
				t.Fatalf("%s: %v", p, err)
			}
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					t.Fatal(err)
				}
				if strings.HasPrefix(detail, "SCAN") || strings.Contains(detail, "TEMP B-TREE") {
					t.Errorf("%s (rule %v): a page plans %q", p, r != nil, detail)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
}
