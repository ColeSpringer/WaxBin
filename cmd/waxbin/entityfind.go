package main

import (
	"cmp"
	"fmt"
	"text/tabwriter"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/read"
	"github.com/spf13/cobra"
)

// albumAnswerView is what `entity find --json` prints for one thing asked: the ids or the names as
// given, and each album found as `entity info` prints it.
type albumAnswerView struct {
	ReleaseID      string           `json:"releaseId,omitempty"`
	ReleaseGroupID string           `json:"releaseGroupId,omitempty"`
	AlbumArtist    string           `json:"albumArtist,omitempty"`
	Title          string           `json:"title,omitempty"`
	Albums         []entityInfoView `json:"albums"`
}

// newEntityFindCmd finds albums by a MusicBrainz id or by names, where `entity info` takes a pid.
func newEntityFindCmd(g *globals) *cobra.Command {
	var releases, groups []string
	var artist, title string
	cmd := &cobra.Command{
		Use:   "find",
		Short: "Find albums by a MusicBrainz id, or by album artist and title",
		Long: "Looks up the albums the catalog holds of a MusicBrainz release, of any edition of a " +
			"release group, or of an album artist and title, whatever folder they are in. Names are " +
			"read as a scan reads them, so case and punctuation do not matter, and a name or an id " +
			"merged into another finds that one. An album whose tracks are all deleted is listed " +
			"with 0 items.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var refs []read.AlbumRef
			for _, id := range releases {
				refs = append(refs, read.AlbumRef{ReleaseID: id})
			}
			for _, id := range groups {
				refs = append(refs, read.AlbumRef{ReleaseGroupID: id})
			}
			if artist != "" || title != "" {
				refs = append(refs, read.AlbumRef{AlbumArtist: artist, Title: title})
			}
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()
			found, err := lib.FindAlbums(ctx(cmd), refs)
			if err != nil {
				return err
			}
			var pids []model.PID
			for _, albums := range found {
				pids = append(pids, albums...)
			}
			infos, err := lib.EntityByPIDs(ctx(cmd), read.EntityAlbum, pids)
			if err != nil {
				return err
			}
			answers := make([]albumAnswerView, len(refs))
			for i, r := range refs {
				answers[i] = albumAnswerView{ReleaseID: r.ReleaseID, ReleaseGroupID: r.ReleaseGroupID,
					AlbumArtist: r.AlbumArtist, Title: r.Title, Albums: []entityInfoView{}}
				for _, pid := range found[i] {
					if info := infos[pid]; info != nil {
						answers[i].Albums = append(answers[i].Albums, toEntityInfoView(info))
					}
				}
			}
			if g.jsonOut {
				return printJSON(cmd, answers)
			}
			tw := tabwriter.NewWriter(out(cmd), 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "ASKED\tPID\tALBUM\tALBUM ARTIST\tYEAR\tITEMS")
			for _, a := range answers {
				asked := cmp.Or(a.ReleaseID, a.ReleaseGroupID, a.AlbumArtist+" - "+a.Title)
				if len(a.Albums) == 0 {
					fmt.Fprintf(tw, "%s\tnone\n", asked)
				}
				for _, al := range a.Albums {
					year := ""
					if al.Year != 0 {
						year = fmt.Sprint(al.Year)
					}
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\n", asked, al.PID, al.Name, al.AlbumArtist, year, al.ItemCount)
				}
			}
			return tw.Flush()
		},
	}
	f := cmd.Flags()
	f.StringArrayVar(&releases, "release-id", nil, "MusicBrainz release id (repeatable)")
	f.StringArrayVar(&groups, "release-group-id", nil, "MusicBrainz release group id, for every edition of it (repeatable)")
	f.StringVar(&artist, "artist", "", "album artist, with --title")
	f.StringVar(&title, "title", "", "album title, with --artist")
	cmd.MarkFlagsRequiredTogether("artist", "title")
	cmd.MarkFlagsOneRequired("release-id", "release-group-id", "artist")
	return cmd
}
