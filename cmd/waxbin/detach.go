package main

import (
	"fmt"
	"strings"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

func newDetachCmd(g *globals) *cobra.Command {
	var writeBack bool
	cmd := &cobra.Command{
		Use:   "detach PID",
		Short: "Move one track off a MusicBrainz-identified album",
		Long: "Pulls a single track off the album a MusicBrainz id ties it to, its own release id " +
			"or the release group above it, and onto the album its own tags and folder imply, " +
			"leaving that album and its other members alone. Use it when one file was tagged with " +
			"the wrong release and its album title is right; giving it another title " +
			"(`waxbin edit PID --set album=...`) takes it off by itself. An album's only track takes the album " +
			"along: that gives up its id, and keeps its star and a cover somebody chose. Where other tracks were put " +
			"on it with `waxbin edit --on-album`, the last of its own leaves the album and its release to them. A track that " +
			"`waxbin edit --on-album` put on the album comes off it too. To disown the whole thing instead, clear that id with " +
			"`waxbin entity edit album <pid> --set mbid=` or the release_group equivalent.\n\n" +
			"A member's linkage comes from the tags on its file, so a catalog-only detach lasts " +
			"until the next scan re-resolves the item: that is its next retag, move, or content " +
			"change, and not every scan (a byte-identical `scan --force` re-resolves nothing). " +
			"--write-back strips MUSICBRAINZ_ALBUMID from the file, and MUSICBRAINZ_RELEASEGROUPID " +
			"when the member left its release group too, which makes the detach durable. A file " +
			"that never named the id, such as one enrichment matched with its tag writes off, " +
			"owes nothing. One of several members whose own tags and folder put it on the album " +
			"is refused, since the detach would leave it where it is.\n\n" +
			"A song that a locked mbid keeps on its album, while another program has written another " +
			"release into its file, goes to the album that names. The file is right then, and nothing " +
			"is stripped from it.\n\n" +
			"A member a detach would leave where it is, its album and release group holding no " +
			"id or its own tags keeping it on its album, while its file still names an id the " +
			"catalog gave up has only that strip left: after a detach without --write-back, or " +
			"when a release-group clear moved or re-keyed its album. Running detach on it with " +
			"--write-back takes off what the file still names and leaves the catalog as it is. " +
			"Any other member whose album or group holds an id is detached as usual: after an " +
			"album's mbid clear on files that also name a release group, repeat that clear with " +
			"--write-back instead.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, _, err := g.openMutator(cmd)
			if err != nil {
				return err
			}
			defer m.Close()

			pid := model.PID(args[0])
			rep, err := m.Detach(ctx(cmd), pid, waxbin.DetachOptions{WriteBack: writeBack})
			// The catalog change stands even when the tag strip partially failed, so
			// report those as warnings and still print the report.
			if err := surfaceWriteBack(cmd, err); err != nil {
				return withHint(err, detachHint(cmd, g, pid, err))
			}
			warning := detachDurabilityWarning(writeBack, rep)
			if warning != "" {
				fmt.Fprintln(errOut(cmd), warning)
			}
			if rep.ValuesOwed > 0 {
				fmt.Fprintln(errOut(cmd), detachValuesWarning(rep))
			}
			if g.jsonOut {
				return printJSON(cmd, detachView{
					ItemPID: string(rep.ItemPID), OldAlbumPID: string(rep.OldAlbumPID),
					NewAlbumPID: string(rep.NewAlbumPID), NewReleaseGroupPID: string(rep.NewReleaseGroupPID),
					StripsOwed: rep.StripsOwed, ValuesOwed: rep.ValuesOwed,
				})
			}
			if rep.OldAlbumPID == "" {
				// The member was off the id already, so only its file's strip was left.
				if warning == "" && rep.ValuesOwed == 0 {
					fmt.Fprintf(out(cmd), "stripped what %s's file still said of a release it is off; it stays on album %s (release group %s)\n",
						rep.ItemPID, rep.NewAlbumPID, rep.NewReleaseGroupPID)
				} else {
					fmt.Fprintf(out(cmd), "%s stays on album %s (release group %s)\n", rep.ItemPID, rep.NewAlbumPID, rep.NewReleaseGroupPID)
				}
				return nil
			}
			if rep.NewAlbumPID == "" {
				// The member grouped on the release id alone, so there is no heuristic
				// chain for it to land on, exactly as a scan of the stripped file finds.
				fmt.Fprintf(out(cmd), "detached %s from album %s; it now groups on nothing\n",
					rep.ItemPID, rep.OldAlbumPID)
				return nil
			}
			if rep.NewAlbumPID == rep.OldAlbumPID {
				// Its only track, which took it along, or one put on it that its own names keep there.
				fmt.Fprintf(out(cmd), "detached %s, and it is on album %s still, by its own names (release group %s)\n",
					rep.ItemPID, rep.NewAlbumPID, rep.NewReleaseGroupPID)
				return nil
			}
			fmt.Fprintf(out(cmd), "detached %s from album %s onto album %s (release group %s)\n",
				rep.ItemPID, rep.OldAlbumPID, rep.NewAlbumPID, rep.NewReleaseGroupPID)
			return nil
		},
	}
	cmd.Flags().BoolVar(&writeBack, "write-back", false,
		"also strip the MusicBrainz release tags from the file, so a rescan cannot re-adopt it")
	return cmd
}

// detachHint names the command that does what a refused detach of item asks for instead, ""
// when none does. A server's answer carries the refusal's reason and words alone, so the
// album and release group the item sits under are read here. The words name the release group only
// where its id is what ties the item, and clearing that would take it off every album of the group.
func detachHint(cmd *cobra.Command, g *globals, item model.PID, refusal error) string {
	reason := waxerr.ReasonOf(refusal)
	switch reason {
	case model.ReasonDetachStripOwed:
		return fmt.Sprintf("run `waxbin detach %s --write-back`", item)
	case model.ReasonDetachFolded:
		return "`waxbin entity folds album` lists the key its folder folded under, and " +
			"`waxbin entity unfold album <key> --re-resolve` takes that folder back out"
	case model.ReasonDetachNoID:
		if strings.Contains(refusal.Error(), "pay what it owes") {
			return fmt.Sprintf("run `waxbin diagnostics pay %s`", item)
		}
		return ""
	case model.ReasonDetachOwnTags:
	default:
		return ""
	}
	lib, _, err := g.openRead(cmd)
	if err != nil {
		return ""
	}
	defer lib.Close()
	it, err := lib.Get(ctx(cmd), item)
	if err != nil {
		return ""
	}
	if it.ReleaseGroupPID != "" && strings.Contains(refusal.Error(), string(it.ReleaseGroupPID)) {
		return ""
	}
	return fmt.Sprintf("clear the id with `waxbin entity edit album %s --set mbid=`", it.AlbumPID)
}

// detachDurabilityWarning returns the caveat to print after a detach, or "" when there is
// none. The linkage lives in the file's tags, so the catalog change lasts only until a
// scan re-resolves the item unless those tags came off. The caveat follows the member's
// files that still owe a strip once the call is done (DetachReport.StripsOwed), so a file
// naming no id of what the member left gets none, and neither does a strip that landed.
func detachDurabilityWarning(writeBack bool, rep *model.DetachReport) string {
	if rep == nil || rep.StripsOwed == 0 {
		return ""
	}
	if !writeBack {
		return "warning: the file's tags still name the release, so the linkage returns on " +
			"its next retag, move, or content change; detach it again with --write-back to strip them"
	}
	return "warning: the strip did not land, so the file still names the release, and its " +
		"next retag, move, or content change links the member to it again"
}

// detachValuesWarning is the caveat for a detached member whose files still hold what enrichment
// wrote in them of the release.
func detachValuesWarning(rep *model.DetachReport) string {
	return fmt.Sprintf("warning: %d file(s) still hold what enrichment wrote in them of the release. "+
		"The catalog passes it over. Detach it again with --write-back to take them off.", rep.ValuesOwed) + payHint
}

// detachView is the JSON shape for a detach: the album left and the chain landed on. A
// detach that only paid an owed strip left no album.
type detachView struct {
	ItemPID            string `json:"itemPid"`
	OldAlbumPID        string `json:"oldAlbumPid,omitempty"`
	NewAlbumPID        string `json:"newAlbumPid,omitempty"`
	NewReleaseGroupPID string `json:"newReleaseGroupPid,omitempty"`
	StripsOwed         int    `json:"stripsOwed,omitempty"`
	ValuesOwed         int    `json:"valuesOwed,omitempty"`
}
