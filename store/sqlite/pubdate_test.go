package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
)

// dated is a date and how closely it is known; the zero one is no date.
type dated struct {
	at    time.Time
	known model.DatePrecision
}

func (d dated) feed(url string) model.UpsertFeedInput {
	ep := model.FeedEpisode{GUID: "g", Title: "Episode", EnclosureURL: url + "/e.mp3", EnclosureType: "audio/mpeg"}
	if !d.at.IsZero() {
		ep.PubDateNS, ep.PubDatePrecision, ep.Year = d.at.UnixNano(), d.known, d.at.Year()
	}
	return model.UpsertFeedInput{FeedURL: url, IdentityKey: identity.PodcastKey("", url), FetchedAtNS: 1,
		Feed: model.Feed{Title: "Show", Episodes: []model.FeedEpisode{ep}}}
}

// stored reads the one episode's date back through each read that carries it.
func (d dated) stored(t *testing.T, st *Store, pod model.PID) {
	t.Helper()
	ctx := context.Background()
	want := d.at.UnixNano()
	if d.at.IsZero() {
		want = 0
	}
	ep := episodeByTitle(t, st, pod, "Episode")
	if ep.PubDateNS != want || ep.PubDatePrecision != d.known || want != 0 && ep.Year != d.at.Year() {
		t.Errorf("stored = %v known to %q in %d, want %v known to %q", time.Unix(0, ep.PubDateNS).UTC(), ep.PubDatePrecision, ep.Year, d.at, d.known)
	}
	items, err := st.QueryItems(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "episode").Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %d (err %v), want the episode", len(items), err)
	}
	if items[0].PubDateNS != want || items[0].PubDatePrecision != d.known {
		t.Errorf("item view = %d known to %q, want %d known to %q", items[0].PubDateNS, items[0].PubDatePrecision, want, d.known)
	}
}

// TestASyncSettlesAnEpisodesDate: a listing's date takes the stored one's place when it is
// known more closely, or when the two are too far apart for both to be right. Otherwise the
// stored one stands, so an estimate that drifts with the hour it was read rewrites nothing
// and logs no change.
func TestASyncSettlesAnEpisodesDate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	day := 24 * time.Hour
	base := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name             string
		stored, incoming dated
		taken            bool
	}{
		{"an exact date over an estimate", dated{base, model.DateToMonth}, dated{base.Add(5 * day), model.DateExact}, true},
		{"an estimate under an exact date", dated{base, model.DateExact}, dated{base.Add(-20 * day), model.DateToMonth}, false},
		{"an estimate years off an exact date", dated{base, model.DateExact}, dated{base.Add(-800 * day), model.DateToYear}, true},
		{"yesterday read a minute late", dated{base, model.DateExact}, dated{base.Add(day + time.Minute), model.DateToDay}, false},
		{"an estimate that drifted", dated{base, model.DateToMonth}, dated{base.Add(6 * time.Hour), model.DateToMonth}, false},
		{"an estimate that came closer", dated{base, model.DateToMonth}, dated{base.Add(-10 * day), model.DateToMonth}, true},
		{"an estimate of the year that came closer", dated{base, model.DateToYear}, dated{base.Add(-300 * day), model.DateToYear}, true},
		{"an estimate that turned coarser", dated{base, model.DateToMonth}, dated{base.Add(-200 * day), model.DateToYear}, false},
		{"an estimate that turned finer", dated{base, model.DateToYear}, dated{base.Add(2 * day), model.DateToMonth}, true},
		{"a day corrected by one", dated{base, model.DateToDay}, dated{base.Add(day), model.DateToDay}, true},
		{"a day a little under one off", dated{base, model.DateToDay}, dated{base.Add(day - time.Second), model.DateToDay}, false},
		{"an exact date corrected by a second", dated{base, model.DateExact}, dated{base.Add(time.Second), model.DateExact}, true},
		{"an exact date read again", dated{base, model.DateExact}, dated{base, model.DateExact}, false},
		{"no date", dated{base, model.DateToMonth}, dated{}, false},
		{"a date where there was none", dated{}, dated{base, model.DateToYear}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, _ := entityFixture(t)
			first, err := st.UpsertFeed(ctx, c.stored.feed("http://feed.example/f"))
			if err != nil {
				t.Fatal(err)
			}
			c.stored.stored(t, st, first.PodcastPID)
			seq, err := st.LatestChangeSeq(ctx)
			if err != nil {
				t.Fatal(err)
			}
			res, err := st.UpsertFeed(ctx, c.incoming.feed("http://feed.example/f"))
			if err != nil {
				t.Fatal(err)
			}
			want, updated := c.stored, 0
			if c.taken {
				want, updated = c.incoming, 1
			}
			want.stored(t, st, first.PodcastPID)
			if res.EpisodesUpdated != updated {
				t.Errorf("the sync updated %d episodes, want %d", res.EpisodesUpdated, updated)
			}
			if now, err := st.LatestChangeSeq(ctx); err != nil || (now != seq) != c.taken {
				t.Errorf("the change log went from %d to %d (err %v), want it moved: %t", seq, now, err, c.taken)
			}
		})
	}
}

// TestAnAgeInWordsNeverReplacesALookedUpDate: a listing counts an episode's age in whole
// days, weeks, months or years, and the host takes that many off the time it reads it. The
// two need not count months and years alike, so an estimate can be more than its unit off.
// Read every day for five years, it takes the place of no exact date.
func TestAnAgeInWordsNeverReplacesALookedUpDate(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	calendar := func(from, to time.Time) (months int) {
		for !from.AddDate(0, months+1, 0).After(to) {
			months++
		}
		return months
	}
	thirties := func(from, to time.Time) int {
		days := int(to.Sub(from) / day)
		if days >= 365 {
			return days / 365 * 12
		}
		return days / 30
	}
	for site, months := range map[string]func(from, to time.Time) int{"calendar months": calendar, "months of 30 days": thirties} {
		for host, back := range map[string]func(now time.Time, months int) time.Time{
			"calendar months":   func(now time.Time, n int) time.Time { return now.AddDate(0, -n, 0) },
			"months of 30 days": func(now time.Time, n int) time.Time { return now.Add(-time.Duration(n/12*365+n%12*30) * day) },
		} {
			for start := range 73 {
				published := time.Date(2023, 1, 1+start*5, 12, 0, 0, 0, time.UTC)
				stored := storedEpisode{pubDate: published.UnixNano(), year: int64(published.Year())}
				for age := day; age < 5*366*day; age += day {
					now := published.Add(age)
					fe := model.FeedEpisode{}
					switch n := months(published, now); {
					case n >= 12:
						fe.PubDateNS, fe.PubDatePrecision = back(now, n/12*12).UnixNano(), model.DateToYear
					case n > 0:
						fe.PubDateNS, fe.PubDatePrecision = back(now, n).UnixNano(), model.DateToMonth
					case age >= 7*day:
						fe.PubDateNS, fe.PubDatePrecision = now.Add(-age/(7*day)*(7*day)).UnixNano(), model.DateToWeek
					default:
						fe.PubDateNS, fe.PubDatePrecision = now.Add(-age/day*day).UnixNano(), model.DateToDay
					}
					if settleDate(&fe, stored); fe.PubDateNS != stored.pubDate {
						t.Fatalf("the site in %s, the host in %s: published %v, read %v later as %v known to %q, which took its place",
							site, host, published, age, time.Unix(0, fe.PubDateNS).UTC(), fe.PubDatePrecision)
					}
				}
			}
		}
	}
}

// TestAnEstimateSettlesOnTheRightYear: an age is counted in whole units past, so each
// estimate made from one is at or after the true date and the earliest is the closest. A
// video from December first listed as a year old is in the wrong year only until it has
// turned two.
func TestAnEstimateSettlesOnTheRightYear(t *testing.T) {
	t.Parallel()
	published := time.Date(2022, 12, 15, 9, 0, 0, 0, time.UTC)
	var stored storedEpisode
	rewrites := 0
	for now := time.Date(2024, 11, 3, 4, 0, 0, 0, time.UTC); now.Year() < 2028; now = now.AddDate(0, 0, 1) {
		years := 0
		for !published.AddDate(years+1, 0, 0).After(now) {
			years++
		}
		at := now.AddDate(-years, 0, 0)
		fe := model.FeedEpisode{PubDateNS: at.UnixNano(), PubDatePrecision: model.DateToYear, Year: at.Year()}
		if settleDate(&fe, stored); fe.PubDateNS != stored.pubDate {
			stored.pubDate, stored.pubDatePrecision, stored.year = fe.PubDateNS, fe.PubDatePrecision, int64(fe.Year)
			rewrites++
		}
		if want := int64(2023); now.Before(published.AddDate(2, 0, 0)) && stored.year != want {
			t.Fatalf("on %v the year is %d, want %d while the listing says a year", now, stored.year, want)
		}
	}
	if stored.year != 2022 || rewrites > 3 {
		t.Errorf("the year settled on %d after %d rewrites, want 2022 after a few", stored.year, rewrites)
	}
}

// TestAnotherChangeKeepsTheSettledDate: an episode rewritten for its title keeps the date a
// lookup gave it, and the year with it.
func TestAnotherChangeKeepsTheSettledDate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := entityFixture(t)
	known := dated{time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC), model.DateExact}
	first, err := st.UpsertFeed(ctx, known.feed("http://feed.example/f"))
	if err != nil {
		t.Fatal(err)
	}
	again := dated{time.Date(2023, 12, 20, 0, 0, 0, 0, time.UTC), model.DateToMonth}.feed("http://feed.example/f")
	again.Feed.Episodes[0].Description = "Now with notes"
	if res, err := st.UpsertFeed(ctx, again); err != nil || res.EpisodesUpdated != 1 {
		t.Fatalf("sync = %+v (err %v), want the episode updated", res, err)
	}
	known.stored(t, st, first.PodcastPID)
	if ep := episodeByTitle(t, st, first.PodcastPID, "Episode"); ep.Description != "Now with notes" {
		t.Errorf("description = %q, want the listing's", ep.Description)
	}
}

// TestAnEpisodeAddedByHandTakesTheDateItIsGiven: an explicit upsert says what the date is,
// so it is written as given, coarser or none at all, and an unknown precision is refused.
func TestAnEpisodeAddedByHandTakesTheDateItIsGiven(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := entityFixture(t)
	base := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	first, err := st.UpsertFeed(ctx, dated{base, model.DateExact}.feed("http://feed.example/f"))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []dated{{base.Add(time.Hour), model.DateToMonth}, {}} {
		ep := d.feed("http://feed.example/f").Feed.Episodes[0]
		if _, err := st.UpsertEpisode(ctx, model.UpsertEpisodeInput{PodcastPID: first.PodcastPID, Episode: ep}); err != nil {
			t.Fatal(err)
		}
		d.stored(t, st, first.PodcastPID)
	}
	odd := dated{base, "decade"}.feed("http://feed.example/f")
	if _, err := st.UpsertFeed(ctx, odd); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("a feed with an unknown precision = %v, want it refused", err)
	}
	if _, err := st.UpsertEpisode(ctx, model.UpsertEpisodeInput{PodcastPID: first.PodcastPID, Episode: odd.Feed.Episodes[0]}); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("an episode with an unknown precision = %v, want it refused", err)
	}
}
