package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/read"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

// newEntityCmd is the parent for entity-level curation, lookup, and per-user state:
// editing identifiers and sort-name overrides on a shared artist, release group, or
// album (as opposed to the per-item `edit`), reading an entity's summary by pid, and
// starring or rating a whole entity for a user. Entity edits are recorded in the
// entity_curation table and, by default, locked so an enrichment pass leaves them alone;
// entity stars and ratings live in entity_play_state, the entity-scoped twin of an item's
// star/rating.
func newEntityCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "entity",
		Short: "Curate, look up, and star shared entities",
		Long: "Edit identifiers and sort-name overrides on a shared entity rather than one item, " +
			"look one up by pid, or star and rate a whole entity for a user.\n\n" +
			"Editable entity types: artist, release_group, album.\n" +
			"Artist fields: sort, mbid.\n" +
			"Release-group fields: sort, mbid, type (album|ep|single|compilation|audiobook), " +
			"original_date (1973, 1973-03 or 1973-03-01).\n" +
			"Album fields: sort, mbid, barcode, label, catalog_number, media, country. A label or " +
			"catalog_number can hold several, with \";\" between them.\n" +
			"`entity rename` is the other verb: those fields never key an entity, while a " +
			"rename moves the key itself. Renamable types: album, release_group, artist.\n" +
			"`entity lock` and `entity unlock` lock and unlock those fields as they stand.\n" +
			"`entity info` reads those three plus genre and series.\n" +
			"`entity find` finds albums by a MusicBrainz id, or by album artist and title.\n" +
			"Star-able types (star/rate/state/stars/ratings): artist, release_group, album, genre.\n" +
			"`entity folds` and `entity unfold` list and forget the keys folded into an " +
			"entity: artist, release_group, album, genre, series.",
	}
	cmd.AddCommand(
		newEntityEditCmd(g), newEntityLockCmd(g, true), newEntityLockCmd(g, false), newEntityRenameCmd(g), newEntityShowCmd(g), newEntityInfoCmd(g),
		newEntityListCmd(g), newEntityFindCmd(g),
		newEntityStarCmd(g), newEntityRateCmd(g), newEntityStateCmd(g), newEntityStarsCmd(g), newEntityRatingsCmd(g),
		newEntityFoldsCmd(g), newEntityUnfoldCmd(g),
	)
	return cmd
}

// newEntityListCmd enumerates one kind's entities in collation order, keyset-paged.
// It is `entity info` over the whole kind rather than one pid: the alphabetical index
// a facet cannot page, since paging a facet re-runs its whole aggregation.
func newEntityListCmd(g *globals) *cobra.Command {
	var (
		cursor string
		limit  int
	)
	cmd := &cobra.Command{
		Use:   "list <type>",
		Short: "List a kind's entities in collation order, one page at a time",
		Long: "Enumerates every entity of one kind in collation order (sort key, then pid), " +
			"a page at a time. Pass the printed next cursor back as --cursor for the following " +
			"page. Each row is the same summary `entity info` prints for a single pid. An artist the " +
			"catalog has nothing by, a producer or a lyricist say, is not listed.\n\n" +
			"Entity types: " + entityKindList() + ".\n\n" +
			"Counts come from the maintained rollups, which are track-based for artist and " +
			"release group, so an artist's item count can differ from the artist facet's " +
			"bucket count (that one counts a book under its author). Both are correct; they " +
			"answer different questions.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kind := read.EntityKind(args[0])
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()
			page, err := lib.EntityPage(ctx(cmd), kind, read.Cursor(cursor), limit)
			if err != nil {
				return err
			}
			if g.jsonOut {
				return printJSON(cmd, toEntityPageView(page))
			}
			tw := tabwriter.NewWriter(out(cmd), 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "PID\tNAME\tITEMS\tDURATION")
			for _, e := range page.Entities {
				fmt.Fprintf(tw, "%s\t%s\t%d\t%s\n", e.PID, e.Name, e.ItemCount, durationLabel(e.TotalDurationMS))
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			fmt.Fprintf(out(cmd), "(%d %s)\n", len(page.Entities), kind)
			if page.HasMore {
				fmt.Fprintf(out(cmd), "next cursor: %s\n", page.Next)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&cursor, "cursor", "", "keyset cursor from a prior page's next cursor")
	f.IntVar(&limit, "limit", 0, "entities per page (0 = default)")
	return cmd
}

func newEntityEditCmd(g *globals) *cobra.Command {
	var (
		sets      []string
		noLock    bool
		keepLock  bool
		force     model.Force
		writeBack bool
		foundIDs  bool
	)
	cmd := &cobra.Command{
		Use:   "edit <type> <pid> --set field=value [--set field=value ...]",
		Short: "Edit fields on a shared entity",
		Long: "Edit identifiers and sort-name overrides on a shared entity. --write-back also " +
			"fans the values that round-trip through a scan across the entity's member files' " +
			"on-disk tags: an album's MUSICBRAINZ_ALBUMID, BARCODE, LABEL, CATALOGNUMBER, " +
			"RELEASECOUNTRY, and ALBUMSORT, a release group's MUSICBRAINZ_RELEASEGROUPID and " +
			"ORIGINALDATE, and an artist's id and sort, as ARTISTSORT and ALBUMARTISTSORT where the credit names nobody else. An album's or a release group's id goes on every member " +
			"file or none: when one of them is " +
			"in a read-only library, off disk, or shared, it is held from all of them and stays " +
			"owed, and the same edit with --write-back writes it once they can take it, with " +
			"--force while the field is locked. A value edited to what the entity already holds " +
			"changes nothing in the catalog, so repeating an edit with --write-back is how a " +
			"value it left owed reaches the files. A release group's sort and type and an " +
			"album's media stay catalog-only: a track's own medium is `edit --set media=...`.\n\n" +
			"An album's barcode, label, catalog_number, media and country and a release group's " +
			"original_date are what most of its files say until one is set here. One cleared with " +
			"--no-lock goes back to what the files say, and with --write-back is taken out of them. A track " +
			"that `edit` gave another label, catalog_number, barcode or country than the album's keeps it, and " +
			"so does its file; one that said what the album did goes along with it.\n\n" +
			"Changing or clearing an album's mbid takes along what enrichment found by the one it had: " +
			"its cover, label, barcode, catalog number, country and medium, unless locked. With " +
			"--write-back what `enrich --write-tags` put of those in the files comes off them too, and " +
			"a file that states another of its own keeps it.\n\n" +
			"An artist's mbid goes into every file that names the artist as its artist or album " +
			"artist, a guest included, in MUSICBRAINZ_ARTISTID or MUSICBRAINZ_ALBUMARTISTID. A " +
			"file lists an id there for everybody it credits or for nobody, so one that also " +
			"credits somebody whose id is not known is left as it is and named, and takes both " +
			"once that artist's id is set. One that was only found, by a lookup or in another file, counts " +
			"once `entity lock` or an edit confirms it, or for one edit with --found-ids. A clear takes the id off the files that list it, and " +
			"with it the ids of the others such a file credits, which go back once the artist has " +
			"one again. A file that comes to credit the artist later without the id, and could list it, owes it, and " +
			"the same edit with --write-back writes it.\n\n" +
			"Moving an artist's or a release group's mbid, a clear or a correction, takes back " +
			"what enrichment matched on the old id (an artist's alternate names, relations and " +
			"fetched pictures) and queues the entity to be looked up again. An artist cleared " +
			"with the lock on, the default, is asked again by name, and a match lands nothing on it, " +
			"nor is a portrait fetched for it by name.\n\n" +
			"While an album's mbid is locked, set or cleared, the songs on it stay there whatever " +
			"release another program writes into their files. The files owe the id, and the same edit " +
			"with --write-back and --force puts it back. `waxbin detach` lets one song go where its " +
			"file says, and `scan --force --ignore-locks` takes the files' word for all of them. A " +
			"locked release group's mbid keeps its albums in the group, not a song that another " +
			"program gave the release of another album.\n\n" +
			"Clearing an album's or release group's mbid with `--set mbid=` re-keys the chain, " +
			"but the member files that name the id still name it. An album's clear made with the " +
			"lock on, the default, holds the songs all the same; any other catalog-only clear lasts " +
			"until a scan re-resolves them: their next retag, move, or content change, and not " +
			"every scan. A file names the id its key was read from, and a column id once a write " +
			"put it there; an id enrichment matched with its tag writes off, or one set without " +
			"--write-back, is on no file and leaves nothing to strip. With --write-back the clear " +
			"also strips that one id from the files that name it, which is what makes it " +
			"durable. An album clear strips MUSICBRAINZ_ALBUMID and a " +
			"release-group clear strips MUSICBRAINZ_RELEASEGROUPID; neither takes the other's, " +
			"since the identity the clear left standing still has to resolve.\n\n" +
			"A clear without --write-back, or one a file refused, leaves the strip owed " +
			"(`waxbin diagnostics` lists it). To pay it later, go to the album or release group " +
			"the members sit under now: if it holds no id, clear its mbid again with " +
			"--write-back, which changes nothing in the catalog and strips what the files owe; " +
			"if it holds one, because the clear merged it into a twin with an id or an id was " +
			"set since, set that id again with --write-back, which replaces the tag whole. " +
			"`waxbin diagnostics pay <item>...` does either for the tracks it names. " +
			"`waxbin detach <item> --write-back` pays one member's file once neither its album " +
			"nor its release group holds an id, as for an album a release-group clear moved.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			et := model.MergeEntity(args[0])
			if !model.EntityEditable(et) {
				return waxerr.New(waxerr.CodeInvalid, "entity edit", fmt.Sprintf("unknown or non-editable entity type %q (want artist, release_group, or album)", args[0]))
			}
			pid := model.PID(args[1])
			edits, err := parseSetFlags(sets)
			if err != nil {
				return err
			}
			m, _, err := g.openMutator(cmd)
			if err != nil {
				return err
			}
			defer m.Close()
			rep, err := m.EditEntity(ctx(cmd), et, pid, edits, waxbin.EntityEditOptions{
				WriteBack: writeBack, Lock: lockChange(noLock, keepLock), Force: force, FoundIDs: foundIDs,
			})
			// Classified before surfacing, which reports the failures and returns nil.
			warning := cmp.Or(entityClearDurabilityWarning(et, edits, writeBack, rep), entityValuesWarning(et, edits, rep))
			if err := surfaceWriteBack(cmd, err); err != nil {
				if _, ok := edits["art"]; ok && waxerr.Is(err, waxerr.CodeInvalid) {
					return withHint(err, fmt.Sprintf("use `waxbin art set %s --type %s --file <image>` to set the cover (--clear in place of --file removes it), and `%s` to release its lock",
						pid, et, artUnlockCmd(model.ArtEntity(et), pid, model.ArtRoleFront)))
				}
				return err
			}
			if warning != "" {
				fmt.Fprintln(errOut(cmd), warning)
			}
			// A clear that re-keyed onto a twin took this entity with it, so naming the
			// pid the user typed would name a row that no longer exists.
			view := struct {
				Type        string            `json:"type"`
				PID         model.PID         `json:"pid"`
				Fields      int               `json:"fields"`
				MergedInto  model.PID         `json:"mergedInto,omitempty"`
				Merges      []entityMergeView `json:"merges,omitempty"`
				MovedAlbums []string          `json:"movedAlbums,omitempty"`
				StripsOwed  int               `json:"stripsOwed,omitempty"`
				ValuesOwed  int               `json:"valuesOwed,omitempty"`
				Written     int               `json:"written,omitempty"`
			}{Type: string(et), PID: pid, Fields: len(edits)}
			if rep == nil {
				return reply(cmd, g, view, fmt.Sprintf("edited %d field(s) on %s %s\n", len(edits), et, pid))
			}
			view.MergedInto, view.Merges = rep.MergedInto, entityMergeViews(rep.Merges)
			view.MovedAlbums, view.StripsOwed, view.ValuesOwed, view.Written = pidStrings(rep.MovedAlbums), rep.StripsOwed, rep.ValuesOwed, rep.Written
			text := fmt.Sprintf("edited %d field(s) on %s %s\n", len(edits), et, pid)
			if rep.MergedInto != "" {
				text = fmt.Sprintf("cleared the mbid; %s %s merged into %s\n", et, pid, rep.MergedInto)
			}
			if writeBack {
				text += fmt.Sprintf("%d file(s) written\n", rep.Written)
			}
			return reply(cmd, g, view, text+mergeLines(pid, rep.Merges)+movedLines(rep.MovedAlbums))
		},
	}
	f := cmd.Flags()
	f.StringArrayVar(&sets, "set", nil, "field=value to set (repeatable; empty value clears)")
	f.BoolVar(&noLock, "no-lock", false, "unlock the edited fields (they default to locked)")
	f.BoolVar(&keepLock, "keep-lock", false, keepLockUsage("the edited fields"))
	cmd.MarkFlagsMutuallyExclusive("no-lock", "keep-lock")
	forceVar(cmd, &force, "override a locked entity field")
	f.BoolVar(&writeBack, "write-back", false, "also fan the values across the entity's member files' on-disk tags")
	f.BoolVar(&foundIDs, "found-ids", false, "with --write-back of an artist's mbid, let ids found for the others a file credits go in unconfirmed")
	return cmd
}

// newEntityLockCmd builds `entity lock` or `entity unlock`, which leave the values alone.
func newEntityLockCmd(g *globals, lock bool) *cobra.Command {
	var holder lockHolder
	verb, past := "lock", "locked"
	short := "Lock an entity's fields as they stand"
	long := "Locks fields of an artist, a release group or an album without editing them, so an " +
		"enrichment pass leaves them alone and `entity edit` needs --force. The fields are " +
		"those `entity edit` takes. A field with no value is held empty, and a sort with no " +
		"override at the spelling the entity sorts by now. A lock on an album's or a release " +
		"group's mbid holds its songs too (see `entity edit --help`). `enrich --write-tags` " +
		"leaves a locked value out of the files; `entity edit --write-back --force` with the " +
		"same value puts it there. The lock is recorded as yours, over one that stood there " +
		"already, and `entity show` names it beside where the value came from. For the artwork, " +
		"use `waxbin art lock --type <entity>`."
	if !lock {
		verb, past = "unlock", "unlocked"
		short = "Clear locks on an entity's fields"
		long = "Clears the lock on fields of an artist, a release group or an album and leaves their " +
			"values as they are, but for one only the lock held, which goes by the files again: a " +
			"sort, an album's label, catalog_number, barcode, country or media, a release group's " +
			"original_date. " +
			"An enrichment pass may write them again, and looks up the ones that have no value. " +
			"For the artwork, use `waxbin art unlock --type <entity>`."
	}
	cmd := &cobra.Command{
		Use:   verb + " <type> <pid> <field>...",
		Short: short,
		Long:  long,
		Args:  cobra.MinimumNArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			et, pid, fields := model.MergeEntity(args[0]), model.PID(args[1]), args[2:]
			if !model.EntityEditable(et) {
				return waxerr.New(waxerr.CodeInvalid, "entity "+verb, fmt.Sprintf("unknown or non-editable entity type %q (want artist, release_group, or album)", args[0]))
			}
			opts, err := holder.options("entity " + verb)
			if err != nil {
				return err
			}
			m, _, err := g.openMutator(cmd)
			if err != nil {
				return err
			}
			defer m.Close()
			if lock {
				err = m.LockEntity(ctx(cmd), et, pid, opts, fields...)
			} else {
				err = m.UnlockEntity(ctx(cmd), et, pid, fields...)
			}
			if err != nil {
				if slices.Contains(fields, "art") && waxerr.Is(err, waxerr.CodeInvalid) {
					return withHint(err, fmt.Sprintf("use `waxbin art %s %s --type %s`", verb, pid, et))
				}
				return err
			}
			return reply(cmd, g, struct {
				Type   string    `json:"type"`
				PID    model.PID `json:"pid"`
				Fields []string  `json:"fields"`
				Locked bool      `json:"locked"`
			}{string(et), pid, fields, lock}, fmt.Sprintf("%s %s on %s %s\n", past, strings.Join(fields, ", "), et, pid))
		},
	}
	if lock {
		holder.flags(cmd)
	}
	return cmd
}

// renameOutcomeLine is the one-line report a rename prints. Each outcome needs its own
// sentence: merged means the pid the user typed is gone, and refreshed means the key did
// not move at all, which is worth saying so a case-only rename does not read as a no-op.
// The counts are of what carries the rename, some of which may have read the name already.
func renameOutcomeLine(et model.MergeEntity, pid model.PID, rep *model.EntityRenameReport) string {
	// The credit half is named separately because it is a different edit surface, and a
	// rename that moved a producer credit reads as having moved nothing without it.
	moved := fmt.Sprintf("%d member(s)", rep.Members)
	switch {
	case rep.Members == 0:
		moved = fmt.Sprintf("%d credit(s)", rep.Credits)
	case rep.Credits > 0:
		moved += fmt.Sprintf(" and %d credit(s)", rep.Credits)
	}
	moved += " carry the rename"
	switch rep.Outcome {
	case model.EntityRenameMerged:
		return fmt.Sprintf("%s; %s %s merged into %s", moved, et, pid, rep.MergedInto)
	case model.EntityRenameRefreshed:
		return fmt.Sprintf("%s; %s %s kept its key and refreshed its display", moved, et, pid)
	default:
		return fmt.Sprintf("%s; %s %s kept its pid on a new key", moved, et, pid)
	}
}

func newEntityRenameCmd(g *globals) *cobra.Command {
	var (
		sets      []string
		noLock    bool
		keepLock  bool
		force     model.Force
		writeBack bool
	)
	cmd := &cobra.Command{
		Use:   "rename <type> <pid> --set field=value [--set field=value ...]",
		Short: "Rename a whole album, release group or artist, keeping its row",
		Long: "Renames a shared entity by editing the keying fields of every one of its members " +
			"at once, so the entity's identity key moves and the row stays: its pid, artwork, " +
			"curation, stars, and enrichment marker all survive. This is what `edit` cannot do, " +
			"since the fields `edit` writes never key an entity.\n\n" +
			"Renamable types and their fields: album (album, album_artist), release_group " +
			"(album, album_artist), artist (name). The artist rung takes one field because the " +
			"item-level tag it writes differs per reference: a track credits an artist through " +
			"ARTIST or ALBUMARTIST, a book through its author. The new name goes where the old " +
			"one stands in each credit, so \"Alpha feat. Beta\" keeps its \"feat.\" and its Beta, " +
			"and a credit that reads the new name already is left as it is. A contributor credit " +
			"in any other role (a book's author, narrator, translator and editor, a track's " +
			"producer and composer) moves on the credit surface in the same transaction and is " +
			"counted separately. A rename locks what " +
			"it wrote on both surfaces, so by default every item whose credit moved comes out " +
			"with that credit.<role> locked; --no-lock leaves them all writable. A rename that " +
			"locks also folds the keys it leaves into the entity, so a file read later under the " +
			"old name joins it (`entity folds` lists them, `entity unfold` forgets one); `edit` " +
			"and `credit` never fold.\n\n" +
			"Renaming a name to nothing is refused, as is a member with a locked keying field " +
			"(use --force), members whose files sit in different folders that neither a merge nor " +
			"an organize made one album (the album key carries the folder, so no one key covers " +
			"them), and a release group whose albums are titled apart. Each of those would " +
			"otherwise leave the entity split in two with nothing saying so. So is an artist's " +
			"new name that a credit would read as several artists, such as one with \"feat.\" in " +
			"it, or with \"&\" for a book's author or narrator.\n\n" +
			"An album whose members carry no ALBUMARTIST is anchored on the first credited " +
			"artist, or on Various Artists for a compilation by several, so renaming album_artist there moves the release-group anchor with it and " +
			"the album can come out under a different group. The report names any album that " +
			"moved, and every artist, release group or album the rename merged into another: an " +
			"artist renamed onto another takes along its groups of a title the other has, and an " +
			"album whose edition sits in the other's folder.\n\n" +
			"The rename is catalog-only by default, and a member's chain comes from the tags in " +
			"its file, so it lasts until a scan re-resolves those members: their next retag, " +
			"move, or content change. --write-back writes the new values into every member " +
			"file's tags, which is what makes it durable.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			et := model.MergeEntity(args[0])
			if !model.EntityRenamable(et) {
				return waxerr.New(waxerr.CodeInvalid, "entity rename", fmt.Sprintf("cannot rename a %q entity (want album, release_group, or artist)", args[0]))
			}
			pid := model.PID(args[1])
			fields, err := parseSetFlags(sets)
			if err != nil {
				return err
			}
			m, _, err := g.openMutator(cmd)
			if err != nil {
				return err
			}
			defer m.Close()
			rep, err := m.RenameEntity(ctx(cmd), et, pid, fields, waxbin.RenameOptions{
				WriteBack: writeBack, Lock: lockChange(noLock, keepLock), Force: force,
			})
			// Classified before surfacing, which reports the failures and returns nil.
			warning := renameDurabilityWarning(writeBack, err)
			if err := surfaceWriteBack(cmd, err); err != nil {
				return err
			}
			if warning != "" {
				fmt.Fprintln(errOut(cmd), warning)
			}
			if g.jsonOut {
				return printJSON(cmd, entityRenameView{
					EntityPID: string(rep.EntityPID), Outcome: string(rep.Outcome),
					MergedInto: string(rep.MergedInto), Merges: entityMergeViews(rep.Merges),
					MovedAlbums: pidStrings(rep.MovedAlbums), Members: rep.Members, Credits: rep.Credits,
				})
			}
			fmt.Fprintln(out(cmd), renameOutcomeLine(et, pid, rep))
			fmt.Fprint(out(cmd), mergeLines(pid, rep.Merges)+movedLines(rep.MovedAlbums))
			return nil
		},
	}
	f := cmd.Flags()
	f.StringArrayVar(&sets, "set", nil, "field=value to rename to (repeatable)")
	f.BoolVar(&noLock, "no-lock", false,
		"unlock the renamed fields and credits on every member (they default to locked)")
	f.BoolVar(&keepLock, "keep-lock", false, keepLockUsage("the renamed fields and credits"))
	cmd.MarkFlagsMutuallyExclusive("no-lock", "keep-lock")
	forceVar(cmd, &force, "override a locked keying field or credit on a member")
	f.BoolVar(&writeBack, "write-back", false, "also write the new values into every member file's tags")
	// No --dry-run. Every interesting answer this command has (whether the entity moves,
	// merges, or is refused for an uncovered reference) is decided inside the write
	// transaction, so a preview that stopped short of it could only restate the flags
	// back and would read as an approval the store had not given.
	return cmd
}

// pidMapStrings renders a pid-to-pid map for JSON, nil for none.
func pidMapStrings(m map[model.PID]model.PID) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[string(k)] = string(v)
	}
	return out
}

// pidStrings renders pids for JSON, nil for none.
func pidStrings(pids []model.PID) []string {
	if len(pids) == 0 {
		return nil
	}
	out := make([]string, 0, len(pids))
	for _, p := range pids {
		out = append(out, string(p))
	}
	return out
}

// entityMergeView is the --json shape of one merge a report names, in the merge command's
// own words.
type entityMergeView struct {
	EntityType string `json:"entityType"`
	Loser      string `json:"loser"`
	Survivor   string `json:"survivor"`
}

func entityMergeViews(ms []model.EntityMerge) []entityMergeView {
	if len(ms) == 0 {
		return nil
	}
	out := make([]entityMergeView, len(ms))
	for i, m := range ms {
		out[i] = entityMergeView{EntityType: string(m.EntityType), Loser: string(m.Loser), Survivor: string(m.Survivor)}
	}
	return out
}

// mergeLines lists what a write merged beside the entity the caller named, whose own
// merge the outcome line already says.
func mergeLines(named model.PID, ms []model.EntityMerge) string {
	var b strings.Builder
	for _, m := range ms {
		if m.Loser != named {
			fmt.Fprintf(&b, "  %s %s merged into %s\n", m.EntityType, m.Loser, m.Survivor)
		}
	}
	return b.String()
}

// movedLines lists the albums a write left under a different release group, one line each.
func movedLines(albums []model.PID) string {
	var b strings.Builder
	for _, album := range albums {
		fmt.Fprintf(&b, "  album %s moved to a different release group\n", album)
	}
	return b.String()
}

// entityRenameView is the --json shape of a rename report.
type entityRenameView struct {
	EntityPID   string            `json:"entityPid"`
	Outcome     string            `json:"outcome"`
	MergedInto  string            `json:"mergedInto,omitempty"`
	Merges      []entityMergeView `json:"merges,omitempty"`
	MovedAlbums []string          `json:"movedAlbums,omitempty"`
	Members     int               `json:"members"`
	Credits     int               `json:"credits,omitempty"`
}

// renameDurabilityWarning returns the caveat to print after a rename, or "" when there is
// none. A member's chain is derived from the tags in its file, so a catalog-only rename is
// undone by the next scan that re-resolves it.
func renameDurabilityWarning(writeBack bool, err error) string {
	if !writeBack {
		return "warning: the member files still carry the old values, so the rename is undone " +
			"on their next retag, move, or content change; pass --write-back to make it stick"
	}
	if _, ok := errors.AsType[*waxbin.WriteBackError](err); ok {
		return "warning: the write-back did not reach every member, so those files still carry " +
			"the old values and re-split the entity on their next retag, move, or content change"
	}
	return ""
}

// entityClearDurabilityWarning returns the caveat to print after an mbid clear, or "" when
// there is none. A scan reads the ids in the files, so a clear those files still name is
// undone by the next one that re-resolves them. The caveat follows the files that still owe the
// clear's strip once the call is done (EntityEditReport.StripsOwed), so a clear that took
// nothing back and left nothing owed, or one its write-back paid, gets none. So does any other
// edit.
func entityClearDurabilityWarning(et model.MergeEntity, edits map[string]string, writeBack bool, rep *model.EntityEditReport) string {
	if v, ok := edits["mbid"]; !ok || strings.TrimSpace(v) != "" {
		return ""
	}
	if rep == nil || rep.StripsOwed == 0 {
		return ""
	}
	if et == model.MergeArtist {
		said := "%d file(s) still list the id beside the artist. "
		if writeBack {
			said = "the id did not come off %d file(s) listing it beside the artist. "
		}
		return fmt.Sprintf("warning: "+said+"Repeat this clear with --write-back to take it off, adding --force while the field is locked.", rep.StripsOwed)
	}
	if !writeBack {
		return fmt.Sprintf("warning: %d member file(s) still name the id, so the linkage returns on their "+
			"next retag, move, or content change. ", rep.StripsOwed) + entityStripHint(et, rep)
	}
	return fmt.Sprintf("warning: the strip did not reach %d member file(s), so they still name the id "+
		"and re-fork the identity on their next retag, move, or content change. ", rep.StripsOwed) + entityStripHint(et, rep)
}

// entityValuesWarning returns the caveat to print after an edit of an album's mbid while member
// files still hold what enrichment wrote in them by the id it had, or "".
func entityValuesWarning(et model.MergeEntity, edits map[string]string, rep *model.EntityEditReport) string {
	if rep == nil || rep.ValuesOwed == 0 {
		return ""
	}
	hint := "Repeat this edit with --write-back to take them off, adding --force while the field is locked." + payHint
	if strings.TrimSpace(edits["mbid"]) == "" {
		hint = entityStripHint(et, rep)
	}
	return fmt.Sprintf("warning: %d member file(s) still hold what enrichment wrote in them of the release the album had. "+
		"The catalog passes it over. ", rep.ValuesOwed) + hint
}

// payHint points at the command that pays a track's files by themselves, whatever they owe.
const payHint = " `waxbin diagnostics pay <item>...` does as much for the tracks it names."

// entityStripHint says how to strip the member files once they can be written: the clear
// repeated on the entity it named, or paid through the one it merged into, and for an
// album a group clear moved, through the group it sits under now. An entity holding an id
// by then is paid by setting that id again, since clearing it would disown it.
func entityStripHint(et model.MergeEntity, rep *model.EntityEditReport) string {
	pay := func(target string) string {
		return "clear the mbid of " + target + " with --write-back if it holds no id, or set its id again with --write-back if it holds one"
	}
	var b strings.Builder
	if rep != nil && rep.MergedInto != "" {
		fmt.Fprintf(&b, "The %s merged into %s, so to strip its files, %s, adding --force while the field is locked.",
			strings.ReplaceAll(string(et), "_", " "), rep.MergedInto, pay(string(rep.MergedInto)))
	} else {
		b.WriteString("Repeat this clear with --write-back to strip it, adding --force while the field is locked.")
	}
	if rep != nil && len(rep.MovedAlbums) > 0 {
		moved, whose, target := "Album %s now sits under another release group (`waxbin entity info album <pid>` names it)", "its", "that group"
		if len(rep.MovedAlbums) > 1 {
			moved, whose, target = "Albums %s now sit under other release groups (`waxbin entity info album <pid>` names each)", "their", "each group"
		}
		fmt.Fprintf(&b, " "+moved+"; to strip %s members' files, %s, or strip one member's file with "+
			"`waxbin detach <item> --write-back`.", strings.Join(pidStrings(rep.MovedAlbums), ", "), whose, pay(target))
	}
	b.WriteString(payHint)
	return b.String()
}

func newEntityShowCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "show <type> <pid>",
		Short: "Show an entity's curated fields",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			et := model.MergeEntity(args[0])
			pid := model.PID(args[1])
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()
			rows, err := lib.EntityCuration(ctx(cmd), et, pid)
			if err != nil {
				return err
			}
			if g.jsonOut {
				return printJSON(cmd, entityCurationViews(rows))
			}
			if len(rows) == 0 {
				fmt.Fprintln(out(cmd), "(no curated fields)")
				return nil
			}
			tw := tabwriter.NewWriter(out(cmd), 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "FIELD\tSOURCE\tLOCKED BY\tVALUE")
			for _, r := range rows {
				lock := "-"
				if r.Locked {
					lock = attribution(r.LockSource, r.LockProvider, "")
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.Field, attribution(r.Source, r.Provider, ""), lock, r.Value)
			}
			return tw.Flush()
		},
	}
	return cmd
}

// newEntityInfoCmd reads one entity's summary by pid. It is named `info`, not
// `get`: `entity show` already prints the curation rows alone, and get/show as
// two different data contracts under one noun would read ambiguous.
func newEntityInfoCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "info <type> <pid>",
		Short: "Show an entity's summary (identity, links, counts, libraries)",
		Long: "Looks up one shared entity by pid and prints its identity, parent links, " +
			"membership counts, and the libraries its members' files live in.\n\n" +
			"Entity types: " + entityKindList() + ".",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			kind := read.EntityKind(args[0])
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()
			info, err := lib.EntityByPID(ctx(cmd), kind, model.PID(args[1]))
			if err != nil {
				return err
			}
			if g.jsonOut {
				return printJSON(cmd, toEntityInfoView(info))
			}
			tw := tabwriter.NewWriter(out(cmd), 0, 2, 2, ' ', 0)
			fmt.Fprintf(tw, "KIND\t%s\n", info.Kind)
			fmt.Fprintf(tw, "PID\t%s\n", info.PID)
			fmt.Fprintf(tw, "NAME\t%s\n", info.Name)
			fmt.Fprintf(tw, "SORT\t%s\n", info.SortKey)
			if info.MBID != "" {
				fmt.Fprintf(tw, "MBID\t%s\n", info.MBID)
			}
			if info.Type != "" {
				fmt.Fprintf(tw, "TYPE\t%s\n", info.Type)
			}
			if info.Year != 0 {
				fmt.Fprintf(tw, "YEAR\t%d\n", info.Year)
			}
			if info.OriginalDate != "" {
				fmt.Fprintf(tw, "ORIGINAL DATE\t%s\n", info.OriginalDate)
			}
			if info.Barcode != "" {
				fmt.Fprintf(tw, "BARCODE\t%s\n", info.Barcode)
			}
			if info.Label != "" {
				fmt.Fprintf(tw, "LABEL\t%s\n", info.Label)
			}
			if info.CatalogNumber != "" {
				fmt.Fprintf(tw, "CATALOG NO\t%s\n", info.CatalogNumber)
			}
			if info.Media != "" {
				fmt.Fprintf(tw, "MEDIA\t%s\n", info.Media)
			}
			if info.Country != "" {
				fmt.Fprintf(tw, "COUNTRY\t%s\n", info.Country)
			}
			if info.AlbumArtist != "" {
				fmt.Fprintf(tw, "ALBUM ARTIST\t%s\n", info.AlbumArtist)
				for _, a := range info.AlbumArtists {
					fmt.Fprintf(tw, "CREDITED\t%s %s\n", a.PID, a.Name)
				}
			}
			if info.ArtistPID != "" {
				fmt.Fprintf(tw, "ARTIST\t%s\n", info.ArtistPID)
			}
			if info.ReleaseGroupPID != "" {
				fmt.Fprintf(tw, "RELEASE GROUP\t%s\n", info.ReleaseGroupPID)
			}
			fmt.Fprintf(tw, "ITEMS\t%d\n", info.ItemCount)
			if info.Kind == read.EntityArtist {
				fmt.Fprintf(tw, "RELEASE GROUPS\t%d\n", info.ReleaseGroupCount)
			}
			fmt.Fprintf(tw, "DURATION\t%s\n", durationLabel(info.TotalDurationMS))
			fmt.Fprintf(tw, "LIBRARIES\t%s\n", strings.Join(pidStrings(info.LibraryPIDs), ", "))
			fmt.Fprintf(tw, "PRIMARY LIBRARIES\t%s\n", strings.Join(pidStrings(info.PrimaryLibraryPIDs), ", "))
			return tw.Flush()
		},
	}
	return cmd
}

// parseStarEntity parses the <type> argument of the star/rate/state/stars commands into
// a model.MergeEntity, the star-able entity vocabulary (artist/release_group/album/genre).
// It is stricter than `entity info` (which also reads genre and series through
// read.EntityKind) and than `merge` (which takes series too): only the four types that
// carry per-user state are accepted here, which is what MergeEntity.Starrable names. A
// known type that simply has no state to show refuses on that ground rather than being
// called unknown, matching how the store words the same refusal.
func parseStarEntity(arg string) (model.MergeEntity, error) {
	kind := model.MergeEntity(arg)
	switch {
	case kind.Starrable():
		return kind, nil
	case kind.Valid():
		return "", waxerr.New(waxerr.CodeInvalid, "cli.entity",
			fmt.Sprintf("entity type %q carries no per-user state (want artist, release_group, album, or genre)", arg))
	default:
		return "", waxerr.New(waxerr.CodeInvalid, "cli.entity",
			fmt.Sprintf("unknown entity type %q (want artist, release_group, album, or genre)", arg))
	}
}

// parseEntityRating parses the rating argument of `entity rate`: a 0-100 integer to a
// pointer, or "clear" (an action keyword, matched case-insensitively) to nil for a clear.
// Anything else is a validation error.
func parseEntityRating(arg string) (*int, error) {
	if strings.EqualFold(arg, "clear") {
		return nil, nil
	}
	v, err := strconv.Atoi(arg)
	if err != nil || v < 0 || v > 100 {
		return nil, waxerr.New(waxerr.CodeInvalid, "cli.entity",
			fmt.Sprintf("rating %q must be an integer 0-100 or 'clear'", arg))
	}
	return &v, nil
}

func newEntityStarCmd(g *globals) *cobra.Command {
	var (
		user   string
		unstar bool
		asOf   string
	)
	cmd := &cobra.Command{
		Use:   "star <type> <pid>",
		Short: "Star (or unstar) a whole entity for a user",
		Long: "Stars an artist, release_group, album, or genre for a user, the entity-scoped twin " +
			"of an item star. --as-of records the star at a given time (unix ns or RFC3339) so a " +
			"replayed offline toggle or a migration import orders by recorded time rather than " +
			"server-now.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			kind, err := parseStarEntity(args[0])
			if err != nil {
				return err
			}
			asOfNS, err := parseAsOf(asOf)
			if err != nil {
				return err
			}
			m, _, err := g.openMutator(cmd)
			if err != nil {
				return err
			}
			defer m.Close()
			uPID, err := resolveUser(cmd, m, user)
			if err != nil {
				return err
			}
			pid := model.PID(args[1])
			changed, err := m.SetEntityStar(ctx(cmd), uPID, kind, pid, !unstar, asOfNS)
			if err != nil {
				return err
			}
			verb := "starred"
			if unstar {
				verb = "unstarred"
			}
			return reply(cmd, g, struct {
				Type    string    `json:"type"`
				PID     model.PID `json:"pid"`
				Starred bool      `json:"starred"`
				Changed bool      `json:"changed"`
			}{string(kind), pid, !unstar, changed}, fmt.Sprintf("%s %s %s\n", verb, kind, pid))
		},
	}
	f := cmd.Flags()
	f.StringVar(&user, "user", "", "user name (default user when omitted)")
	f.BoolVar(&unstar, "unstar", false, "remove the star instead of setting it")
	f.StringVar(&asOf, "as-of", "", "record the change at this time (unix ns or RFC3339); default is now")
	return cmd
}

func newEntityRateCmd(g *globals) *cobra.Command {
	var (
		user string
		asOf string
	)
	cmd := &cobra.Command{
		Use:   "rate <type> <pid> <0-100|clear>",
		Short: "Rate (or clear the rating on) a whole entity for a user",
		Long: "Rates an artist, release_group, album, or genre 0-100 for a user, or clears the " +
			"rating with `clear`. --as-of records the change at a given time (unix ns or RFC3339) " +
			"for recorded-time ordering, like `entity star`.",
		Args: cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			kind, err := parseStarEntity(args[0])
			if err != nil {
				return err
			}
			asOfNS, err := parseAsOf(asOf)
			if err != nil {
				return err
			}
			rating, err := parseEntityRating(args[2])
			if err != nil {
				return err
			}
			m, _, err := g.openMutator(cmd)
			if err != nil {
				return err
			}
			defer m.Close()
			uPID, err := resolveUser(cmd, m, user)
			if err != nil {
				return err
			}
			pid := model.PID(args[1])
			changed, err := m.SetEntityRating(ctx(cmd), uPID, kind, pid, rating, asOfNS)
			if err != nil {
				return err
			}
			text := fmt.Sprintf("cleared rating on %s %s\n", kind, pid)
			if rating != nil {
				text = fmt.Sprintf("rated %s %s %d/100\n", kind, pid, *rating)
			}
			return reply(cmd, g, struct {
				Type    string    `json:"type"`
				PID     model.PID `json:"pid"`
				Rating  *int      `json:"rating"`
				Changed bool      `json:"changed"`
			}{string(kind), pid, rating, changed}, text)
		},
	}
	f := cmd.Flags()
	f.StringVar(&user, "user", "", "user name (default user when omitted)")
	f.StringVar(&asOf, "as-of", "", "record the change at this time (unix ns or RFC3339); default is now")
	return cmd
}

func newEntityStateCmd(g *globals) *cobra.Command {
	var user string
	cmd := &cobra.Command{
		Use:   "state <type> <pid>",
		Short: "Show a user's star/rating state for an entity",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			kind, err := parseStarEntity(args[0])
			if err != nil {
				return err
			}
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()
			uPID, err := resolveUser(cmd, lib, user)
			if err != nil {
				return err
			}
			st, err := lib.EntityPlayState(ctx(cmd), uPID, kind, model.PID(args[1]))
			if err != nil {
				return err
			}
			if g.jsonOut {
				return printJSON(cmd, toEntityPlayStateView(st))
			}
			w := out(cmd)
			fmt.Fprintf(w, "entity:   %s %s\n", st.Kind, st.EntityPID)
			fmt.Fprintf(w, "starred:  %t\n", st.Starred)
			if st.HasRating {
				fmt.Fprintf(w, "rating:   %d/100\n", st.Rating)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&user, "user", "", "user name (default user when omitted)")
	return cmd
}

func newEntityStarsCmd(g *globals) *cobra.Command {
	return newEntityStateListCmd(g, "stars <type>", "List a user's starred entities of a type, most recent first",
		(*waxbin.Library).StarredEntities)
}

func newEntityRatingsCmd(g *globals) *cobra.Command {
	return newEntityStateListCmd(g, "ratings <type>",
		"List a user's rated entities of a type, highest rating first, then the most recently rated",
		(*waxbin.Library).RatedEntities)
}

// newEntityStateListCmd builds a command listing a user's entity states of one type
// through list.
func newEntityStateListCmd(g *globals, use, short string,
	list func(*waxbin.Library, context.Context, model.PID, model.MergeEntity) ([]model.EntityPlayState, error)) *cobra.Command {
	var user string
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kind, err := parseStarEntity(args[0])
			if err != nil {
				return err
			}
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()
			uPID, err := resolveUser(cmd, lib, user)
			if err != nil {
				return err
			}
			states, err := list(lib, ctx(cmd), uPID, kind)
			if err != nil {
				return err
			}
			if g.jsonOut {
				views := make([]entityPlayStateView, len(states))
				for i := range states {
					views[i] = toEntityPlayStateView(&states[i])
				}
				return printJSON(cmd, views)
			}
			printEntityStates(out(cmd), states)
			return nil
		},
	}
	cmd.Flags().StringVar(&user, "user", "", "user name (default user when omitted)")
	return cmd
}

// printEntityStates prints one line per entity: its type and pid, its rating, whether it
// is starred, and when its state last changed, a dash for what it lacks.
func printEntityStates(w io.Writer, states []model.EntityPlayState) {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	for _, st := range states {
		rating, starred, updated := "-", "-", "-"
		if st.HasRating {
			rating = fmt.Sprintf("%d/100", st.Rating)
		}
		if st.Starred {
			starred = "starred"
		}
		if st.UpdatedAt != 0 {
			updated = time.Unix(0, st.UpdatedAt).Format(time.RFC3339)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", st.Kind, st.EntityPID, rating, starred, updated)
	}
	_ = tw.Flush()
}

// entityPlayStateView is the JSON shape for a user's star/rating on an entity. The change
// stamps are unix-ns epochs encoded as decimal strings (",string"), the same contract as
// playStateView: the values exceed IEEE-754 double precision, so a bare number would be
// corrupted by a loose-JSON consumer. 0 (never changed) is omitted.
type entityPlayStateView struct {
	Kind             string `json:"kind"`
	EntityPID        string `json:"entityPid"`
	Rating           *int   `json:"rating,omitempty"`
	Starred          bool   `json:"starred"`
	StarredAt        int64  `json:"starredAt,string,omitempty"`
	RatingChangedAt  int64  `json:"ratingChangedAt,string,omitempty"`
	StarredChangedAt int64  `json:"starredChangedAt,string,omitempty"`
	UpdatedAt        int64  `json:"updatedAt,string,omitempty"`
}

func toEntityPlayStateView(st *model.EntityPlayState) entityPlayStateView {
	v := entityPlayStateView{
		Kind: string(st.Kind), EntityPID: string(st.EntityPID), Starred: st.Starred,
		StarredAt: st.StarredAt, RatingChangedAt: st.RatingChangedAt, StarredChangedAt: st.StarredChangedAt,
		UpdatedAt: st.UpdatedAt,
	}
	if st.HasRating {
		r := st.Rating
		v.Rating = &r
	}
	return v
}

// entityInfoView is the JSON shape for an entity summary.
type entityInfoView struct {
	Kind          string `json:"kind"`
	PID           string `json:"pid"`
	Name          string `json:"name"`
	SortKey       string `json:"sortKey"`
	MBID          string `json:"mbid,omitempty"`
	Type          string `json:"type,omitempty"`
	Year          int    `json:"year,omitempty"`
	OriginalDate  string `json:"originalDate,omitempty"`
	Barcode       string `json:"barcode,omitempty"`
	Label         string `json:"label,omitempty"`
	CatalogNumber string `json:"catalogNumber,omitempty"`
	Media         string `json:"media,omitempty"`
	Country       string `json:"country,omitempty"`
	// AlbumArtist and AlbumArtists are who an album is credited to (read.EntityInfo.AlbumArtist).
	AlbumArtist       string               `json:"albumArtist,omitempty"`
	AlbumArtists      []creditedArtistView `json:"albumArtists,omitempty"`
	ArtistPID         string               `json:"artistPid,omitempty"`
	ReleaseGroupPID   string               `json:"releaseGroupPid,omitempty"`
	ItemCount         int                  `json:"itemCount"`
	ReleaseGroupCount int                  `json:"releaseGroupCount,omitempty"`
	TotalDurationMS   int64                `json:"totalDurationMs"`
	LibraryPIDs       []string             `json:"libraryPids"`
	// PrimaryLibraryPIDs are the libraries among libraryPids holding a member's primary
	// file, the ones the members are placed in (read.EntityInfo.PrimaryLibraryPIDs).
	PrimaryLibraryPIDs []string `json:"primaryLibraryPids"`
	ArtHash            string   `json:"artHash,omitempty"`
}

func toEntityInfoView(info *read.EntityInfo) entityInfoView {
	// An empty list stays a list in JSON, as libraryPids always has.
	strs := func(pids []model.PID) []string {
		out := make([]string, len(pids))
		for i, p := range pids {
			out[i] = string(p)
		}
		return out
	}
	return entityInfoView{
		Kind: string(info.Kind), PID: string(info.PID), Name: info.Name, SortKey: info.SortKey,
		MBID: info.MBID, Type: info.Type, Year: info.Year, OriginalDate: info.OriginalDate,
		Barcode: info.Barcode, Label: info.Label, CatalogNumber: info.CatalogNumber,
		Media: info.Media, Country: info.Country,
		AlbumArtist: info.AlbumArtist, AlbumArtists: creditedArtistViews(info.AlbumArtists),
		ArtistPID: string(info.ArtistPID), ReleaseGroupPID: string(info.ReleaseGroupPID),
		ItemCount: info.ItemCount, ReleaseGroupCount: info.ReleaseGroupCount,
		TotalDurationMS: info.TotalDurationMS, LibraryPIDs: strs(info.LibraryPIDs),
		PrimaryLibraryPIDs: strs(info.PrimaryLibraryPIDs), ArtHash: info.ArtHash,
	}
}

// entityPageView is the JSON shape for one keyset-paginated entity window.
type entityPageView struct {
	Kind       string           `json:"kind"`
	Entities   []entityInfoView `json:"entities"`
	NextCursor string           `json:"nextCursor,omitempty"`
	HasMore    bool             `json:"hasMore"`
}

func toEntityPageView(p *read.EntityPage) entityPageView {
	entities := make([]entityInfoView, len(p.Entities))
	for i, e := range p.Entities {
		entities[i] = toEntityInfoView(e)
	}
	return entityPageView{
		Kind: string(p.Kind), Entities: entities, NextCursor: string(p.Next), HasMore: p.HasMore,
	}
}

// entityCurationView is the JSON shape for an entity_curation row.
type entityCurationView struct {
	Field        string `json:"field"`
	Source       string `json:"source"`
	Provider     string `json:"provider,omitempty"`
	Locked       bool   `json:"locked"`
	LockSource   string `json:"lockSource,omitempty"`
	LockProvider string `json:"lockProvider,omitempty"`
	Value        string `json:"value"`
}

func entityCurationViews(rows []model.EntityCuration) []entityCurationView {
	out := make([]entityCurationView, len(rows))
	for i, r := range rows {
		out[i] = entityCurationView{
			Field: r.Field, Source: string(r.Source), Provider: r.Provider, Locked: r.Locked,
			LockSource: string(r.LockSource), LockProvider: r.LockProvider, Value: r.Value,
		}
	}
	return out
}

// entityKindList renders the entity kinds a lookup accepts, for help text. It reads
// read.EntityKinds so a new kind reaches the help without a second edit, the same
// way facet and browse build their vocabulary lists.
func entityKindList() string {
	ks := read.EntityKinds()
	names := make([]string, len(ks))
	for i, k := range ks {
		names[i] = string(k)
	}
	return strings.Join(names, ", ")
}
