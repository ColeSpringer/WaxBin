package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/proxy"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

func newEditCmd(g *globals) *cobra.Command {
	var (
		sets      []string
		writeBack bool
		noLock    bool
		keepLock  bool
		force     model.Force
		// Batch selection + safety.
		qf         queryFlags
		rulePath   string
		batchPath  string
		user       string
		dryRun     bool
		assumeYes  bool
		skipLocked bool
		onAlbum    string
		offAlbum   bool
		artistIDs  []string
	)
	cmd := &cobra.Command{
		Use:   "edit [<pid> ...] --set field=value [--set field=value ...]",
		Short: "Edit item metadata fields (catalog-only by default)",
		Long: "Edit metadata fields on one or more track/book items. Each edit records user " +
			"provenance and, by default, locks the field so enrichment and organize leave it alone. " +
			"The edit is catalog-only unless --write-back also mirrors it into each file's on-disk " +
			"tags (every part of a book); a value an edit changes is listed in `diagnostics` as " +
			"tag_write_owed until a write-back lands it or a scan that re-reads the file finds it there, " +
			"and again once another program has written something else over a locked one.\n\n" +
			"Targets are either explicit item pids, or items selected with the shared query flags " +
			"(--artist, --genre, --year, ...) or a --rule document. A multi-item or selection edit " +
			"previews the count and needs --yes to apply (or --dry-run to just preview).\n\n" +
			"--batch applies a per-item edit map instead: a JSON array of {\"itemPid\": ..., " +
			"\"fields\": {...}} entries (\"-\" reads stdin), each item getting its own values, all " +
			"applied in one atomic catalog transaction. It excludes pids, --set, and the selection " +
			"flags, and honors the same preview gate. An entry can carry \"album\": {\"on\": \"<album pid>\"} or " +
			"{\"off\": true}, and \"artistIds\": {\"<name>\": \"<mbid>\"}, with its fields or in their place.\n\n" +
			"--on-album puts tracks on the album with that pid, whatever folder they lie in, with the fields set or alone. " +
			"They stay there when their files are read again, moved or organized, while the album keeps the title, year and artist " +
			"its own songs give it. With --write-back their files take the MusicBrainz ids that the album's own files name. " +
			"--off-album takes them off again, or off the release a MusicBrainz id ties them to, and files them by their names and " +
			"folder; with --write-back the album's ids come off their files, which without it put them back at a later scan. An album title that is neither the track's nor the " +
			"album's takes a track off too, unless the edit gives it to every track the album has left and one of them went by the album's. The album has to be in the track's library.\n\n" +
			"An edit of the album title renames the album in place, with its star, cover and MusicBrainz id, " +
			"when it names every track on it, those put there with --on-album or merged in too. Otherwise the tracks it names leave the album " +
			"to the rest, so a merged album retitled one track at a time ends as two; the album goes along with a track given the names " +
			"that the part merged into it has already. So it is with an album artist, an artist where no album artist is stated, and compilation, unless a " +
			"MusicBrainz id in their files ties the tracks to the album. --album selects by each track's own album title, so `--album One --set album=Uno` misses a track put " +
			"on One that kept another title: name the pids, or rename the album itself with `waxbin entity rename album`.\n\n" +
			"Track fields: title, title_sort, artist, album_artist, album, album_sort, composer, composer_sort, " +
			"comment, genre, year, date, track_no, track_total, disc_no, disc_total, bpm, isrc, mbid, compilation, explicit, media, " +
			"label, catalog_number, barcode, country, artist_sort, album_artist_sort. " +
			"label, catalog_number, barcode and country are the track's own word on its edition: while they differ from the " +
			"album's, an edit of the album leaves them and the track's file alone. An album has what most of its tracks say, so give " +
			"it one with `waxbin entity edit album`. A label or a catalog_number can hold several, with \";\" between them. " +
			"explicit takes yes, clean for the clean version of a song, or nothing to take either off; no takes off yes and leaves clean alone. " +
			"date is the release date, a year, a month or a day (2019, 2019-03 or 2019-03-08), and year its year: " +
			"setting the year that a date is in already leaves its day alone. " +
			"A track_no or disc_no edited past a total it does not name clears that total, unless the total is locked. " +
			"A title, artist, album_artist, album or composer edit drops the sort spelling beside it unless that spelling is locked or edited with it. " +
			"A track goes to the album an album edit names, off a MusicBrainz release its file is tagged with too. " +
			"With --write-back, that also clears the release's ids from the file. The MusicBrainz ids a file lists beside " +
			"its artist or album artist go with the people credited: what an edit to others takes off comes back once the " +
			"same people are credited again. --artist-id gives an artist the tracks credit once the edit is made their id, with the " +
			"fields or alone. The artist takes it where they have none or only one that was found, which is said otherwise, and with --write-back the tracks' " +
			"files list it, beside everybody else credited or not at all: no other file is written or owes it.\n" +
			"Book fields: title, title_sort, author, author_sort, narrator, series, subtitle, genre, year, date, " +
			"asin, isbn, publisher, edition, description, mbid. A title or author edit drops title_sort or author_sort " +
			"the same way.",
		RunE: func(cmd *cobra.Command, args []string) error {
			hasSelection := qf.title != "" || qf.artist != "" || qf.album != "" || qf.genre != "" ||
				qf.kind != "" || qf.source != "" || qf.year != 0 || rulePath != ""
			opts := waxbin.EditOptions{
				WriteBack: writeBack, Lock: lockChange(noLock, keepLock), Force: force, SkipLocked: skipLocked,
				Album: model.AlbumTarget{On: model.PID(onAlbum), Off: offAlbum},
			}
			var err error
			if opts.ArtistIDs, err = parseArtistIDs(artistIDs); err != nil {
				return err
			}

			if cmd.Flags().Changed("on-album") && strings.TrimSpace(onAlbum) == "" {
				return waxerr.New(waxerr.CodeInvalid, "edit", "--on-album names no album; --off-album takes a track off the one it is on")
			}

			if batchPath != "" {
				if len(args) > 0 || len(sets) > 0 || hasSelection || opts.Album.Named() || len(opts.ArtistIDs) > 0 {
					return waxerr.New(waxerr.CodeInvalid, "edit", "--batch is exclusive with pids, --set, --on-album, --off-album, --artist-id, and the selection flags")
				}
				return runMapBatchEdit(cmd, g, batchPath, opts, dryRun, assumeYes)
			}

			var edits map[string]string
			if len(sets) > 0 || !opts.Album.Named() && len(opts.ArtistIDs) == 0 {
				if edits, err = parseSetFlags(sets); err != nil {
					return err
				}
			}
			if len(args) > 0 && hasSelection {
				return waxerr.New(waxerr.CodeInvalid, "edit", "give explicit pids or selection filters, not both")
			}
			if len(args) == 0 && !hasSelection {
				return waxerr.New(waxerr.CodeInvalid, "edit", "specify item pids or a selection filter (--artist, --genre, --rule, ...)")
			}

			// Resolve the target pids first (explicit, or a selection query), so --dry-run
			// is honored for EVERY case, including a single explicit pid. Applying the edit
			// before checking --dry-run would silently mutate (and, with --write-back,
			// rewrite the file) despite the user asking only to preview.
			targets, err := resolveEditTargets(cmd, g, args, hasSelection, rulePath, qf, user)
			if err != nil {
				return err
			}
			if len(targets) == 0 {
				return previewSelection(cmd, g, nil, "no items matched; nothing to edit\n")
			}
			if dryRun {
				return previewSelection(cmd, g, targets, fmt.Sprintf("%d item(s) would be edited:\n", len(targets)))
			}

			// A single explicit pid keeps the original single-item behavior: it applies
			// immediately and reports provenance, with no preview gate.
			if len(args) == 1 {
				return runSingleEdit(cmd, g, targets[0], edits, opts)
			}
			// A multi-item or selection edit needs an explicit --yes to apply.
			if !assumeYes {
				return awaitYes(cmd, g, targets)
			}
			return runBatchEdit(cmd, g, targets, edits, opts)
		},
	}
	f := cmd.Flags()
	f.StringArrayVar(&sets, "set", nil, "field=value to set (repeatable)")
	f.BoolVar(&writeBack, "write-back", false, "also write the new values into each file's on-disk tags")
	f.BoolVar(&noLock, "no-lock", false, "unlock the edited fields (they default to locked)")
	f.BoolVar(&keepLock, "keep-lock", false, keepLockUsage("the edited fields"))
	cmd.MarkFlagsMutuallyExclusive("no-lock", "keep-lock")
	forceVar(cmd, &force, "override a locked field, or the locked credit that fills it")
	f.StringVar(&onAlbum, "on-album", "", "put the tracks on the album with this pid and hold them there")
	f.BoolVar(&offAlbum, "off-album", false, "take the tracks off the album they were put on, or an id ties them to")
	cmd.MarkFlagsMutuallyExclusive("on-album", "off-album")
	f.StringArrayVar(&artistIDs, "artist-id", nil, "NAME=MBID, a MusicBrainz id for an artist the edited tracks credit (repeatable)")
	// Selection flags (mirror the query command).
	f.StringVar(&qf.title, "title", "", "select items whose title matches (substring)")
	f.StringVar(&qf.artist, "artist", "", "select items whose artist matches (substring)")
	f.StringVar(&qf.album, "album", "", "select items whose album matches (substring)")
	f.StringVar(&qf.genre, "genre", "", "select items with this genre, others beside it or not, by name in any case or punctuation")
	f.StringVar(&qf.kind, "kind", "", "select items of this kind ("+kindList()+", exact)")
	f.StringVar(&qf.source, "source", "", "select items with this acquisition source (exact)")
	f.IntVar(&qf.year, "year", 0, "select items of this year (exact)")
	f.StringVar(&rulePath, "rule", "", "select items with a JSON rule document")
	f.StringVar(&batchPath, "batch", "", "apply a per-item edit map from a JSON file (\"-\" = stdin)")
	f.StringVar(&user, "user", "", "user pid for per-user selection fields; empty = default user")
	f.BoolVar(&dryRun, "dry-run", false, "preview the selected items without editing")
	f.BoolVar(&assumeYes, "yes", false, "apply a multi-item/selection edit without the preview gate")
	f.BoolVar(&skipLocked, "skip-locked", false, "skip locked items instead of failing the batch")
	return cmd
}

// parseArtistIDs reads the --artist-id flags. An id holds no "=", so a name may.
func parseArtistIDs(flags []string) (map[string]string, error) {
	if len(flags) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(flags))
	for _, f := range flags {
		i := strings.LastIndex(f, "=")
		if i < 1 || !model.IsMBID(strings.TrimSpace(f[i+1:])) {
			return nil, waxerr.New(waxerr.CodeInvalid, "edit", fmt.Sprintf("--artist-id %q is not NAME=MBID", f))
		}
		name := strings.TrimSpace(f[:i])
		if _, dup := out[name]; dup {
			return nil, waxerr.New(waxerr.CodeInvalid, "edit", fmt.Sprintf("--artist-id names %q twice", name))
		}
		out[name] = strings.TrimSpace(f[i+1:])
	}
	return out, nil
}

// runSingleEdit applies a one-item edit and reports its provenance, matching the
// original single-pid behavior.
func runSingleEdit(cmd *cobra.Command, g *globals, pid model.PID, edits map[string]string, opts waxbin.EditOptions) error {
	m, _, err := g.openMutator(cmd)
	if err != nil {
		return err
	}
	defer m.Close()

	if !opts.Album.Named() {
		if err := applyOneEdit(cmd, m, pid, edits, opts); err != nil {
			return err
		}
		return reportProvenance(cmd, g, m, pid)
	}
	one := []model.PID{pid}
	was, err := itemsNow(cmd, g, one)
	if err != nil {
		return err
	}
	if err := applyOneEdit(cmd, m, pid, edits, opts); err != nil {
		return err
	}
	return reportPlacedEdit(cmd, g, m, was[pid], opts)
}

// applyOneEdit edits one item and warns about what did not follow. One that gives artists ids goes as a batch
// of one, whose result says who did not take theirs.
func applyOneEdit(cmd *cobra.Command, m *mutator, pid model.PID, edits map[string]string, opts waxbin.EditOptions) error {
	if len(opts.ArtistIDs) == 0 {
		return surfaceWriteBack(cmd, m.EditFields(ctx(cmd), pid, edits, opts))
	}
	opts.SkipLocked = false // which is for a batch
	res, err := m.EditManyFields(ctx(cmd), []model.PID{pid}, edits, opts)
	if res != nil {
		warnKeptIDs(cmd, res.KeptIDs)
		if wb := res.WriteBackErrors[pid]; wb != nil && err == nil {
			err = wb
		}
	}
	return surfaceWriteBack(cmd, err)
}

// warnKeptIDs says which artists did not take the id an edit gave them, and why.
func warnKeptIDs(cmd *cobra.Command, kept []model.KeptArtistID) {
	for _, k := range kept {
		has := "has the id " + k.MBID
		if k.MBID == "" {
			has = "has no id"
		}
		why := map[model.ArtistIDKept]string{
			model.ArtistIDLocked: "the field is locked", model.ArtistIDEdited: "an edit gave it", model.ArtistIDInFiles: "their files state it",
			model.ArtistIDGiven: "this edit gave it first",
		}[k.Kept]
		fmt.Fprintf(errOut(cmd), "warning: %s (%s) %s in the catalog and did not take %s: %s\n", k.Name, k.ArtistPID, has, k.Given, why)
	}
}

// reportPlacedEdit says what an edit that has been applied did to the album of the item before. Where
// the item is now is read back, so a failure to is a warning, as for a batch (printBatchEditResult).
func reportPlacedEdit(cmd *cobra.Command, g *globals, m provenanceReader, before *model.ItemView, opts waxbin.EditOptions) error {
	pid := before.PID
	one := []model.PID{pid}
	var album *model.PID
	items, err := itemsNow(cmd, g, one)
	if err == nil {
		album = &items[pid].AlbumPID
		if opts.Album.Off {
			err = warnStripsOwed(cmd, g, one, opts.WriteBack)
		}
	}
	if err != nil {
		warnAlbumsUnread(cmd, err)
	}
	if now := items[pid]; !g.jsonOut {
		w := out(cmd)
		switch {
		case opts.Album.On != "":
			fmt.Fprintf(w, "put %s on album %s\n", pid, opts.Album.On)
		case now == nil:
		case now.AlbumPID == "":
			fmt.Fprintf(w, "%s is on no album\n", pid)
		case now.AlbumPID != before.AlbumPID:
			fmt.Fprintf(w, "%s is on album %s now, by its own names\n", pid, now.AlbumPID)
		case now.AlbumMBID != before.AlbumMBID || now.ReleaseGroupMBID != before.ReleaseGroupMBID:
			fmt.Fprintf(w, "%s took album %s off its release with it, as the only song of its own\n", pid, now.AlbumPID)
		default:
			fmt.Fprintf(w, "%s stays on album %s, where its own names or a merge have it\n", pid, now.AlbumPID)
		}
	}
	if err := reportProvenanceOn(cmd, g, m, pid, album); err != nil {
		return fmt.Errorf("the edit was applied, but its provenance could not be read: %w", err)
	}
	return nil
}

// warnAlbumsUnread says that an edit went through whose outcome for its items' albums could not be
// read.
func warnAlbumsUnread(cmd *cobra.Command, err error) {
	fmt.Fprintf(errOut(cmd), "warning: the edit was applied, but the albums the items are on could not be read: %v\n", err)
}

// itemsNow reads items as the catalog has them, by pid.
func itemsNow(cmd *cobra.Command, g *globals, pids []model.PID) (map[model.PID]*model.ItemView, error) {
	lib, _, err := g.openRead(cmd)
	if err != nil {
		return nil, err
	}
	defer lib.Close()
	views, err := lib.GetMany(ctx(cmd), pids)
	if err != nil {
		return nil, err
	}
	by := make(map[model.PID]*model.ItemView, len(views))
	for _, v := range views {
		by[v.PID] = v
	}
	for _, pid := range pids {
		if by[pid] == nil {
			by[pid] = &model.ItemView{PID: pid}
		}
	}
	return by, nil
}

// warnStripsOwed says which of the tracks taken off an album have files that name its release still,
// as a scan that reads them again goes by.
func warnStripsOwed(cmd *cobra.Command, g *globals, pids []model.PID, writeBack bool) error {
	lib, _, err := g.openRead(cmd)
	if err != nil {
		return err
	}
	defer lib.Close()
	owing, err := lib.ReleaseStripsOwed(ctx(cmd), pids)
	if err != nil {
		return err
	}
	for _, pid := range owing {
		if writeBack {
			fmt.Fprintf(errOut(cmd), "warning: the strip of %s did not land, so its file names the release still, and its "+
				"next retag, move, or content change links it there again\n", pid)
			continue
		}
		fmt.Fprintf(errOut(cmd), "warning: the file of %s names the release still, so its next retag, move, or content change "+
			"links it there again; repeat this with --off-album --write-back to strip it\n", pid)
	}
	return nil
}

// resolveEditTargets returns the pids to edit: the explicit args, or the items a
// selection query matches.
func resolveEditTargets(cmd *cobra.Command, g *globals, args []string, hasSelection bool, rulePath string, qf queryFlags, user string) ([]model.PID, error) {
	if !hasSelection {
		out := make([]model.PID, len(args))
		for i, a := range args {
			out[i] = model.PID(a)
		}
		return out, nil
	}
	q, err := buildQuery(cmd, rulePath, qf)
	if err != nil {
		return nil, err
	}
	lib, _, err := g.openRead(cmd)
	if err != nil {
		return nil, err
	}
	defer lib.Close()
	items, err := lib.Query(ctx(cmd), q, model.PID(user))
	if err != nil {
		return nil, err
	}
	pids := make([]model.PID, len(items))
	for i, v := range items {
		pids[i] = v.PID
	}
	return pids, nil
}

// runBatchEdit applies the atomic multi-item edit and prints a summary.
func runBatchEdit(cmd *cobra.Command, g *globals, targets []model.PID, edits map[string]string, opts waxbin.EditOptions) error {
	m, _, err := g.openMutator(cmd)
	if err != nil {
		return err
	}
	defer m.Close()

	placed := map[model.PID]model.AlbumTarget{}
	if opts.Album.Named() {
		for _, pid := range targets {
			placed[pid] = opts.Album
		}
	}
	res, err := m.EditManyFields(ctx(cmd), targets, edits, opts)
	// The catalog batch is atomic and, on a non-nil error, already committed (the error
	// is a post-commit write-back failure such as a canceled context). Surface which
	// items were edited before returning it, so the operator does not wrongly retry.
	// The result is nil only when the whole call failed (or over a proxy that cannot
	// convey a partial result).
	if res != nil {
		if perr := printBatchEditResult(cmd, g, res, placed, opts.WriteBack, err); err == nil {
			err = perr
		}
	}
	return err
}

// loadBatchEdits reads a per-item edit map: a JSON array of {"itemPid", "fields", "album", "artistIds"}
// entries, from a file or stdin ("-"). An entry names fields, an album, ids or several. The shape
// matches the proxy's edit_batch wire entries, so one document drives the CLI and an
// embedder's client alike.
// Beyond the document shape, the loader also rejects a repeated itemPid, since
// the engine refuses that unconditionally and a dry-run listing both entries as
// applicable would mislead. Everything needing the catalog (field validity per
// kind, whether the items exist) stays the engine's job, so a preview describes
// the batch, not a guaranteed outcome.
func loadBatchEdits(cmd *cobra.Command, path string) ([]model.ItemFieldEdit, error) {
	var data []byte
	var err error
	if path == "-" {
		data, err = io.ReadAll(cmd.InOrStdin())
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, waxerr.Wrapf(waxerr.CodeIO, "edit --batch", err, "reading %s", path)
	}
	var entries []proxy.ItemFieldsEdit
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, waxerr.Wrapf(waxerr.CodeInvalid, "edit --batch", err, "parse batch document")
	}
	if len(entries) == 0 {
		return nil, waxerr.New(waxerr.CodeInvalid, "edit --batch", "batch document has no entries")
	}
	out := make([]model.ItemFieldEdit, len(entries))
	seen := make(map[string]int, len(entries))
	for i, e := range entries {
		if e.ItemPID == "" {
			return nil, waxerr.New(waxerr.CodeInvalid, "edit --batch", fmt.Sprintf("batch entry %d has no itemPid", i))
		}
		if e.Album != nil && !e.Album.Target().Named() {
			return nil, waxerr.New(waxerr.CodeInvalid, "edit --batch", fmt.Sprintf("batch entry %d (%s) has an album that says neither on nor off", i, e.ItemPID))
		}
		if len(e.Fields) == 0 && e.Album == nil && len(e.ArtistIDs) == 0 {
			return nil, waxerr.New(waxerr.CodeInvalid, "edit --batch", fmt.Sprintf("batch entry %d (%s) has no fields", i, e.ItemPID))
		}
		if first, dup := seen[e.ItemPID]; dup {
			return nil, waxerr.New(waxerr.CodeInvalid, "edit --batch", fmt.Sprintf("batch entries %d and %d both name item %s; give each item one map", first, i, e.ItemPID))
		}
		seen[e.ItemPID] = i
		out[i] = model.ItemFieldEdit{ItemPID: model.PID(e.ItemPID), Fields: e.Fields, Album: e.Album.Target(), ArtistIDs: e.ArtistIDs}
	}
	return out, nil
}

// runMapBatchEdit loads a --batch document and applies it through the atomic
// per-item-map edit, honoring the same dry-run preview and --yes gate as a
// selection edit. The preview describes the document (the loader has already
// rejected a malformed one), not a promise the engine will accept every entry.
func runMapBatchEdit(cmd *cobra.Command, g *globals, batchPath string, opts waxbin.EditOptions, dryRun, assumeYes bool) error {
	edits, err := loadBatchEdits(cmd, batchPath)
	if err != nil {
		return err
	}
	if dryRun || !assumeYes {
		if g.jsonOut {
			if !dryRun {
				fmt.Fprintln(errOut(cmd), "re-run with --yes to apply (or --dry-run to preview)")
			}
			entries := make([]proxy.ItemFieldsEdit, len(edits))
			for i, e := range edits {
				entries[i] = proxy.ItemFieldsEdit{ItemPID: string(e.ItemPID), Fields: e.Fields, Album: proxy.NewAlbumTarget(e.Album), ArtistIDs: e.ArtistIDs}
			}
			return printJSON(cmd, struct {
				Entries []proxy.ItemFieldsEdit `json:"entries"`
				Applied bool                   `json:"applied"`
			}{Entries: entries})
		}
		if !dryRun {
			fmt.Fprintf(out(cmd), "%d item(s) in the batch; re-run with --yes to apply (or --dry-run to preview)\n", len(edits))
			return nil
		}
		fmt.Fprintf(out(cmd), "%d item(s) in the batch:\n", len(edits))
		for _, e := range edits {
			var does []string
			if len(e.Fields) > 0 {
				does = append(does, fmt.Sprintf("%d field(s)", len(e.Fields)))
			}
			if len(e.ArtistIDs) > 0 {
				does = append(does, fmt.Sprintf("%d artist id(s)", len(e.ArtistIDs)))
			}
			if e.Album.On != "" {
				does = append(does, "onto album "+string(e.Album.On))
			} else if e.Album.Off {
				does = append(does, "off its album")
			}
			fmt.Fprintf(out(cmd), "  %s (%s)\n", e.ItemPID, strings.Join(does, ", "))
		}
		return nil
	}

	m, _, err := g.openMutator(cmd)
	if err != nil {
		return err
	}
	defer m.Close()
	placed := map[model.PID]model.AlbumTarget{}
	for _, e := range edits {
		if e.Album.Named() {
			placed[e.ItemPID] = e.Album
		}
	}
	res, err := m.EditItemsFields(ctx(cmd), edits, opts)
	// Same contract as runBatchEdit: the catalog batch already committed when res is
	// non-nil beside an error, so report what was edited before returning it.
	if res != nil {
		if perr := printBatchEditResult(cmd, g, res, placed, opts.WriteBack, err); err == nil {
			err = perr
		}
	}
	return err
}

// printBatchEditResult reports an applied batch edit (as JSON under --json): the
// edited count, any skipped locked items, and the per-item write-back warnings. A
// failure after the catalog batch committed rides in the JSON as its error member. Warnings follow
// the result's Edited order rather than map order, so two runs of the same
// batch print identically. placed is what the batch did to the album of each item it says so for: the
// JSON names the one that is on now, and a file that still names the release it is off gets a warning.
// The batch has been applied by then, so a failure to read them is a warning too.
func printBatchEditResult(cmd *cobra.Command, g *globals, res *waxbin.BatchEditResult, placed map[model.PID]model.AlbumTarget, writeBack bool, failure error) error {
	if !g.jsonOut {
		w := out(cmd)
		fmt.Fprintf(w, "edited %d item(s)\n", len(res.Edited))
		if len(res.Skipped) > 0 {
			fmt.Fprintf(w, "skipped %d locked item(s)\n", len(res.Skipped))
			for _, pid := range res.Skipped {
				fmt.Fprintln(w, "  "+string(pid))
			}
		}
	}
	for _, pid := range res.Edited {
		wbErr, ok := res.WriteBackErrors[pid]
		if !ok {
			continue
		}
		for _, f := range wbErr.Failures {
			fmt.Fprintf(errOut(cmd), "warning: on-disk tag write-back skipped for %s (%s): %s\n", pid, f.Path, f.Reason)
		}
	}
	warnKeptIDs(cmd, res.KeptIDs)
	var put, off []model.PID
	for _, pid := range res.Edited {
		if t, ok := placed[pid]; ok {
			put = append(put, pid)
			if t.Off {
				off = append(off, pid)
			}
		}
	}
	if len(off) > 0 {
		if err := warnStripsOwed(cmd, g, off, writeBack); err != nil {
			warnAlbumsUnread(cmd, err)
			put = nil
		}
	}
	if !g.jsonOut {
		return nil
	}
	var albums map[model.PID]model.PID
	if len(put) > 0 {
		if items, err := itemsNow(cmd, g, put); err != nil {
			warnAlbumsUnread(cmd, err)
		} else {
			albums = make(map[model.PID]model.PID, len(put))
			for _, pid := range put {
				albums[pid] = items[pid].AlbumPID
			}
		}
	}
	return printJSON(cmd, struct {
		Edited  []model.PID             `json:"edited"`
		Skipped []model.PID             `json:"skipped"`
		Albums  map[model.PID]model.PID `json:"albums,omitempty"`
		KeptIDs []proxy.KeptArtistID    `json:"keptIds,omitempty"`
		Applied bool                    `json:"applied"`
		Error   string                  `json:"error,omitempty"`
	}{append([]model.PID{}, res.Edited...), append([]model.PID{}, res.Skipped...), albums, proxy.NewKeptArtistIDs(res.KeptIDs), true, errText(failure)})
}

// parseSetFlags parses repeated field=value flags into an edit map. It needs at least
// one, rejects an empty field name, and rejects a field given twice. A value may be
// empty, which clears the field, and may itself contain '='.
func parseSetFlags(sets []string) (map[string]string, error) {
	if len(sets) == 0 {
		return nil, waxerr.New(waxerr.CodeInvalid, "--set", "at least one --set field=value is required")
	}
	edits := make(map[string]string, len(sets))
	for _, s := range sets {
		field, value, ok := strings.Cut(s, "=")
		// Trim both sides so a space added for readability around the '=', as in
		// "title = My Song", stays out of the field name and the stored value.
		field = strings.TrimSpace(field)
		value = strings.TrimSpace(value)
		if !ok || field == "" {
			return nil, waxerr.New(waxerr.CodeInvalid, "--set", fmt.Sprintf("invalid --set %q: want field=value", s))
		}
		if _, dup := edits[field]; dup {
			return nil, waxerr.New(waxerr.CodeInvalid, "--set", fmt.Sprintf("field %q set more than once", field))
		}
		edits[field] = value
	}
	return edits, nil
}
