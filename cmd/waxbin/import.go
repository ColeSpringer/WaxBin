package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

func newImportCmd(g *globals) *cobra.Command {
	var (
		as, sourceType, sourceURL, sourceID, provider string
		profile, dup, showPID, showTitle, epTitle     string
		book, author, bookPID                         string
		disc, part, parts                             int
		apply, asCopy, noPin, placeholder, encoding   bool
		place                                         []string
	)
	cmd := &cobra.Command{
		Use:   "import <file>",
		Short: "Ingest an acquired or manual media file",
		Long: "Routes a file by --as kind. Tracks and books go through the managed-library " +
			"import planner; episodes go into the podcast library as pinned episodes. The " +
			"selected kind is also the scanner override, so --as book can catalog an audiobook " +
			"whose tags do not identify it as one; that kind is then locked (`waxbin provenance` " +
			"shows it, `unlock <pid> kind` clears it) so later scans keep it. WaxBin records an " +
			"acquisition row with the supplied source metadata.\n\n" +
			"--book with --author, or --book-pid, files a book's part into that book at --disc and " +
			"--part whatever its tags say, and later scans keep it there (`book part --clear` " +
			"withdraws that); --book-pid adds a part to a standing book whose title has moved " +
			"since its key was made. With --encoding the file is another encoding of the part of " +
			"the --book-pid book at --disc and --part (of its only part, given none), as a better " +
			"download of the same edition is: the two pair as one part when they run as long, and " +
			"the better of them plays.\n\n" +
			"--place field=value lays a track out by a name its tags do not give, as a download " +
			"matched to a release is: artist and album_artist (each repeatable), album, title, " +
			"track_no, disc_no, year, genre, composer, compilation, album_mbid (the release id) and " +
			"album_pid. A release or an album the library holds puts the file in that album's folder, " +
			"while the album has a song. The file's own tags, and the item made of them, stay as they " +
			"were delivered.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kind := model.Kind(as)
			if kind != model.KindTrack && kind != model.KindBook && kind != model.KindEpisode {
				return waxerr.New(waxerr.CodeInvalid, "import", "invalid --as (use track|book|episode)")
			}
			lib, _, err := g.open(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()

			meta := waxbin.AcquiredMeta{
				SourceType: model.SourceType(sourceType), SourceURL: sourceURL, SourceID: sourceID,
				Provider: provider, Profile: profile, Copy: asCopy, DupPolicy: model.DupPolicy(dup),
				ShowPID: model.PID(showPID), ShowTitle: showTitle, Title: epTitle,
			}
			switch {
			case bookPID != "" && (book != "" || author != ""):
				return waxerr.New(waxerr.CodeInvalid, "import", "--book-pid names the book; --book and --author go without it")
			case book != "" || bookPID != "":
				meta.Book = &waxbin.AcquiredBook{PID: model.PID(bookPID), Title: book, Author: author, Parts: parts, Encodings: encoding}
			case author != "" || parts != 0 || encoding:
				return waxerr.New(waxerr.CodeInvalid, "import", "--author, --parts and --encoding go with --book or --book-pid")
			}
			names, err := parsePlace(place)
			if err != nil {
				return err
			}
			if kind == model.KindEpisode && noPin {
				no := false
				meta.Pinned = &no
			}
			res, err := lib.ImportAcquired(ctx(cmd), waxbin.AcquiredFile{Path: args[0], PlaceholderCover: placeholder, Disc: disc, Part: part, Place: names}, kind, meta)
			if err != nil {
				return err
			}

			// An episode is ingested immediately; a track/book returns a reviewable plan.
			if res.Kind == model.KindEpisode {
				if g.jsonOut {
					return printJSON(cmd, struct {
						Kind    string `json:"kind"`
						Episode string `json:"episode"`
						File    string `json:"file,omitempty"`
						Path    string `json:"path,omitempty"`
					}{"episode", string(res.EpisodePID), string(res.FilePID), res.Path})
				}
				fmt.Fprintf(out(cmd), "Ingested episode %s\n", res.EpisodePID)
				if res.Path != "" {
					fmt.Fprintf(out(cmd), "Attached file: %s\n", res.Path)
				}
				return nil
			}
			if !apply {
				return emitImportPlan(cmd, g, res.Plan)
			}
			rep, err := lib.ApplyImport(ctx(cmd), res.Plan)
			if err != nil {
				return err
			}
			return emitImportReport(cmd, g, args[0], rep)
		},
	}
	f := cmd.Flags()
	f.StringVar(&as, "as", "", "media kind: track|book|episode (required)")
	f.StringVar(&sourceType, "source-type", "", "acquisition source: rss|youtube|manual "+
		"(unset makes no claim: a new row records manual, an existing one keeps its type)")
	f.StringVar(&sourceURL, "source-url", "", "origin URL for provenance; for episodes, the enclosure URL")
	f.StringVar(&sourceID, "source-id", "", "provider-native source id recorded as provenance")
	f.StringVar(&provider, "provider", "", "provider name recorded as provenance")
	f.StringVar(&profile, "profile", "", "organization profile (track/book)")
	f.StringVar(&dup, "dup", "skip",
		"duplicate policy (track/book): skip leaves audio the catalog holds; allow imports it as a copy that joins the item already holding it")
	f.BoolVar(&asCopy, "copy", false, "copy the file instead of moving it")
	f.BoolVar(&apply, "apply", false, "execute a track/book import (default is a review)")
	f.StringVar(&showPID, "show", "", "target show pid for an episode (default: a new manual show)")
	f.StringVar(&showTitle, "show-title", "", "manual show title for a new-show episode")
	f.StringVar(&epTitle, "title", "", "episode title (default the file base name)")
	f.BoolVar(&noPin, "no-pin", false, "do not pin an acquired episode (retention may reclaim it)")
	f.StringVar(&book, "book", "", "the title of the book the file is a part of, whatever its tags say (book)")
	f.StringVar(&author, "author", "", "the author of the book --book names")
	f.StringVar(&bookPID, "book-pid", "", "the standing book the file is a part of (book)")
	f.IntVar(&disc, "disc", 0, "the disc the part is on in its book")
	f.IntVar(&part, "part", 0, "the part's number on its disc (0 = the number its own tags give it)")
	f.IntVar(&parts, "parts", 0, "how many parts the book has")
	f.BoolVar(&encoding, "encoding", false, "the file is another encoding of the part at --disc and --part (book, with --book-pid)")
	f.BoolVar(&placeholder, "placeholder-cover", false,
		"the picture in the file's tags stands in for a cover, as a video thumbnail does (track/book; see `art placeholder`)")
	f.StringArrayVar(&place, "place", nil, "lay a track out by field=value where its tags say otherwise (repeatable)")
	_ = cmd.MarkFlagRequired("as")
	cmd.AddCommand(newImportTakeBackCmd(g))
	return cmd
}

// parsePlace reads the --place flags, nil for none.
func parsePlace(flags []string) (*waxbin.AcquiredPlace, error) {
	if len(flags) == 0 {
		return nil, nil
	}
	p := &waxbin.AcquiredPlace{}
	bad := func(msg string) error { return waxerr.New(waxerr.CodeInvalid, "import", msg) }
	texts := map[string]*string{"album": &p.Album, "title": &p.Title, "genre": &p.Genre, "composer": &p.Composer,
		"album_mbid": &p.ReleaseID, "album_pid": (*string)(&p.AlbumPID)}
	numbers := map[string]*int{"track_no": &p.TrackNo, "disc_no": &p.DiscNo, "year": &p.Year}
	lists := map[string]*[]string{"artist": &p.Artists, "album_artist": &p.AlbumArtists}
	for _, f := range flags {
		field, value, ok := strings.Cut(f, "=")
		if !ok || value == "" {
			return nil, bad("--place takes field=value, not " + strconv.Quote(f))
		}
		if dst := texts[field]; dst != nil {
			*dst = value
		} else if dst := lists[field]; dst != nil {
			*dst = append(*dst, value)
		} else if dst := numbers[field]; dst != nil {
			n, err := strconv.Atoi(value)
			if err != nil {
				return nil, bad("--place " + field + " takes a number, not " + strconv.Quote(value))
			}
			*dst = n
		} else if field == "compilation" {
			b, err := strconv.ParseBool(value)
			if err != nil {
				return nil, bad("--place compilation takes true or false, not " + strconv.Quote(value))
			}
			p.Compilation = &b
		} else {
			return nil, bad("--place has no field " + strconv.Quote(field) +
				" (use artist, album_artist, album, title, track_no, disc_no, year, genre, composer, compilation, album_mbid or album_pid)")
		}
	}
	return p, nil
}
