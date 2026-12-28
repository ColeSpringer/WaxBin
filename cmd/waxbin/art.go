package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/art"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

// artTypeList is the --type vocabulary both art commands accept (model.ArtEntity),
// named once so the resolve and set help texts cannot drift apart.
const artTypeList = "track|album|release_group|artist|genre|episode|podcast|playlist"

// artRungList renders the size ladder for the help text. --size is rounded into this
// vocabulary, so it is published the way the other vocabularies here are, off art.Rungs
// rather than a second copy that can drift from it.
func artRungList() string {
	rungs := art.Rungs()
	parts := make([]string, len(rungs))
	for i, r := range rungs {
		parts[i] = strconv.Itoa(r)
	}
	return strings.Join(parts, " ")
}

// parseArtEntity validates a --type value, naming the vocabulary in the refusal. The
// three art commands share it so the message cannot drift between them; it already had.
func parseArtEntity(op, entType string) (model.ArtEntity, error) {
	et := model.ArtEntity(entType)
	if !et.Valid() {
		return "", waxerr.New(waxerr.CodeInvalid, op,
			fmt.Sprintf("unknown --type %q; valid: %s", entType, artTypeList))
	}
	return et, nil
}

func newArtCmd(g *globals) *cobra.Command {
	var (
		entType string
		role    string
		size    int
		outPath string
	)
	cmd := &cobra.Command{
		Use:   "art PID",
		Short: "Resolve an entity's artwork",
		Long: "Resolves artwork for an entity. The front cover (the default --role) follows the " +
			"fallback chain (track -> album -> release_group -> artist -> genre) to the first level " +
			"that has one; any other role (back|disc|booklet|background) resolves at the entity's " +
			"own level only, as does every role on a playlist, which has no ancestry. With --size, " +
			"returns a thumbnail fitted to a square box, and converts a cover stored in a format " +
			"most clients cannot display even when it already fits. The size is rounded up to the " +
			"nearest of " + artRungList() + ", which is what holds a cover to a few cached " +
			"derivatives rather than one per width ever asked for; a size under the ladder is " +
			"served at 32 and one over it is served as asked. The picture can come back wider " +
			"than the size named, and the rung it was served at is reported. Writes " +
			"the image bytes to --out (or stdout); with --json, reports metadata instead, " +
			"including the chain level that answered, the member track an album's cover " +
			"was derived from, whether the picture stands in for a cover (`art " +
			"placeholder`), and where it came from (" + artSourceList +
			") with its provider and fetch URL.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			et, err := parseArtEntity("art", entType)
			if err != nil {
				return err
			}
			r, ok := model.ParseArtRole(role)
			if !ok {
				return waxerr.New(waxerr.CodeInvalid, "art",
					fmt.Sprintf("unknown --role %q; valid: front|back|disc|booklet|background", role))
			}

			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()

			pid := model.PID(args[0])
			// A sizeless --json reports metadata alone, so it reads through ArtProvenance
			// and never loads the picture. The payload is the same either way: a sizeless
			// resolve always returns the source unscaled, so thumbnail is a literal false
			// and the dimensions are the stored source's. With --size the resolve stays,
			// since only it knows a generated thumbnail's own format and size.
			if g.jsonOut && size <= 0 {
				prov, err := lib.ArtProvenance(ctx(cmd), model.EntityRef{Type: et, PID: pid}, r)
				if err != nil {
					return explainMissingArt(cmd, lib, et, pid, r, err)
				}
				return printArtJSON(cmd, lib, et, pid, r, artView(prov, false, 0))
			}
			blob, err := lib.ResolveArt(ctx(cmd), model.EntityRef{Type: et, PID: pid}, r, size)
			if err != nil {
				return explainMissingArt(cmd, lib, et, pid, r, err)
			}

			if g.jsonOut {
				return printArtJSON(cmd, lib, et, pid, r, artViewFromBlob(blob))
			}
			if outPath != "" {
				if err := os.WriteFile(outPath, blob.Bytes, 0o644); err != nil {
					return waxerr.Wrapf(waxerr.CodeIO, "art", err, "writing %s", outPath)
				}
				rounded := ""
				if blob.Box != size {
					rounded = fmt.Sprintf(", --size %d rounded to a %dpx box", size, blob.Box)
				}
				fmt.Fprintf(out(cmd), "wrote %d bytes (%s %dx%d%s) to %s\n",
					len(blob.Bytes), blob.Format, blob.Width, blob.Height, rounded, outPath)
				return nil
			}
			if _, err := cmd.OutOrStdout().Write(blob.Bytes); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, "art", err)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&entType, "type", "track", "entity type: "+artTypeList)
	f.StringVar(&role, "role", "front", "art role: front|back|disc|booklet|background")
	f.IntVar(&size, "size", 0, "max dimension in px, rounded up to a ladder rung; "+
		"also converts a format most clients cannot display (0 = stored image)")
	f.StringVar(&outPath, "out", "", "write image bytes to this file instead of stdout")
	cmd.AddCommand(newArtRolesCmd(g), newArtHashesCmd(g), newArtSetCmd(g), newArtLockCmd(g, true), newArtLockCmd(g, false),
		newArtPlaceholderCmd(g))
	return cmd
}

type artRoleView struct {
	Role         string `json:"role"`
	Format       string `json:"format,omitempty"`
	Width        int    `json:"width,omitempty"`
	Height       int    `json:"height,omitempty"`
	SourceHash   string `json:"sourceHash,omitempty"`
	Placeholder  bool   `json:"placeholder,omitempty"`
	Source       string `json:"source,omitempty"`
	Provider     string `json:"provider,omitempty"`
	SourceURL    string `json:"sourceUrl,omitempty"`
	Updated      int64  `json:"updatedAt,string"` // unix ns; a string, see playStateView
	Locked       bool   `json:"locked"`
	RoleLocked   bool   `json:"roleLocked"`
	LockSource   string `json:"lockSource,omitempty"`
	LockProvider string `json:"lockProvider,omitempty"`
}

// artRoleViews renders the slots for --json. Everything but the role, the timestamp,
// and the lock is omitted when empty, so the lock-with-no-artifact row arrives as a
// role that is locked and carries no image rather than one padded with zeroes.
func artRoleViews(roles []model.ArtRoleInfo) []artRoleView {
	out := make([]artRoleView, len(roles))
	for i, r := range roles {
		out[i] = artRoleView{
			Role: string(r.Role), Format: r.Format, Width: r.Width, Height: r.Height,
			SourceHash: r.SourceHash, Placeholder: r.Placeholder, Source: string(r.Source), Provider: r.Provider,
			SourceURL: r.SourceURL, Updated: r.UpdatedAt,
			Locked: r.Locked, RoleLocked: r.RoleLocked,
			LockSource: string(r.LockSource), LockProvider: r.LockProvider,
		}
	}
	return out
}

// artView renders the `art` command's JSON payload. Both reads produce it, so the shape
// cannot differ between a sizeless resolve and a sized one. box is the ladder rung the
// resolve answered at, which is what tells a caller why it got a picture wider than the
// --size it named and which other sizes would land on these same bytes; it is 0 for a
// sizeless read. A map view marshals an int64 as a bare number, so the timestamp is
// formatted to match the string-encoded ns every other view emits.
func artView(p *model.ArtProvenance, thumbnail bool, box int) map[string]any {
	return map[string]any{
		"format": p.Format, "width": p.Width, "height": p.Height,
		"bytes": p.Size, "sourceHash": p.SourceHash, "thumbnail": thumbnail, "box": box,
		"level": string(p.Level), "derived": p.Derived, "memberPid": string(p.MemberPID), "placeholder": p.Placeholder,
		"source": string(p.Source), "provider": p.Provider,
		"sourceUrl": p.SourceURL, "updatedAt": strconv.FormatInt(p.UpdatedAt, 10),
	}
}

// artViewFromBlob renders a sized resolve's payload. The blob describes the image being
// served, which for a thumbnail is the generated one, so its own format and size go in
// where the source's would. It exists so that mapping lives in one place: the fields it
// reads all hang off the same value, and a call site assembling them by hand turns an
// omitted one into a zero in the payload rather than a build failure.
func artViewFromBlob(b *model.ArtBlob) map[string]any {
	return artView(&model.ArtProvenance{
		Format: b.Format, Width: b.Width, Height: b.Height, Size: len(b.Bytes),
		SourceHash: b.SourceHash, Level: b.Level, Derived: b.Derived, MemberPID: b.MemberPID, Placeholder: b.Placeholder,
		Attribution: b.Attribution, UpdatedAt: b.UpdatedAt,
	}, b.Thumbnail, b.Box)
}

// printArtJSON adds the requested entity's own lock in the requested role to an art
// view and prints it. locked is that entity's lock, not the lock of whatever chain
// level answered: an album cover derived from a member track says nothing about the
// album's lock. A non-front role reads as locked under its own "art.<role>" lock or
// under the entity's whole front-cover lock, which is what `art roles` prints too.
func printArtJSON(cmd *cobra.Command, lib *waxbin.Library, et model.ArtEntity, pid model.PID,
	r model.ArtRole, view map[string]any) error {
	locked, err := lib.ArtLocked(ctx(cmd), et, pid, r)
	if err != nil {
		return err
	}
	view["locked"] = locked
	return printJSON(cmd, view)
}

// newArtRolesCmd lists what an entity holds in its own art slots. It is the only
// read that reports a front-cover lock for every entity type: `art` resolves bytes,
// so a lock with nothing attached reaches it as a not-found, and `provenance` and
// `entity show` cover items and album/artist/release_group alone. It is also the
// only way to see which auxiliary roles an entity carries without fetching each in
// turn.
func newArtRolesCmd(g *globals) *cobra.Command {
	var entType string
	cmd := &cobra.Command{
		Use:   "roles <pid>",
		Short: "List the artwork slots an entity holds",
		Long: "Lists the artwork an entity holds at its own level, with none of the album/" +
			"artist fallback `art` follows: each stored role with its format, size, and where " +
			"the picture came from, whether a track's or book's cover is a placeholder (`art " +
			"placeholder`), and whether that role is locked. A row with no image is a " +
			"lock with nothing attached, the state that refuses every later `art set` in that " +
			"role and holds the slot empty against enrichment; `art unlock` releases it. A " +
			"role reads as locked under its own lock or under the entity's whole front-cover " +
			"lock, which gates enrichment in every role.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			et, err := parseArtEntity("art roles", entType)
			if err != nil {
				return err
			}
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()

			pid := model.PID(args[0])
			roles, err := lib.ArtRoles(ctx(cmd), model.EntityRef{Type: et, PID: pid})
			if err != nil {
				return err
			}
			if g.jsonOut {
				return printJSON(cmd, struct {
					PID   model.PID     `json:"pid"`
					Type  string        `json:"type"`
					Roles []artRoleView `json:"roles"`
				}{pid, string(et), artRoleViews(roles)})
			}
			w := out(cmd)
			if len(roles) == 0 {
				fmt.Fprintf(w, "%s %s: no artwork of its own, unlocked\n", et, pid)
				return nil
			}
			for _, r := range roles {
				// An empty source hash is the lock-with-no-artifact row, which has no
				// format or dimensions to print and is the reason this command exists.
				desc := "(no image)"
				if r.SourceHash != "" {
					desc = fmt.Sprintf("%s %dx%d", r.Format, r.Width, r.Height)
				}
				if r.Placeholder {
					desc += " placeholder"
				}
				// Which pin is standing, since only the role's own one answers to
				// `art unlock --role`.
				lock := ""
				switch {
				case r.RoleLocked:
					lock = " [locked by " + attribution(r.LockSource, r.LockProvider, "") + "]"
				case r.Locked:
					lock = " [locked by the front cover's lock, " + attribution(r.LockSource, r.LockProvider, "") + "]"
				}
				fmt.Fprintf(w, "%-11s %s %s%s\n",
					r.Role, desc, attribution(r.Source, r.Provider, r.SourceURL), lock)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&entType, "type", "track", "entity type: "+artTypeList)
	return cmd
}

// artHashView is one entity's line of `art hashes`. An entity that resolves no cover
// keeps its line and carries nothing else; one that does carries every field of it,
// under the keys `art --json` uses.
type artHashView struct {
	PID model.PID `json:"pid"`
	*artFrontView
}

type artFrontView struct {
	SourceHash  string `json:"sourceHash"`
	Level       string `json:"level"`
	Derived     bool   `json:"derived"`
	Placeholder bool   `json:"placeholder"`
}

// newArtHashesCmd prints the hash of the front cover each entity resolves to, the
// version a host carries in a cover's URL, with the level that answered.
func newArtHashesCmd(g *globals) *cobra.Command {
	var entType string
	cmd := &cobra.Command{
		Use:   "hashes <pid>...",
		Short: "Print the hash of the front cover each entity resolves to",
		Long: "Prints, for each entity, the content hash of the front cover `art` would answer " +
			"with, following the same fallback chain and loading no picture, and the chain level " +
			"that answered. The hash changes exactly when the picture does, so it is what a host " +
			"puts in a cover's URL to cache the response for good, having checked the picture it " +
			"serves still carries that hash. Each line is the pid, the hash and the level, then " +
			"derived when an album's cover is borrowed from a member track and placeholder when " +
			"the picture stands in for a cover. The level and those two marks can change while " +
			"the hash stays, as when `art placeholder` marks the picture. An entity that resolves " +
			"no cover, or a pid that names none of the type, prints its pid and -.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			et, err := parseArtEntity("art hashes", entType)
			if err != nil {
				return err
			}
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()

			refs := make([]model.EntityRef, len(args))
			for i, a := range args {
				refs[i] = model.EntityRef{Type: et, PID: model.PID(a)}
			}
			fronts, err := lib.ArtFronts(ctx(cmd), refs)
			if err != nil {
				return err
			}
			views := make([]artHashView, len(refs))
			for i, ref := range refs {
				views[i].PID = ref.PID
				if f, ok := fronts[ref]; ok {
					views[i].artFrontView = &artFrontView{SourceHash: f.SourceHash, Level: string(f.Level),
						Derived: f.Derived, Placeholder: f.Placeholder}
				}
			}
			if g.jsonOut {
				return printJSON(cmd, struct {
					Type   string        `json:"type"`
					Hashes []artHashView `json:"hashes"`
				}{string(et), views})
			}
			w := out(cmd)
			for _, v := range views {
				if v.artFrontView == nil {
					fmt.Fprintf(w, "%s -\n", v.PID)
					continue
				}
				line := fmt.Sprintf("%s %s %s", v.PID, v.SourceHash, v.Level)
				if v.Derived {
					line += " derived"
				}
				if v.Placeholder {
					line += " placeholder"
				}
				fmt.Fprintln(w, line)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&entType, "type", "track", "entity type: "+artTypeList)
	return cmd
}

// explainMissingArt turns a bare not-found from ResolveArt into the diagnosis when the
// requested slot is locked with nothing attached. That state is invisible otherwise,
// and it holds the slot empty against every automatic fill, so the error names it and
// the way out. The lock it reads is the effective one, so an auxiliary slot held open by
// the entity's whole front-cover lock is diagnosed too. It does not claim the image was
// cleared: `lock <pid> art` on a coverless item reaches the same state without one. Any
// other failure passes straight through.
//
// The hint names every unlock the slot actually needs. Both pins can stand at once, and
// naming only the role's own would hand back a command that runs clean and leaves the
// slot exactly as shut as it was.
func explainMissingArt(cmd *cobra.Command, lib *waxbin.Library, et model.ArtEntity, pid model.PID, r model.ArtRole, err error) error {
	if !waxerr.Is(err, waxerr.CodeNotFound) {
		return err
	}
	locked, lockErr := lib.ArtLocked(ctx(cmd), et, pid, r)
	if lockErr != nil || !locked {
		return err
	}
	rolePin, wholePin := artPinsStanding(cmd, lib, et, pid, r)
	var hint string
	switch {
	case r == model.ArtRoleFront || !rolePin:
		hint = "(" + artUnlockCmd(et, pid, model.ArtRoleFront) + ")"
	case !wholePin:
		hint = "(" + artUnlockCmd(et, pid, r) + ")"
	default:
		// Both, so both have to go, and the order does not matter.
		hint = "(" + artUnlockCmd(et, pid, r) + ")\n(" + artUnlockCmd(et, pid, model.ArtRoleFront) + ")"
	}
	return waxerr.New(waxerr.CodeNotFound, "art", fmt.Sprintf(
		"no %s art for %s %s: the %s slot is locked with nothing attached\n%s",
		r, et, pid, r, hint))
}

// artUnlockCmd is the command that releases the lock one art role answers to: a role's own,
// or for the front cover the entity's whole art lock. The type is always spelled out, since
// it defaults to track.
func artUnlockCmd(et model.ArtEntity, pid model.PID, r model.ArtRole) string {
	cmd := fmt.Sprintf("waxbin art unlock %s --type %s", pid, et)
	if r != model.ArtRoleFront {
		cmd += " --role " + string(r)
	}
	return cmd
}

// artPinsStanding reports which pins hold one slot: the role's own "art.<role>" row, and
// the entity's whole "art" row. The second is read off the front entry, whose own pin IS
// that row (see model.ArtRoleInfo), and a standing whole pin always synthesizes a front
// entry even on an entity with no cover. A read that fails answers false for both, so the
// caller falls back to the whole-artwork unlock: that one lifts either pin and is never
// the wrong advice, only the broader one.
func artPinsStanding(cmd *cobra.Command, lib *waxbin.Library, et model.ArtEntity, pid model.PID, r model.ArtRole) (rolePin, wholePin bool) {
	roles, err := lib.ArtRoles(ctx(cmd), model.EntityRef{Type: et, PID: pid})
	if err != nil {
		return false, false
	}
	for _, got := range roles {
		if got.Role == r {
			rolePin = got.RoleLocked
		}
		if got.Role == model.ArtRoleFront {
			wholePin = got.RoleLocked
		}
	}
	return rolePin, wholePin
}

// newArtLockCmd builds `art lock` or `art unlock`, the lock-only mutation `art set`
// cannot express (that one always writes the image slot too).
func newArtLockCmd(g *globals, lock bool) *cobra.Command {
	var entType, role string
	var holder lockHolder
	verb, past := "lock", "locked"
	if !lock {
		verb, past = "unlock", "unlocked"
	}
	cmd := &cobra.Command{
		Use:   verb + " <pid>",
		Short: strings.ToUpper(verb[:1]) + verb[1:] + " an entity's artwork against automatic writers",
		Long: "Sets or clears an artwork lock on a track/book item, or on an album/artist/" +
			"release_group/genre/podcast/playlist entity (--type), without touching the image " +
			"itself. A locked cover survives a scan's re-derive, an enrichment pass, and a " +
			"podcast feed's next image change, and refuses `art set` without --force. Unlocking " +
			"is the way out of a slot cleared with `art set --clear`, which locks by default " +
			"and would otherwise leave every later set refused.\n\n" +
			"With no --role this is the front cover, whose lock is the entity's own and also " +
			"stops enrichment filling the auxiliary roles. --role back|disc|booklet|background " +
			"locks that one slot instead, leaving the front open to enrichment; `--role front` " +
			"is refused, since the front has no lock separate from the entity's. " +
			"On the default --type track this writes the same lock `waxbin " + verb + " <pid> art` " +
			"does (or `art.<role>` with --role), because an item's art lock has one home; the " +
			"overlap is deliberate.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			et, err := parseArtEntity("art "+verb, entType)
			if err != nil {
				return err
			}
			r, err := parseArtLockRole(verb, role)
			if err != nil {
				return err
			}
			opts, err := holder.options("art " + verb)
			if err != nil {
				return err
			}
			m, _, err := g.openMutator(cmd)
			if err != nil {
				return err
			}
			defer m.Close()

			pid := model.PID(args[0])
			change, err := m.SetArtLock(ctx(cmd), et, pid, r, lock, opts)
			if err != nil {
				return err
			}
			return reply(cmd, g, struct {
				Type        string    `json:"type"`
				PID         model.PID `json:"pid"`
				Role        string    `json:"role"`
				Locked      bool      `json:"locked"`
				Changed     bool      `json:"changed"`
				StillLocked bool      `json:"stillLocked"`
			}{string(et), pid, string(r), lock, change.Changed, change.StillLocked},
				artLockLine(change, lock, past, et, r, pid))
		},
	}
	cmd.Flags().StringVar(&entType, "type", "track", "entity type: "+artTypeList)
	cmd.Flags().StringVar(&role, "role", "", "auxiliary role to "+verb+" alone: back|disc|booklet|background (default the front cover)")
	if lock {
		holder.flags(cmd)
	}
	return cmd
}

// newArtPlaceholderCmd marks a picture as standing in for a cover, or unmarks it.
func newArtPlaceholderCmd(g *globals) *cobra.Command {
	var hash string
	var off bool
	cmd := &cobra.Command{
		Use:   "placeholder [<pid>]",
		Short: "Mark a track's or a book's cover as a stand-in",
		Long: "Marks a picture as a placeholder, such as a download's video thumbnail: it shows " +
			"while nothing better does, a real cover on the album, a sibling track or the release " +
			"group answers ahead of it, and the album stays open to a fetched cover. Names the " +
			"track or book whose own cover to mark, or the picture by --hash (its sourceHash). " +
			"The mark is the picture's, so every track or book showing the same bytes takes it; " +
			"an album's or a release group's own cover is never a placeholder. A file whose tags " +
			"hold the picture takes a cover file beside it instead, from the next scan. --off " +
			"unmarks it.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case len(args) == 1 && hash != "":
				return waxerr.New(waxerr.CodeInvalid, "art placeholder", "name a track or book pid or a --hash, not both")
			case len(args) == 0 && hash == "":
				return waxerr.New(waxerr.CodeInvalid, "art placeholder", "name the track or book pid whose cover to mark, or the picture by --hash")
			}
			var pid model.PID
			if len(args) == 1 {
				pid = model.PID(args[0])
				h, err := ownFrontHash(cmd, g, pid)
				if err != nil {
					return err
				}
				hash = h
			}
			m, _, err := g.openMutator(cmd)
			if err != nil {
				return err
			}
			defer m.Close()
			changed, err := m.SetArtPlaceholder(ctx(cmd), hash, !off)
			if err != nil {
				return err
			}
			line := "marked " + hash + " as a placeholder\n"
			switch {
			case off && changed:
				line = "unmarked " + hash + "\n"
			case off:
				line = hash + " was not marked\n"
			case !changed:
				line = hash + " was already marked\n"
			}
			return reply(cmd, g, struct {
				PID         model.PID `json:"pid,omitempty"`
				SourceHash  string    `json:"sourceHash"`
				Placeholder bool      `json:"placeholder"`
				Changed     bool      `json:"changed"`
			}{pid, hash, !off, changed}, line)
		},
	}
	cmd.Flags().StringVar(&hash, "hash", "", "the picture's sourceHash, in place of a pid")
	cmd.Flags().BoolVar(&off, "off", false, "unmark the picture")
	return cmd
}

// ownFrontHash reads the picture a track's or a book's own front holds, on a read-only
// open so a running server keeps the write lock.
func ownFrontHash(cmd *cobra.Command, g *globals, pid model.PID) (string, error) {
	lib, _, err := g.openRead(cmd)
	if err != nil {
		return "", err
	}
	defer lib.Close()
	roles, err := lib.ArtRoles(ctx(cmd), model.EntityRef{Type: model.ArtTrack, PID: pid})
	if err != nil {
		return "", err
	}
	for _, r := range roles {
		if r.Role == model.ArtRoleFront && r.SourceHash != "" {
			return r.SourceHash, nil
		}
	}
	return "", waxerr.New(waxerr.CodeNotFound, "art placeholder", "item "+string(pid)+" holds no cover of its own")
}

// artLockLine renders what `art lock`/`art unlock` did. The plain past-tense line was
// misleading in one reachable case: unlocking an auxiliary role that never had its own
// pin releases nothing, and the slot stays shut behind the entity's whole "art" pin,
// which is the one thing gating enrichment in every role. Reporting "unlocked" there
// sends someone off to wonder why the backfill still skips the slot.
//
// So an unlock says which of the three happened: it opened the slot, it changed nothing
// because the role's own pin was already clear, or it released that pin while the whole
// one still holds the slot. The last two name the command that would actually open it. A
// lock is unambiguous and keeps its line, with an already-locked slot saying so.
func artLockLine(change model.ArtLockChange, lock bool, past string, et model.ArtEntity, r model.ArtRole, pid model.PID) string {
	if lock {
		if !change.Changed {
			return fmt.Sprintf("%s %s art for %s was already locked\n", et, r, pid)
		}
		return fmt.Sprintf("%s %s %s art for %s\n", past, et, r, pid)
	}
	head := fmt.Sprintf("%s %s %s art for %s", past, et, r, pid)
	if !change.Changed {
		head = fmt.Sprintf("%s %s art for %s had no lock of its own", et, r, pid)
	}
	if !change.StillLocked {
		return head + "\n"
	}
	return head + "; the slot is still locked by the entity's whole art lock\n" +
		"(" + artUnlockCmd(et, pid, model.ArtRoleFront) + ")\n"
}

// parseArtLockRole parses the --role flag on `art lock`/`art unlock`, where verb is the
// command's own word. An empty flag is the front cover, whose lock is the entity's
// plain "art" field; an explicit "front" is refused rather than aliased, so nobody
// reads it as a lock the front holds separately from the entity.
func parseArtLockRole(verb, role string) (model.ArtRole, error) {
	op := "art " + verb
	if role == string(model.ArtRoleFront) {
		return "", waxerr.New(waxerr.CodeInvalid, op,
			"the front cover's lock is the entity's own: drop --role to "+verb+" it")
	}
	r, ok := model.ParseArtRole(role)
	if !ok {
		return "", waxerr.New(waxerr.CodeInvalid, op,
			fmt.Sprintf("unknown --role %q; valid: back|disc|booklet|background", role))
	}
	return r, nil
}

func newArtSetCmd(g *globals) *cobra.Command {
	var (
		entType   string
		role      string
		filePath  string
		clear     bool
		noLock    bool
		keepLock  bool
		force     bool
		writeBack bool
		source    string
		provider  string
		sourceURL string
		format    string
	)
	cmd := &cobra.Command{
		Use:   "set <pid> --file <image>",
		Short: "Set (or clear) an entity's artwork from an image file",
		Long: "Sets artwork for a track/book item, or for an album/artist/release_group/genre/" +
			"podcast/playlist entity (--type), in one role (--role; front is the default, and " +
			"back|disc|booklet|background hold a release's auxiliary images). The image bytes come " +
			"from --file; --clear removes only the named role. Every role locks by default so " +
			"a scan, an enrichment pass, or a feed sync does not replace what you set: the " +
			"front cover locks the entity's \"art\" field, which also stops enrichment filling " +
			"the auxiliary roles, and an auxiliary role locks its own \"art.<role>\" field, " +
			"leaving the front open. A lock outlives its image, so a cleared and locked slot " +
			"keeps refusing later sets in that role until `art unlock` releases it (--force " +
			"overrides one set without releasing it). " +
			"--write-back also embeds a front cover into the backing file(s): a track into its " +
			"file, a book into every part, an album across every member track's file. Only the " +
			"front cover has an embedded representation, so --write-back with another role is " +
			"refused. An entity with no file of its own (artist, release_group, genre, podcast, " +
			"episode, playlist) keeps its cover in the catalog, so --write-back does nothing there.\n\n" +
			"The cover is recorded as set by hand unless --source says otherwise, which is what a " +
			"program that fetched the image itself uses to record where it came from.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			et, err := parseArtEntity("art set", entType)
			if err != nil {
				return err
			}
			r, ok := model.ParseArtRole(role)
			if !ok {
				return waxerr.New(waxerr.CodeInvalid, "art set",
					fmt.Sprintf("unknown --role %q; valid: front|back|disc|booklet|background", role))
			}
			attr, err := parseAttribution("art set", source, provider, sourceURL,
				model.Attribution.ValidForArt, artSourceList)
			if err != nil {
				return err
			}
			var raw []byte
			if !clear {
				if filePath == "" {
					return waxerr.New(waxerr.CodeInvalid, "art set", "provide --file or --clear")
				}
				b, err := os.ReadFile(filePath)
				if err != nil {
					return waxerr.Wrapf(waxerr.CodeIO, "art set", err, "reading %s", filePath)
				}
				if len(b) == 0 {
					// Empty bytes are how the store spells a clear, so without this an
					// interrupted download reaching --file deletes the cover and, on the
					// front role, locks the slot against every later set.
					return waxerr.New(waxerr.CodeInvalid, "art set",
						filePath+" is empty; use --clear to remove this role's artwork")
				}
				raw = b
			}
			m, _, err := g.openMutator(cmd)
			if err != nil {
				return err
			}
			defer m.Close()

			pid := model.PID(args[0])
			opts := waxbin.ArtEditOptions{
				WriteBack: writeBack, Lock: lockChange(noLock, keepLock), Force: force,
				Source: attr.Source, Provider: attr.Provider, SourceURL: attr.SourceURL,
				Format: format,
			}
			if et == model.ArtTrack {
				err = m.SetItemArt(ctx(cmd), pid, r, raw, opts)
			} else {
				err = m.SetEntityArt(ctx(cmd), et, pid, r, raw, opts)
			}
			if err := surfaceWriteBack(cmd, err); err != nil {
				if waxerr.Is(err, waxerr.CodeLocked) {
					return withHint(err, "release it with `"+artUnlockCmd(et, pid, r)+"`, or override this one write with --force")
				}
				return err
			}
			view := struct {
				Type    string    `json:"type"`
				PID     model.PID `json:"pid"`
				Role    string    `json:"role"`
				Bytes   int       `json:"bytes"`
				Cleared bool      `json:"cleared"`
				Lock    string    `json:"lock"`
			}{string(et), pid, string(r), len(raw), clear, "locked"}
			switch {
			case keepLock:
				view.Lock = "unchanged"
			case noLock:
				view.Lock = "unlocked"
			}
			if !clear {
				return reply(cmd, g, view, fmt.Sprintf("set %s %s art for %s (%d bytes)\n", et, r, pid, len(raw)))
			}
			// Naming the lock is the point: a cleared slot is locked by default, which is
			// what refuses every later set in that role and holds it empty against
			// enrichment, and nothing else reports it.
			lockNote := " (locked)"
			switch {
			case keepLock:
				lockNote = " (lock unchanged)"
			case noLock:
				lockNote = " (unlocked)"
			}
			return reply(cmd, g, view, fmt.Sprintf("cleared %s %s art for %s%s\n", et, r, pid, lockNote))
		},
	}
	f := cmd.Flags()
	f.StringVar(&entType, "type", "track", "entity type: "+artTypeList)
	f.StringVar(&role, "role", "front", "art role: front|back|disc|booklet|background")
	f.StringVar(&filePath, "file", "", "image file to set as this role's artwork")
	f.BoolVar(&clear, "clear", false, "remove this role's artwork instead of setting it")
	f.BoolVar(&noLock, "no-lock", false,
		"unlock this role's art field (a set defaults to locked; an unlocked slot may be replaced by a scan, an enrichment pass, or the next feed sync)")
	f.BoolVar(&keepLock, "keep-lock", false, keepLockUsage("this role's art field"))
	cmd.MarkFlagsMutuallyExclusive("no-lock", "keep-lock")
	f.BoolVar(&force, "force", false, "override this role's art lock for this one write")
	f.BoolVar(&writeBack, "write-back", false, "also embed a front cover into the backing file(s) on disk")
	f.StringVar(&source, "source", "", "where the image came from: "+artSourceList+" (default user)")
	f.StringVar(&provider, "provider", "", "service that supplied the image, with --source enrichment")
	f.StringVar(&sourceURL, "source-url", "", "URL the image was fetched from")
	f.StringVar(&format, "format", "",
		"image format for bytes no decoder here recognizes: a token (jxl) or an image media type (image/jxl); ignored when the bytes name themselves")
	return cmd
}
