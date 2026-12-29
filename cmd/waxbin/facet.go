package main

import (
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/read"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

func newFacetCmd(g *globals) *cobra.Command {
	var (
		groupBy                           string
		title, artist, album, genre, kind string
		year                              int
		rulePath                          string
		user                              string
		order                             string
		limit                             int
		libraries, primaryLibraries       []string
	)
	cmd := &cobra.Command{
		Use:   "facet --group-by DIM",
		Short: "Group items by a dimension and count each bucket",
		Long: "Groups the items matching the filters (or a --rule document) by one " +
			"dimension and returns each bucket's count. Dimensions: " + groupByList() + ", " +
			"or tag.<KEY> to group by a custom tag's values (use `tag keys` to discover them). " +
			"--order count --limit N is a top-N shelf; note that --limit bounds only what is " +
			"printed, since a facet always aggregates the whole match set. For an alphabetical " +
			"index over a large dimension use `entity list` instead.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			gb := read.GroupBy(groupBy)
			if !gb.Valid() {
				return waxerr.New(waxerr.CodeInvalid, "facet",
					fmt.Sprintf("unknown --group-by %q; valid: %s or tag.<KEY>", groupBy, groupByList()))
			}
			ord := read.FacetOrder(order)
			if !ord.Valid() {
				return waxerr.New(waxerr.CodeInvalid, "facet",
					fmt.Sprintf("unknown --order %q; valid: label|count", order))
			}
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()

			q, err := scopedQuery(ctx(cmd), lib, cmd, "facet", rulePath, queryFlags{
				title: title, artist: artist, album: album, genre: genre, kind: kind, year: year,
			}, libraries, primaryLibraries)
			if err != nil {
				return err
			}

			res, err := lib.Facet(ctx(cmd), q, gb, ord, limit, model.PID(user))
			if err != nil {
				return err
			}

			if g.jsonOut {
				return printJSON(cmd, toFacetView(res))
			}
			tw := tabwriter.NewWriter(out(cmd), 0, 2, 2, ' ', 0)
			fmt.Fprintf(tw, "%s\tCOUNT\n", strings.ToUpper(string(res.GroupBy)))
			for _, b := range res.Buckets {
				fmt.Fprintf(tw, "%s\t%d\n", b.Display, b.Count)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			fmt.Fprintf(out(cmd), "(%d buckets)\n", len(res.Buckets))
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&groupBy, "group-by", "", "facet dimension: "+groupByList()+" or tag.<KEY>")
	f.StringVar(&title, "title", "", "match title (substring)")
	f.StringVar(&artist, "artist", "", "match artist (substring)")
	f.StringVar(&album, "album", "", "match album (substring)")
	f.StringVar(&genre, "genre", "", "match one of an item's genres, by name in any case or punctuation")
	f.StringVar(&kind, "kind", "", "match kind ("+kindList()+", exact)")
	f.IntVar(&year, "year", 0, "match year (exact)")
	f.StringArrayVar(&libraries, "library", nil, "restrict to items with a file in a library, copies included, by pid or registered root path (repeatable)")
	f.StringArrayVar(&primaryLibraries, "primary-library", nil, "restrict to items whose primary file is in a library, by pid or registered root path (repeatable)")
	f.StringVar(&rulePath, "rule", "", "load a JSON rule document (overrides filter flags)")
	f.StringVar(&user, "user", "", "user pid for per-user fields (e.g. rating, starred, play_count) and, with --group-by playlist, for which playlists get buckets; empty = default user")
	f.StringVar(&order, "order", "", "bucket order: label (collation, the default) or count (biggest first)")
	f.IntVar(&limit, "limit", 0, "return at most N buckets (0 = all)")
	_ = cmd.MarkFlagRequired("group-by")
	return cmd
}

func groupByList() string {
	gs := read.GroupBys()
	names := make([]string, len(gs))
	for i, g := range gs {
		names[i] = string(g)
	}
	return strings.Join(names, "|")
}
