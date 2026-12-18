package sqlite

import (
	"context"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
)

// BenchmarkLyricsWalkUnderAnExclusion measures a first run's lyrics walk over 50k tracks,
// every page of 100, with no rule and with a tag rule naming one track in ten.
//
// Measured 2026-12-18 held to 8 threads: 0.22 s a walk with no rule, 0.52 s with the rule.
// Before, each page sorted every track and read the rule over the whole catalog: 13.6 s
// and 39.6 s, growing with the square of the catalog.
func BenchmarkLyricsWalkUnderAnExclusion(b *testing.B) {
	st, lib := benchStore(b)
	ctx := context.Background()
	const n = 50000
	for i := range n {
		in := benchTrack(lib.ID, i)
		in.DeferRollups = true
		if i%10 == 0 {
			in.CustomTags = map[string][]string{"RELEASESTATUS": {"unofficial"}}
		}
		if _, err := st.PutScannedTrack(ctx, in); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := st.SettleRollups(ctx); err != nil {
		b.Fatal(err)
	}
	rule := query.New(query.EntityItems).Where("tag.RELEASESTATUS", query.OpIs, "unofficial").Build()
	for _, tc := range []struct {
		name string
		rule *query.Query
		want int
	}{
		{"no rule", nil, n},
		{"tag rule", &rule, n - n/10},
	} {
		b.Run(tc.name, func(b *testing.B) {
			for b.Loop() {
				walked := 0
				var after int64
				for {
					page, err := st.ItemsNeedingLyrics(ctx, model.EnrichQueueOptions{Exclude: tc.rule}, after, 100, nil)
					if err != nil {
						b.Fatal(err)
					}
					if len(page) == 0 {
						break
					}
					walked += len(page)
					after = page[len(page)-1].ID
				}
				if walked != tc.want {
					b.Fatalf("walked %d, want %d", walked, tc.want)
				}
			}
		})
	}
}
