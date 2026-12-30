package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/proxy"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

func newEnrichCmd(g *globals) *cobra.Command {
	var force bool
	var writeTags bool
	var limit int
	var item string
	var entity string
	var forcePhases []string
	var phases []string
	var excludeRule string
	phaseList := enrichPhaseList()
	cmd := &cobra.Command{
		Use:   "enrich",
		Short: "Enrich catalog metadata from MusicBrainz and key-free providers",
		Long: "Runs the resumable enrichment pass: resolves release groups and the artists " +
			"items are by against MusicBrainz (MBID-first), populates the release-group type and, where no " +
			"file states one, its original date, artist " +
			"aliases/relations, genres for untagged items (merged with community genres from " +
			"ListenBrainz), release-group cover art from the Cover Art Archive, and lyrics for " +
			"tracks that have none from LRCLIB. It is lock-respecting (never overwriting a " +
			"tagged or user-locked field) and records the provider behind each value. " +
			"The MusicBrainz passes and the key-free built-ins need a " +
			"contact (config enrichment.contact or WAXBIN_ENRICH_CONTACT); an injected " +
			"provider's own passes run without one. The optional AcoustID fallback " +
			"additionally needs an API key, and asks by a file's Chromaprint analysis or, for a " +
			"file analyzed without fpcalc, by fpcalc's. An embedder can inject further " +
			"providers via Options.\n\n" +
			"An injected provider can also fill role-tagged art (back, disc, booklet, " +
			"background) and imagery at the artist rung, which no built-in provider answers, " +
			"and scalar fields a track or a book has left empty: a CapFields provider fills " +
			"bpm, isrc, and composer per track, and a CapBookMeta provider fills a book's " +
			"publisher, year, narrator, subtitle, edition, description, and identifiers. " +
			"Giving an artist a front cover changes what unrelated tracks show: art resolves " +
			"track, then album, then release group, then artist, so a track whose album has no " +
			"cover starts rendering the artist's photo as its own.\n\n" +
			"An album that holds a release mbid, whoever gave it, takes from that release the label, " +
			"catalog number, barcode, country and medium it has none of, every label and number the " +
			"release lists and a medium only where all of its discs have it. They go again when the " +
			"mbid is changed or cleared.\n\n" +
			"An album carrying a release mbid, a barcode or a catalog number is asked about " +
			"its own cover, so the picture is that pressing's rather than one edition of the " +
			"group standing in for all of them. That half runs on a stock install, since the " +
			"Cover Art Archive serves the release rung: it costs one release-cover download " +
			"per identified album that has no front, and when the group cover already " +
			"fetched is that very pressing's, the album reuses it instead of downloading " +
			"the same picture again.\n\n" +
			"A lookup that found nothing is asked again once its marker is " +
			"enrichment.retry_misses_after_days old (default 30, 0 never), after the fresh " +
			"targets so a capped run reaches new files first. The first run after upgrading " +
			"retries every historical miss, and they all fall due together every window; " +
			"lyrics misses are usually the largest population, at roughly half a second each " +
			"at LRCLIB pacing, so a library with thousands of tracks LRCLIB lacks spends that " +
			"long per window unless --limit spreads it. A lookup a provider failed is not a " +
			"miss: it is reported as deferred and asked again on the next pass, after that " +
			"pass's new targets, and that ask settles it even if it fails again. A provider " +
			"failing three times in a row is left out for the rest of the run with the slots it " +
			"serves recorded as misses, a target only it could answer is left for the next run, " +
			"and a phase with no provider left stalls and is reported.\n\n" +
			"A MusicBrainz too busy to answer is asked again for up to half a minute a lookup, " +
			"and one target can take several. A target it still says nothing about, or that it " +
			"cannot be reached for, is reported as unanswered and left as it was: one that was " +
			"never looked up is asked about first by the next pass, and one that --force, " +
			"--force-phase, --item or --entity asks about again has to be forced again. After " +
			"three of them in a row the artist, release-group, album-release, album-facts and book phases " +
			"stall and the rest of the run goes on, offline too.\n\n" +
			"--item or --entity (mutually exclusive) scope the pass to one item's or entity's " +
			"targets: a track's artist, album artist, release group, album (its release " +
			"match, its release's facts, fields and art) and lyrics, a book's contributors and identifiers, or " +
			"the named artist/release_group/album (an album resolves to itself and to its " +
			"release group). An artist named so can be one only credited behind tracks, a producer " +
			"say, whom no other pass looks up. A scoped run implies --force.\n\n" +
			"--force-phase re-asks one phase alone, marker or none: registering a provider " +
			"after the markers settled is what it is for, since a matched marker never " +
			"expires and --force re-asks every phase, MusicBrainz identity included. A phase " +
			"this install cannot run is refused. Names: " + phaseList + ". Forcing release-group " +
			"re-resolves every group against MusicBrainz first, one lookup per group at a " +
			"request per second, and only then re-asks for its cover, which costs a " +
			"conditional request and no download once the group has a record; that walk is " +
			"also how a group enriched before records existed gets one.\n\n" +
			"--phase runs only the named phases (repeatable), forced or not; combine it with " +
			"--item or --entity for a narrow fix. With --write-tags such a run writes back " +
			"only what is owed on the targets it walked.\n\n" +
			"--exclude-rule leaves out the items a JSON rule document names (as smartplaylist " +
			"--rule reads one) and the albums, release groups and artists only they hold, so a " +
			"download marked by its tags is never asked about; one such an item shares with " +
			"other items is still walked. enrichment.exclude in config does the same for every " +
			"run, and either one leaves an item out. A scoped run names its targets, so it takes " +
			"no rule and ignores the config's.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Flag-shape errors fail here, before the write lock is taken or the
			// server dialed; the facade re-validates for embedders and the proxy.
			if item != "" && entity != "" {
				return waxerr.New(waxerr.CodeInvalid, "enrich", "scope by --item or --entity, not both")
			}
			if excludeRule != "" && (item != "" || entity != "") {
				return waxerr.New(waxerr.CodeInvalid, "enrich", "a scoped run names its targets and takes no exclusion rule")
			}
			if err := enrich.CheckPhaseOptions(force, item != "" || entity != "",
				model.EnrichPhasesOf(phases), model.EnrichPhasesOf(forcePhases)); err != nil {
				return err
			}
			opts := waxbin.EnrichOptions{Force: force, Limit: limit, ForcePhases: model.EnrichPhasesOf(forcePhases),
				Phases: model.EnrichPhasesOf(phases), ItemPID: model.PID(item), WriteTags: writeTags}
			params := proxy.EnrichParams{Force: force, Limit: limit, ForcePhases: forcePhases, Phases: phases,
				ItemPID: item, WriteTags: writeTags}
			if entity != "" {
				typ, pid, ok := strings.Cut(entity, ":")
				if !ok || typ == "" || pid == "" {
					return waxerr.New(waxerr.CodeInvalid, "enrich", fmt.Sprintf("--entity wants type:pid, got %q", entity))
				}
				switch typ {
				case "artist", "release_group", "album":
				default:
					return waxerr.New(waxerr.CodeInvalid, "enrich", fmt.Sprintf("unknown or non-enrichable entity type %q (want artist, release_group, or album)", typ))
				}
				opts.EntityType, opts.EntityPID = read.EntityKind(typ), model.PID(pid)
				params.EntityType, params.EntityPID = typ, pid
			}
			if excludeRule != "" {
				data, err := os.ReadFile(excludeRule)
				if err != nil {
					return waxerr.Wrapf(waxerr.CodeIO, "enrich", err, "reading %s", excludeRule)
				}
				q, err := query.ParseRule(data)
				if err != nil {
					return err
				}
				if params.Exclude, err = query.MarshalRule(q); err != nil {
					return err
				}
				opts.Exclude = &q
			}

			// Submit to a running server so the enrichment pass runs there (it stays
			// available) and we tail the job, rather than pausing it.
			px, err := g.jobServer(cmd)
			if err != nil {
				return err
			}
			if px != nil {
				defer px.Close()
				jobPID, err := px.RunEnrich(ctx(cmd), params)
				if err != nil {
					return err
				}
				job, err := g.tailJob(cmd, jobPID)
				if err != nil {
					return err
				}
				var r enrich.Result
				if err := unmarshalJobResult(job, &r); err != nil {
					return err
				}
				return renderEnrichResult(cmd, g, &waxbin.EnrichResult{JobPID: jobPID, Result: r})
			}

			lib, _, err := g.open(cmd) // mutating: takes the write lock
			if err != nil {
				return err
			}
			defer lib.Close()

			res, err := lib.Enrich(ctx(cmd), opts)
			if err != nil {
				return err
			}
			return renderEnrichResult(cmd, g, res)
		},
	}
	cmd.Flags().BoolVar(&writeTags, "write-tags", false,
		"write what enrichment filled back into the files on disk, the album and release-group ids it matched "+
			"included: an id goes on every member file of the album or none, and one the edition tier guessed stays "+
			"in the catalog with what it brought, as an album's medium does (an unlimited run catches up on earlier passes)")
	cmd.Flags().BoolVar(&force, "force", false, "re-enrich entities already looked up")
	cmd.Flags().IntVar(&limit, "limit", 0, "cap the number of entities processed (0 = all)")
	cmd.Flags().StringVar(&item, "item", "", "scope the pass to one item's targets (item pid; implies --force)")
	cmd.Flags().StringVar(&entity, "entity", "", "scope the pass to one entity, as type:pid (artist, release_group, or album; implies --force)")
	cmd.Flags().StringSliceVar(&forcePhases, "force-phase", nil,
		"re-ask one phase alone for every target that still has a slot to fill, marker or none (repeatable or comma-separated): "+phaseList)
	cmd.Flags().StringSliceVar(&phases, "phase", nil,
		"run only these phases; combine with --item or --entity for a narrow fix (repeatable or comma-separated): "+phaseList)
	cmd.Flags().StringVar(&excludeRule, "exclude-rule", "",
		"leave out the items a JSON rule document names and the entities only they hold (beside enrichment.exclude)")
	return cmd
}

// enrichPhaseList renders the phase vocabulary for the flag help and its refusals.
func enrichPhaseList() string {
	return strings.Join(phaseStrings(model.EnrichPhases()), "|")
}

// phaseKeys renders phases as their keys, comma-separated.
func phaseKeys(phases []model.EnrichPhase) string {
	return strings.Join(phaseStrings(phases), ", ")
}

func phaseStrings(phases []model.EnrichPhase) []string {
	out := make([]string, len(phases))
	for i, p := range phases {
		out[i] = string(p)
	}
	return out
}

// renderEnrichResult prints an enrichment pass's totals, shared by the direct run
// and the server-run (job-tailed) path.
func renderEnrichResult(cmd *cobra.Command, g *globals, res *waxbin.EnrichResult) error {
	if g.jsonOut {
		return printJSON(cmd, toEnrichView(res))
	}
	w := out(cmd)
	r := res.Result
	fmt.Fprintf(w, "artists:        %d enriched (%d matched)\n", r.ArtistsEnriched, r.ArtistsMatched)
	fmt.Fprintf(w, "release groups: %d enriched (%d matched)\n", r.ReleaseGroupsEnriched, r.ReleaseGroupsMatched)
	fmt.Fprintf(w, "album releases: %d searched (%d matched)\n", r.AlbumsSearched, r.AlbumsMatched)
	if r.AlbumFactsEnriched > 0 {
		fmt.Fprintf(w, "album facts:    %d looked up (%d matched)\n", r.AlbumFactsEnriched, r.AlbumFactsMatched)
	}
	fmt.Fprintf(w, "books:          %d enriched (%d matched)\n", r.BooksEnriched, r.BooksMatched)
	fmt.Fprintf(w, "lyrics:         %d looked up (%d matched)\n", r.LyricsEnriched, r.LyricsMatched)
	// The art backfills and the fields walks run only when some provider in the pass
	// serves them, so each line appears only when its phase ran. It has to appear then:
	// the phase spends the same --limit budget as the ones above, and a summary that
	// never mentions it leaves a capped run looking like it did less than it did.
	if r.GroupArtEnriched > 0 {
		fmt.Fprintf(w, "group art:      %d backfilled (%d matched)\n", r.GroupArtEnriched, r.GroupArtMatched)
	}
	if r.ArtistArtEnriched > 0 {
		fmt.Fprintf(w, "artist art:     %d backfilled (%d matched)\n", r.ArtistArtEnriched, r.ArtistArtMatched)
	}
	if r.AlbumArtEnriched > 0 {
		fmt.Fprintf(w, "album art:      %d backfilled (%d matched)\n", r.AlbumArtEnriched, r.AlbumArtMatched)
	}
	if r.TrackFieldsEnriched > 0 {
		fmt.Fprintf(w, "track fields:   %d looked up (%d matched)\n", r.TrackFieldsEnriched, r.TrackFieldsMatched)
	}
	if r.BookFieldsEnriched > 0 {
		fmt.Fprintf(w, "book fields:    %d looked up (%d matched)\n", r.BookFieldsEnriched, r.BookFieldsMatched)
	}
	if r.AlbumFieldsEnriched > 0 {
		fmt.Fprintf(w, "album fields:   %d looked up (%d matched)\n", r.AlbumFieldsEnriched, r.AlbumFieldsMatched)
	}
	// The retry sweep's share of the phase lines above, so a run that looks like it
	// walked entities it already knew about says which ones and why.
	if r.Retried > 0 {
		fmt.Fprintf(w, "retried:        %d earlier misses\n", r.Retried)
	}
	// Also a share of the phase lines: the targets whose lookup failed, a provider's or
	// the release match's own browse, which are owed and asked again on later passes.
	if r.Deferred > 0 {
		fmt.Fprintf(w, "deferred:       %d left queued for the next pass\n", r.Deferred)
	}
	// These are in no line above: MusicBrainz said nothing about them, so nothing was recorded.
	if r.Unanswered > 0 {
		fmt.Fprintf(w, "unanswered:     %d MusicBrainz gave no answer about, left as they were\n", r.Unanswered)
	}
	// A stalled phase stopped short of its targets, so the lines above undercount what
	// is still owed there.
	if len(r.Stalled) > 0 {
		fmt.Fprintf(w, "stalled:        %s (every provider serving them was out of this pass)\n", phaseKeys(r.Stalled))
	}
	if r.ArtReused > 0 {
		fmt.Fprintf(w, "cover art:      %d fetched (%d reused from the group cover)\n", r.ArtFetched, r.ArtReused)
	} else {
		fmt.Fprintf(w, "cover art:      %d fetched\n", r.ArtFetched)
	}
	// Only when a provider offered auxiliary roles, keeping the summary shape stable
	// for the common built-ins-only run. It counts images, so it names them: the group
	// art line above counts the release groups the backfill phase walked.
	if r.AuxArtFetched > 0 {
		fmt.Fprintf(w, "aux art images: %d fetched\n", r.AuxArtFetched)
	}
	// Only when the run wrote tags, and always with the failures beside the writes: a
	// run where every write failed must not read like one with nothing to write.
	if r.TagsWritten+r.TagsFailed+r.TagsUnrepresented+r.TagsSkipped+r.TagsReadOnly+r.IDsHeld > 0 {
		fmt.Fprintf(w, "tags written:   %d (%d failed, %d unrepresented, %d skipped", r.TagsWritten, r.TagsFailed,
			r.TagsUnrepresented, r.TagsSkipped)
		if r.TagsReadOnly > 0 {
			fmt.Fprintf(w, ", %d in read-only libraries", r.TagsReadOnly)
		}
		if r.IDsHeld > 0 {
			fmt.Fprintf(w, ", %d waiting on an album or group id that goes on every member at once", r.IDsHeld)
		}
		fmt.Fprintln(w, ")")
	}
	fmt.Fprintf(w, "job:            %s\n", res.JobPID)
	return nil
}
