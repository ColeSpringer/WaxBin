package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"slices"
	"strings"
	"time"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// EnsurePodcastLibrary finds or creates the internal library for downloaded
// episodes at dir and returns it. ModePodcast keeps it out of scan/organize while
// still letting episode files satisfy the file/library foreign key and reuse
// path/trash code. A dir that is another library's root, or nests with one either way,
// is CodeConflict: a scan of that root would read the downloads as tracks. Finding the
// library takes no write, so a read-write open that already has it pays one read.
func (s *Store) EnsurePodcastLibrary(ctx context.Context, dir string) (*model.Library, error) {
	const op = "store.EnsurePodcastLibrary"
	if lib, err := podcastLibraryAt(ctx, s.rdb(), dir, op); err != nil || lib != nil {
		return lib, err
	}
	var out *model.Library
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		lib, err := podcastLibraryAt(ctx, tx, dir, op)
		if err != nil || lib != nil {
			out = lib
			return err
		}
		pid := model.NewPID()
		root := []byte(dir)
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO library(pid, root, display_root, mode, profile, created_at) VALUES (?,?,?,?,?,?)",
			string(pid), root, dir, string(model.ModePodcast), "waxbin-native", nowNS()); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if out, err = libraryByRootTx(ctx, tx, root); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return appendChange(ctx, tx, "library", pid, model.OpCreate)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// podcastLibraryAt returns the podcast library at dir, nil when there is none yet, and
// CodeConflict when dir is another library's root or nests with one. The root lookup
// folds case where the platform's path rule does, so a podcast dir that only re-spells
// a music root finds it.
func podcastLibraryAt(ctx context.Context, q queryer, dir, op string) (*model.Library, error) {
	existing, err := libraryByRootDB(ctx, q, []byte(dir))
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if existing != nil {
		if existing.Mode != model.ModePodcast {
			return nil, waxerr.New(waxerr.CodeConflict, op,
				"podcast dir "+dir+" is already a "+string(existing.Mode)+" library root")
		}
		return existing, nil
	}
	libs, err := librariesDB(ctx, q)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	for _, lib := range libs {
		if lib.Mode != model.ModePodcast && pathx.Overlap(string(lib.Root), dir) {
			return nil, waxerr.New(waxerr.CodeConflict, op, "podcast dir "+dir+" overlaps library root "+lib.DisplayRoot)
		}
	}
	return nil, nil
}

// UpsertFeed persists a parsed feed atomically: the podcast row is created or
// updated by identity key, the feed image is ingested onto it, and every feed
// episode is upserted by its per-podcast key. It does not delete episodes missing
// from a later feed, and it does not move a downloaded episode back to remote.
//
// The validators (ETag, LastModified) and FetchedAtNS land in that same transaction,
// so a provider that gets the validators back on the next sync can take them as proof
// that the episodes committed; a failure leaves the previous ones in place. Nothing
// but a feed write moves the validators (source.Provider.Enumerate states the
// promise); the fetch time also moves when a sync is answered NotModified
// (MarkPodcastsFetched).
func (s *Store) UpsertFeed(ctx context.Context, in model.UpsertFeedInput) (*model.UpsertFeedResult, error) {
	const op = "store.UpsertFeed"
	if in.IdentityKey == "" {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "feed has no identity (no guid or url)")
	}
	if l := in.Login; l != nil && l.User == "" && l.Pass != "" {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "a feed login needs a user name")
	}
	res := &model.UpsertFeedResult{}
	image, err := s.examineArt(ctx, in.Image)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	err = s.writeTx(ctx, func(tx *sql.Tx) error {
		now := nowNS()
		up, err := upsertPodcast(ctx, tx, in, now, true)
		if err != nil {
			return err
		}
		res.PodcastPID, res.Created = up.pid, up.created
		// A new show's key is known only now, so its password is sealed in here, as
		// ReSealSecrets seals inside its transaction.
		if in.Login != nil {
			stored, err := s.storedLogin(op, up.pid, *in.Login)
			if err != nil {
				return err
			}
			if err := writeLoginTx(ctx, tx, up.pid, in.Login.User, stored); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}

		// Ingest the feed image onto the podcast entity (idempotent on hash), unless the
		// user chose this show's cover: the feed re-points on every image-URL change.
		coverChanged, err := attachEntityArtUnlessLockedTx(ctx, tx, model.ArtPodcast, up.id, image)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		// Channel-level person credits: one read-compare per feed per sync, silent
		// when the parsed set matches the stored rows. A newly created show has
		// none to compare, so it inserts directly (the create delta fires anyway).
		personsChanged := false
		if up.created {
			if err := insertPodcastPersonsTx(ctx, tx, up.id, 0, in.Feed.Persons); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		} else {
			personsChanged, err = syncPodcastPersonsTx(ctx, tx, up.id, 0, in.Feed.Persons)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}

		// An unchanged episode is skipped entirely to avoid write churn on a large feed
		// re-sync. A retitled show then reindexes the episodes the loop left alone, the
		// ones the feed no longer lists included, and counts them as updated.
		podKey := up.key
		written := map[string]bool{}
		for i := range in.Feed.Episodes {
			fe := in.Feed.Episodes[i]
			key := identity.EpisodeKey(podKey, fe.GUID, fe.EnclosureURL, fe.Title)
			if key == "" {
				continue // nothing to key on: skip rather than collapse untitled items
			}
			added, changed, err := upsertEpisode(ctx, tx, up.id, in.Feed.Title, key, fe, false, false, now)
			if err != nil {
				return err
			}
			switch {
			case added:
				res.EpisodesAdded++
			case changed:
				res.EpisodesUpdated++
			}
			written[key] = written[key] || changed
		}
		if up.titleChanged {
			n, err := retitleEpisodesTx(ctx, tx, up.id, written)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			res.EpisodesUpdated += n
		}

		// The show delta fires only when the show or its content actually changed;
		// a sync that just refreshed the validators/fetch time stays silent (the
		// silent-no-op convention, matching UpsertEpisode's gate). A cover counts: one
		// that downloads on a later sync than its URL arrived on changes nothing else.
		if up.created || up.metaChanged || coverChanged || personsChanged || in.Login != nil || res.EpisodesAdded > 0 || res.EpisodesUpdated > 0 {
			return appendChange(ctx, tx, "podcast", up.pid, opFor(up.created))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// MarkPodcastsFetched records syncs the source answered NotModified, all in one
// transaction. Only last_fetched_at moves, and never backwards: the validators stay,
// and no delta is emitted, since nothing a consumer sees changed. A pid with no row
// (a show removed while its sync ran) is skipped.
func (s *Store) MarkPodcastsFetched(ctx context.Context, pids []model.PID, atNS int64) error {
	if len(pids) == 0 {
		return nil
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		for _, pid := range pids {
			if _, err := tx.ExecContext(ctx,
				"UPDATE podcast SET last_fetched_at = MAX(COALESCE(last_fetched_at, 0), ?) WHERE pid = ?",
				atNS, string(pid)); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, "store.MarkPodcastsFetched", err)
			}
		}
		return nil
	})
}

// MovePodcastFeed moves a show to another feed address, as a sync answered NotModified
// through permanent redirects learns, keeping the stored address when another show holds
// the new one, as a feed write by pid does. It emits a delta when the show moved.
func (s *Store) MovePodcastFeed(ctx context.Context, pid model.PID, feedURL string) error {
	const op = "store.MovePodcastFeed"
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, `UPDATE podcast SET feed_url = ?, updated_at = ? WHERE pid = ? AND feed_url <> ?
			AND NOT EXISTS (SELECT 1 FROM podcast o WHERE o.feed_url = ? AND o.pid <> ?)`,
			feedURL, nowNS(), string(pid), feedURL, feedURL, string(pid))
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return nil
		}
		return appendChange(ctx, tx, "podcast", pid, model.OpUpdate)
	})
}

// AttachPodcastCover makes img a show's cover outside a feed write, reporting whether the
// cover changed, which emits the show's delta. A cover the user locked is CodeLocked.
func (s *Store) AttachPodcastCover(ctx context.Context, pid model.PID, img *model.ArtImage) (bool, error) {
	const op = "store.AttachPodcastCover"
	pic, err := s.examineArt(ctx, img)
	if err != nil {
		return false, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	changed := false
	err = s.writeTx(ctx, func(tx *sql.Tx) error {
		id, err := idByPIDTx(ctx, tx, "podcast", pid, op)
		if err != nil {
			return err
		}
		locked, err := artFillBlockedTx(ctx, tx, model.ArtPodcast, id, model.ArtRoleFront)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if locked {
			return waxerr.New(waxerr.CodeLocked, op, "the show's cover is locked: "+string(pid))
		}
		if changed, err = attachEntityArtTxChanged(ctx, tx, string(model.ArtPodcast), id, pic); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if !changed {
			return nil
		}
		return appendChange(ctx, tx, "podcast", pid, model.OpUpdate)
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// PodcastCoverWait reads why a show's syncs leave its feed's image alone, nil when they do
// not.
func (s *Store) PodcastCoverWait(ctx context.Context, pid model.PID) (*model.CoverWait, error) {
	const op = "store.PodcastCoverWait"
	var w model.CoverWait
	err := s.rdb().QueryRowContext(ctx, `SELECT w.url, w.asked_at, w.wait_ns, w.held FROM podcast_cover_wait w
		JOIN podcast p ON p.id = w.podcast_id WHERE p.pid = ?`, string(pid)).Scan(&w.URL, &w.AskedAtNS, &w.WaitNS, &w.Held)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return &w, nil
}

// SetPodcastCoverWait records why a show's syncs leave its feed's image alone, or with nil
// that they need not. Nothing a consumer sees changed, so it emits no delta, and a show gone
// since is no error.
func (s *Store) SetPodcastCoverWait(ctx context.Context, pid model.PID, w *model.CoverWait) error {
	const op = "store.SetPodcastCoverWait"
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		if w == nil {
			_, err := tx.ExecContext(ctx, "DELETE FROM podcast_cover_wait WHERE podcast_id = (SELECT id FROM podcast WHERE pid = ?)", string(pid))
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO podcast_cover_wait(podcast_id, url, asked_at, wait_ns, held)
			SELECT id, ?, ?, ?, ? FROM podcast WHERE pid = ?`, w.URL, w.AskedAtNS, w.WaitNS, w.Held, string(pid))
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	})
}

// UpsertShow creates or updates a show without enumerating a feed: a manual show, or
// a provider-backed channel added before its first enumeration. Episodes are added
// separately via UpsertEpisode. It returns the show pid and whether it was created.
// An existing show keeps what the input does not carry: the feed-only fields, the
// validators and fetch time (this is not a sync), and its source type when the input
// leaves it empty.
func (s *Store) UpsertShow(ctx context.Context, in model.UpsertShowInput) (model.PID, bool, error) {
	const op = "store.UpsertShow"
	if in.IdentityKey == "" {
		return "", false, waxerr.New(waxerr.CodeInvalid, op, "show has no identity key")
	}
	if in.SourceType != "" && !in.SourceType.ValidShowSource() {
		return "", false, waxerr.New(waxerr.CodeInvalid, op, "invalid show source type: "+string(in.SourceType))
	}
	var pid model.PID
	var created bool
	image, err := s.examineArt(ctx, in.Image)
	if err != nil {
		return "", false, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	err = s.writeTx(ctx, func(tx *sql.Tx) error {
		now := nowNS()
		fi := model.UpsertFeedInput{
			FeedURL: in.FeedURL, IdentityKey: in.IdentityKey, SourceType: in.SourceType,
			Feed: model.Feed{
				Title: in.Title, Author: in.Author, Description: in.Description,
				Link: in.Link, ImageURL: in.ImageURL,
			},
		}
		up, err := upsertPodcast(ctx, tx, fi, now, false)
		if err != nil {
			return err
		}
		pid, created = up.pid, up.created
		if up.titleChanged {
			if _, err := retitleEpisodesTx(ctx, tx, up.id, nil); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		coverChanged, err := attachEntityArtUnlessLockedTx(ctx, tx, model.ArtPodcast, up.id, image)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// Same gate as UpsertFeed: an identical re-upsert stays silent.
		if up.created || up.metaChanged || coverChanged {
			return appendChange(ctx, tx, "podcast", up.pid, opFor(up.created))
		}
		return nil
	})
	return pid, created, err
}

// UpsertEpisode adds or updates a single episode under an existing show, bypassing a
// feed sync. Pinned keeps the episode out of retention pruning. The episode is keyed
// within its show with the same rule used for feed episodes, so a later feed sync of
// the same show updates it rather than forking it.
func (s *Store) UpsertEpisode(ctx context.Context, in model.UpsertEpisodeInput) (*model.UpsertEpisodeResult, error) {
	const op = "store.UpsertEpisode"
	res := &model.UpsertEpisodeResult{}
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		var podcastID int64
		var podKey, podTitle string
		err := tx.QueryRowContext(ctx,
			"SELECT id, identity_key, title FROM podcast WHERE pid = ?", string(in.PodcastPID)).
			Scan(&podcastID, &podKey, &podTitle)
		if errors.Is(err, sql.ErrNoRows) {
			return waxerr.New(waxerr.CodeNotFound, op, "no such podcast: "+string(in.PodcastPID))
		}
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		key := identity.EpisodeKey(podKey, in.Episode.GUID, in.Episode.EnclosureURL, in.Episode.Title)
		if key == "" {
			return waxerr.New(waxerr.CodeInvalid, op, "episode has no usable identity (guid, enclosure, or title)")
		}
		now := nowNS()
		added, changed, err := upsertEpisode(ctx, tx, podcastID, podTitle, key, in.Episode, in.Pinned, true, now)
		if err != nil {
			return err
		}
		res.Created = added
		// Resolve the (possibly pre-existing) episode pid to return it.
		if err := tx.QueryRowContext(ctx,
			"SELECT pid FROM playable_item WHERE kind='episode' AND identity_key=?", key).
			Scan(&res.EpisodePID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// Emit the show delta only when the episode actually changed, so a no-op re-upsert
		// stays change_log-silent (the episode's own item delta is emitted by upsertEpisode).
		if added || changed {
			return appendChange(ctx, tx, "podcast", in.PodcastPID, model.OpUpdate)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// podcastUpsert reports what upsertPodcast did to the show row.
type podcastUpsert struct {
	id      int64
	pid     model.PID
	key     string // the identity key the row holds, which its episodes are keyed under
	created bool
	// metaChanged reports that a consumer-visible field moved (title, author,
	// description, funding, medium, ...), as opposed to the fetch bookkeeping
	// (etag/last_modified/last_fetched_at) a sync's row rewrite always refreshes. The
	// podcast delta is gated on it, so a sync that only re-stamped the validators
	// stays change_log-silent. titleChanged is the title alone, which every episode's
	// search row and item view carry (retitleEpisodesTx).
	metaChanged, titleChanged bool
}

// retitleEpisodesTx reindexes every episode of a retitled show and emits an update for
// each, but for the ones written names by key, which the same transaction already wrote
// under the new title. A feed need not list every episode the catalog holds, so the
// rest are read from the catalog. It returns how many it updated.
func retitleEpisodesTx(ctx context.Context, tx *sql.Tx, podcastID int64, written map[string]bool) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT pi.id, pi.pid, pi.identity_key FROM episode ep
		JOIN playable_item pi ON pi.id = ep.item_id WHERE ep.podcast_id = ?`, podcastID)
	if err != nil {
		return 0, err
	}
	type episodeRef struct {
		id  int64
		pid model.PID
	}
	var eps []episodeRef
	for rows.Next() {
		var e episodeRef
		var key string
		if err := rows.Scan(&e.id, &e.pid, &key); err != nil {
			rows.Close()
			return 0, err
		}
		if !written[key] {
			eps = append(eps, e)
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, e := range eps {
		if err := rebuildItemSearchFTSTx(ctx, tx, e.id, string(model.KindEpisode)); err != nil {
			return 0, err
		}
		if err := appendChange(ctx, tx, "item", e.pid, model.OpUpdate); err != nil {
			return 0, err
		}
	}
	return len(eps), nil
}

// upsertPodcast inserts or updates a podcast row by identity_key, preserving its
// pid/created_at. A sync's UPDATE rewrites the whole row unconditionally (the fetch
// bookkeeping columns legitimately change every sync); metaChanged reports whether
// anything a consumer sees actually moved. synced is false for UpsertShow, whose
// UPDATE touches only the columns its input carries.
func upsertPodcast(ctx context.Context, tx *sql.Tx, in model.UpsertFeedInput, now int64, synced bool) (podcastUpsert, error) {
	const op = "store.UpsertFeed"
	f := in.Feed
	st := in.SourceType
	if st == "" {
		st = model.SourceRSS // older or unspecified feeds are rss subscriptions
	}
	// The meaningful (consumer-visible) columns, read for the change compare. Kept
	// in lockstep with the UPDATE below.
	const metaCols = `title, author, description, link, language, category, explicit,
		funding_url, funding_message, medium, image_url, guid, identity_key, feed_url, source_type`
	var id int64
	var pid, oldKey string
	var old struct {
		title, author, description, link, language, category string
		fundingURL, fundingMessage, medium, imageURL, guid   string
		feedURL, sourceType                                  string
		explicit                                             int64
	}
	scanOld := func(sc rowScanner) error {
		return sc.Scan(&id, &pid, &old.title, &old.author, &old.description, &old.link,
			&old.language, &old.category, &old.explicit, &old.fundingURL, &old.fundingMessage,
			&old.medium, &old.imageURL, &old.guid, &oldKey, &old.feedURL, &old.sourceType)
	}
	row := tx.QueryRowContext(ctx, "SELECT id, pid, "+metaCols+" FROM podcast p"+feedRowWhere,
		in.FeedURL, in.IdentityKey, in.FeedURL)
	if in.PodcastPID != "" {
		row = tx.QueryRowContext(ctx, "SELECT id, pid, "+metaCols+" FROM podcast p WHERE p.pid = ?", string(in.PodcastPID))
	}
	err := scanOld(row)
	switch {
	case err == nil:
		// The key flips when a feed that was subscribed without a <podcast:guid> later
		// publishes one (feed:URL -> pguid:...), and the row adopts the new key unless
		// another row holds it already: the same show subscribed under a second URL before
		// it carried the guid, which keeps a row and a key of its own.
		key := in.IdentityKey
		if oldKey != key {
			var taken bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM podcast WHERE identity_key = ? AND id <> ?)",
				key, id).Scan(&taken); err != nil {
				return podcastUpsert{}, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if taken {
				key = oldKey
			}
		}
		// When the show's identity key changes, re-key its existing episodes to the new
		// show prefix in the same tx. Otherwise the feed loop that follows keys every
		// episode under the NEW ep: prefix, finds no match, and re-inserts the whole
		// catalog as duplicates (orphaning the downloaded rows).
		if oldKey != key {
			if err := rekeyEpisodes(ctx, tx, id, oldKey, key); err != nil {
				return podcastUpsert{}, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// A show written by pid moves to the address it was given unless another show
		// holds that address, which keeps it.
		feedURL := in.FeedURL
		if feedURL != old.feedURL {
			var held bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM podcast WHERE feed_url = ? AND id <> ?)",
				feedURL, id).Scan(&held); err != nil {
				return podcastUpsert{}, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if held {
				feedURL = old.feedURL
			}
		}
		metaChanged := old.title != f.Title || old.author != f.Author || old.description != f.Description ||
			old.link != f.Link || old.imageURL != f.ImageURL || oldKey != key || old.feedURL != feedURL
		if synced {
			// The fetch time never steps back, so two syncs landing out of order keep the
			// later one.
			if _, err := tx.ExecContext(ctx, `UPDATE podcast SET
				identity_key=?, feed_url=?, title=?, sort_key=?, title_joined_key=?, author=?, description=?, link=?, language=?,
				category=?, explicit=?, funding_url=?, funding_message=?, medium=?, image_url=?, guid=?,
				etag=?, last_modified=?, source_type=?,
				last_fetched_at=MAX(COALESCE(last_fetched_at, 0), ?), updated_at=? WHERE id=?`,
				key, feedURL, f.Title, model.SortKey(f.Title), joinedKey(f.Title), f.Author, f.Description, f.Link, f.Language,
				f.Category, boolInt(f.Explicit), f.FundingURL, f.FundingMessage, f.Medium, f.ImageURL, f.GUID,
				in.ETag, in.LastModified, string(st), in.FetchedAtNS, now, id); err != nil {
				return podcastUpsert{}, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			metaChanged = metaChanged || old.language != f.Language || old.category != f.Category ||
				(old.explicit != 0) != f.Explicit || old.fundingURL != f.FundingURL ||
				old.fundingMessage != f.FundingMessage || old.medium != f.Medium || old.guid != f.GUID ||
				old.sourceType != string(st)
		} else {
			// UpsertShow carries only the fields a caller can set, so the rest of the row
			// stays: the feed-only columns, the validators, the fetch time, and the source
			// type when the input leaves it empty.
			var sourceType any
			if in.SourceType != "" {
				sourceType = string(in.SourceType)
				metaChanged = metaChanged || old.sourceType != string(in.SourceType)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE podcast SET
				identity_key=?, feed_url=?, title=?, sort_key=?, title_joined_key=?, author=?, description=?, link=?, image_url=?,
				source_type=COALESCE(?, source_type), updated_at=? WHERE id=?`,
				key, feedURL, f.Title, model.SortKey(f.Title), joinedKey(f.Title), f.Author, f.Description, f.Link,
				f.ImageURL, sourceType, now, id); err != nil {
				return podcastUpsert{}, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		return podcastUpsert{id: id, pid: model.PID(pid), key: key, metaChanged: metaChanged,
			titleChanged: old.title != f.Title}, nil
	case !errors.Is(err, sql.ErrNoRows):
		return podcastUpsert{}, waxerr.Wrap(waxerr.CodeIO, op, err)
	case in.PodcastPID != "":
		return podcastUpsert{}, waxerr.New(waxerr.CodeNotFound, op, "no such podcast: "+string(in.PodcastPID))
	}
	newPID := model.NewPID()
	r, err := tx.ExecContext(ctx, `INSERT INTO podcast
		(pid, feed_url, identity_key, title, sort_key, title_joined_key, author, description, link, language,
		 category, explicit, funding_url, funding_message, medium, image_url, guid,
		 etag, last_modified, source_type, last_fetched_at, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		string(newPID), in.FeedURL, in.IdentityKey, f.Title, model.SortKey(f.Title), joinedKey(f.Title), f.Author,
		f.Description, f.Link, f.Language, f.Category, boolInt(f.Explicit),
		f.FundingURL, f.FundingMessage, f.Medium, f.ImageURL, f.GUID,
		in.ETag, in.LastModified, string(st), in.FetchedAtNS, now, now)
	if err != nil {
		return podcastUpsert{}, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	id, _ = r.LastInsertId()
	return podcastUpsert{id: id, pid: newPID, key: in.IdentityKey, created: true}, nil
}

// feedRowWhere picks the podcast a feed upsert updates: the one already holding the feed
// URL, which is the subscription being re-added, else the one holding the identity key,
// which a feed that moved to a new URL still has. Bind the feed URL, the key, and the feed
// URL again.
const feedRowWhere = " WHERE p.feed_url = ? OR p.identity_key = ? ORDER BY p.feed_url = ? DESC LIMIT 1"

// upsertEpisode inserts or updates one episode item and subtype. It reads the
// stored row first so identical feed items do not rewrite the database or FTS, and
// it never moves a downloaded episode back to remote. managePinned marks an episode given
// by hand, whose pin and date are written as given; a feed's leaves the pin and settles
// the date (settleDate).
func upsertEpisode(ctx context.Context, tx *sql.Tx, podcastID int64, podcastTitle, key string, fe model.FeedEpisode, pinned, managePinned bool, now int64) (added, changed bool, err error) {
	const op = "store.UpsertFeed"
	if !fe.PubDatePrecision.Valid() {
		return false, false, waxerr.New(waxerr.CodeInvalid, op, "unknown date precision: "+string(fe.PubDatePrecision))
	}
	if fe.PubDateNS == 0 {
		fe.PubDatePrecision = model.DateExact
	}
	var itemID int64
	var itemPID string
	var stored storedEpisode
	var explicitInt, pinnedInt int64
	// One query fetches existence, pid, and every stored field used for the change
	// check (the persons/soundbites ride the extras hash, so no child-table read).
	// Unchanged episodes cost one point lookup; changed ones need no extra pid
	// select before emitting a delta.
	scanErr := tx.QueryRowContext(ctx, `SELECT pi.id, pi.pid, pi.title,
		COALESCE(e.guid,''), COALESCE(e.description,''), COALESCE(e.link,''),
		COALESCE(e.pub_date,0), COALESCE(e.pub_date_precision,''), COALESCE(e.year,0), COALESCE(e.season,0), COALESCE(e.episode_no,0),
		COALESCE(e.episode_type,''), COALESCE(e.duration_ms,0), COALESCE(e.explicit,0),
		COALESCE(e.enclosure_url,''), COALESCE(e.enclosure_type,''), COALESCE(e.enclosure_size,0),
		COALESCE(e.transcript_url,''), COALESCE(e.transcript_type,''), COALESCE(e.chapters_url,''),
		COALESCE(e.image_url,''), COALESCE(e.extras_hash,''), COALESCE(e.pinned,0)
		FROM playable_item pi LEFT JOIN episode e ON e.item_id = pi.id
		WHERE pi.kind='episode' AND pi.identity_key=?`, key).Scan(&itemID, &itemPID, &stored.title,
		&stored.guid, &stored.description, &stored.link, &stored.pubDate, &stored.pubDatePrecision, &stored.year, &stored.season,
		&stored.episodeNo, &stored.episodeType, &stored.durationMS, &explicitInt,
		&stored.enclosureURL, &stored.enclosureType, &stored.enclosureSize,
		&stored.transcriptURL, &stored.transcriptType, &stored.chaptersURL, &stored.imageURL,
		&stored.extrasHash, &pinnedInt)
	exists := scanErr == nil
	if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
		return false, false, waxerr.Wrap(waxerr.CodeIO, op, scanErr)
	}
	stored.explicit = explicitInt != 0
	stored.pinned = pinnedInt != 0
	exHash := episodeExtrasHash(fe)

	if exists {
		// Preserve user-edited episode fields against a feed re-sync: overlay the stored
		// value for every locked field onto the incoming item BEFORE the change check, so
		// a locked-field feed change is neither written nor treated as a reason to rewrite.
		if locked, err := lockedFieldSetTx(ctx, tx, itemID); err != nil {
			return false, false, waxerr.Wrap(waxerr.CodeIO, op, err)
		} else if len(locked) > 0 {
			fe = overlayLockedEpisodeFields(fe, stored, locked)
		}
		if !managePinned {
			settleDate(&fe, stored)
		}
		// Unchanged: write nothing and emit no delta (state, which may be present for a
		// downloaded episode, is untouched throughout). pinned participates in the change
		// check only when the caller manages it (managePinned): a feed re-sync passes
		// pinned=false but does NOT manage pinning, so it never un-pins nor churns a
		// user-pinned episode; the explicit UpsertEpisode path DOES manage it, so it can
		// pin or un-pin an existing episode.
		if stored.equals(fe) && stored.extrasHash == exHash && (!managePinned || stored.pinned == pinned) {
			return false, false, nil
		}
		// The update never writes playable_item.state, so a downloaded (present) episode
		// is not knocked back to remote by a metadata re-sync.
		if _, err := tx.ExecContext(ctx,
			"UPDATE playable_item SET title=?, sort_key=?, title_key=?, updated_at=? WHERE id=?",
			fe.Title, itemSortKey(fe.Title, ""), model.SortKey(fe.Title), now, itemID); err != nil {
			return false, false, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := writeEpisodeRow(ctx, tx, itemID, podcastID, fe, exHash, pinned, managePinned, now); err != nil {
			return false, false, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := syncEpisodeExtrasTx(ctx, tx, podcastID, itemID, fe); err != nil {
			return false, false, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := syncEpisodeSearchFTS(ctx, tx, itemID, fe, podcastTitle); err != nil {
			return false, false, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := appendChange(ctx, tx, "item", model.PID(itemPID), model.OpUpdate); err != nil {
			return false, false, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return false, true, nil
	}

	// New episode: insert the item (state=remote) and its subtype + FTS.
	pid := model.NewPID()
	r, err := tx.ExecContext(ctx, `INSERT INTO playable_item
		(pid, kind, state, title, sort_key, title_key, identity_key, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		string(pid), string(model.KindEpisode), string(model.StateRemote),
		fe.Title, itemSortKey(fe.Title, ""), model.SortKey(fe.Title), key, now, now)
	if err != nil {
		return false, false, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	itemID, _ = r.LastInsertId()
	if err := writeEpisodeRow(ctx, tx, itemID, podcastID, fe, exHash, pinned, managePinned, now); err != nil {
		return false, false, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	// A brand-new item has no child rows to compare against, so the extras go
	// straight to the insert halves rather than through the read-compares.
	if err := insertPodcastPersonsTx(ctx, tx, podcastID, itemID, fe.Persons); err != nil {
		return false, false, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if err := insertEpisodeSoundbitesTx(ctx, tx, itemID, fe.Soundbites); err != nil {
		return false, false, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if err := syncEpisodeSearchFTS(ctx, tx, itemID, fe, podcastTitle); err != nil {
		return false, false, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if err := appendChange(ctx, tx, "item", pid, model.OpCreate); err != nil {
		return false, false, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return true, true, nil
}

// syncEpisodeExtrasTx replaces one episode's person and soundbite rows when they
// differ from the parsed feed item. It runs only on the update path (the
// unchanged fast-path is answered by the extras hash, and a new episode inserts
// directly), and its read-compares keep the child rowids stable when the episode
// changed for some other reason (a retitle, a description edit).
func syncEpisodeExtrasTx(ctx context.Context, tx *sql.Tx, podcastID, itemID int64, fe model.FeedEpisode) error {
	if _, err := syncPodcastPersonsTx(ctx, tx, podcastID, itemID, fe.Persons); err != nil {
		return err
	}
	_, err := syncEpisodeSoundbitesTx(ctx, tx, itemID, fe.Soundbites)
	return err
}

// editEpisodeFieldsTx applies user edits to a podcast episode. It writes the episode
// row columns and the title on playable_item, then rebuilds the episode's search row.
// Provenance, auto-lock, and the item delta are recorded by the shared edit caller.
func editEpisodeFieldsTx(ctx context.Context, tx *sql.Tx, itemID int64, fields []string, edits map[string]string, op string) error {
	var touchTitle bool
	var newTitle string
	setCols := make([]string, 0, len(fields))
	args := make([]any, 0, len(fields)+2)
	for _, f := range fields {
		switch f {
		case "title":
			touchTitle, newTitle = true, edits[f]
		case "description":
			setCols, args = append(setCols, "description=?"), append(args, edits[f])
		case "link":
			setCols, args = append(setCols, "link=?"), append(args, edits[f])
		case "season":
			n, err := parseIntField(edits[f], "season", op)
			if err != nil {
				return err
			}
			setCols, args = append(setCols, "season=?"), append(args, nullInt(n))
		case "episode_no":
			n, err := parseIntField(edits[f], "episode_no", op)
			if err != nil {
				return err
			}
			setCols, args = append(setCols, "episode_no=?"), append(args, nullInt(n))
		case "episode_type":
			et := edits[f]
			if et == "" {
				et = string(model.EpisodeFull)
			}
			if !validEpisodeType(et) {
				return waxerr.New(waxerr.CodeInvalid, op, "episode_type must be full|trailer|bonus: "+et)
			}
			setCols, args = append(setCols, "episode_type=?"), append(args, et)
		case "explicit":
			b, err := parseBoolField(edits[f], "explicit", op)
			if err != nil {
				return err
			}
			setCols, args = append(setCols, "explicit=?"), append(args, boolInt(b))
		case "pinned":
			b, err := parseBoolField(edits[f], "pinned", op)
			if err != nil {
				return err
			}
			setCols, args = append(setCols, "pinned=?"), append(args, boolInt(b))
		default:
			return waxerr.New(waxerr.CodeInvalid, op, "unhandled episode field: "+f)
		}
	}

	now := nowNS()
	if touchTitle {
		if _, err := tx.ExecContext(ctx,
			"UPDATE playable_item SET title=?, sort_key=?, title_key=?, updated_at=? WHERE id=?",
			newTitle, itemSortKey(newTitle, ""), model.SortKey(newTitle), now, itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	if len(setCols) > 0 {
		setCols = append(setCols, "updated_at=?")
		args = append(args, now, itemID)
		if _, err := tx.ExecContext(ctx,
			"UPDATE episode SET "+strings.Join(setCols, ", ")+" WHERE item_id=?", args...); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	if err := rebuildItemSearchFTSTx(ctx, tx, itemID, string(model.KindEpisode)); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return nil
}

// settleDate gives a feed's item the stored date, and its year, unless the item's own is
// known more closely or is too far from it for both to be right. A listing says the age of
// an episode in words, so without this it would take the place of a date somebody looked up
// and rewrite its own estimate each time it was read. Too far is two of the item's units: a
// listing and the host reading it can count months and years differently, which puts an
// estimate a few days more than one off. A feed stating days alone states each one, so there
// a day apart is a correction. Of two estimates known alike the earlier stands: an age is
// counted in whole units past, so each is at or after the true date.
func settleDate(fe *model.FeedEpisode, stored storedEpisode) {
	if stored.pubDate == 0 {
		return
	}
	span := fe.PubDatePrecision.Span()
	far := 2 * span
	if fe.PubDatePrecision == model.DateToDay && stored.pubDatePrecision == model.DateToDay {
		far = span
	}
	apart := time.Unix(0, fe.PubDateNS).Sub(time.Unix(0, stored.pubDate)).Abs()
	closer := fe.PubDatePrecision == stored.pubDatePrecision && fe.PubDateNS < stored.pubDate
	if fe.PubDateNS == 0 || !closer && span >= stored.pubDatePrecision.Span() && apart < far {
		fe.PubDateNS, fe.PubDatePrecision, fe.Year = stored.pubDate, stored.pubDatePrecision, int(stored.year)
	}
}

// validEpisodeType reports whether t is one of the three feed episode types.
func validEpisodeType(t string) bool {
	switch model.EpisodeType(t) {
	case model.EpisodeFull, model.EpisodeTrailer, model.EpisodeBonus:
		return true
	default:
		return false
	}
}

// overlayLockedEpisodeFields returns fe with every user-locked field replaced by the
// stored value, so a feed re-sync neither overwrites a curated episode edit nor
// counts a locked-field feed change as a reason to rewrite the row.
func overlayLockedEpisodeFields(fe model.FeedEpisode, stored storedEpisode, locked map[string]bool) model.FeedEpisode {
	if locked["title"] {
		fe.Title = stored.title
	}
	if locked["description"] {
		fe.Description = stored.description
	}
	if locked["link"] {
		fe.Link = stored.link
	}
	if locked["season"] {
		fe.Season = int(stored.season)
	}
	if locked["episode_no"] {
		fe.EpisodeNo = int(stored.episodeNo)
	}
	if locked["episode_type"] {
		fe.EpisodeType = model.EpisodeType(stored.episodeType)
	}
	if locked["explicit"] {
		fe.Explicit = stored.explicit
	}
	return fe
}

// rekeyEpisodes rewrites the per-show prefix of every episode identity_key when a
// show's own identity_key changes (e.g. feed:URL -> pguid:...), so the episodes stay
// matched to their show rather than re-inserting as duplicates on the next upsert. An
// episode key is "ep:<showKey>\x1f<id>"; only the <showKey> prefix changes. SQLite
// length()/substr() operate on characters, so the rewrite is correct for a multibyte
// key. The <id> parts are unchanged, so the re-keyed rows stay unique.
func rekeyEpisodes(ctx context.Context, tx *sql.Tx, podcastID int64, oldKey, newKey string) error {
	if oldKey == "" || oldKey == newKey {
		return nil
	}
	oldPrefix := "ep:" + oldKey + "\x1f"
	newPrefix := "ep:" + newKey + "\x1f"
	_, err := tx.ExecContext(ctx, `UPDATE playable_item
		SET identity_key = ? || substr(identity_key, length(?) + 1)
		WHERE kind = 'episode'
		  AND id IN (SELECT item_id FROM episode WHERE podcast_id = ?)
		  AND substr(identity_key, 1, length(?)) = ?`,
		newPrefix, oldPrefix, podcastID, oldPrefix, oldPrefix)
	return err
}

// storedEpisode holds the persisted episode fields used to detect whether an
// incoming feed item actually changed, so an unchanged re-sync writes nothing.
// extrasHash stands in for the persons/soundbites child rows; the caller compares
// it against the incoming item's episodeExtrasHash.
type storedEpisode struct {
	title, guid, description, link, episodeType          string
	pubDate, year, season, episodeNo, durationMS         int64
	pubDatePrecision                                     model.DatePrecision
	enclosureSize                                        int64
	explicit, pinned                                     bool
	enclosureURL, enclosureType                          string
	transcriptURL, transcriptType, chaptersURL, imageURL string
	extrasHash                                           string
}

// episodeExtrasHash digests a feed item's parsed persons and soundbites into the
// value stored in episode.extras_hash, so the unchanged fast-path never reads the
// child tables. No extras hash to "", matching the column default (episodes from
// before the column compare clean once re-synced). The serialization is
// deliberately dumb and frozen: any change to it makes every stored hash stale
// and rewrites the child rows once on the next sync (harmless churn, but churn).
func episodeExtrasHash(fe model.FeedEpisode) string {
	if len(fe.Persons) == 0 && len(fe.Soundbites) == 0 {
		return ""
	}
	h := sha256.New()
	for _, p := range fe.Persons {
		fmt.Fprintf(h, "p\x1f%s\x1f%s\x1f%s\x1f%s\x1f%s\x1e", p.Name, p.Role, p.Group, p.Img, p.Href)
	}
	for _, b := range fe.Soundbites {
		fmt.Fprintf(h, "s\x1f%d\x1f%d\x1f%s\x1e", b.StartMS, b.DurationMS, b.Title)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// equals reports whether the stored episode matches an incoming feed item across
// every persisted field (so a difference in any of them triggers a rewrite).
func (e storedEpisode) equals(fe model.FeedEpisode) bool {
	return e.title == fe.Title &&
		e.guid == fe.GUID &&
		e.description == fe.Description &&
		e.link == fe.Link &&
		e.pubDate == fe.PubDateNS && e.pubDatePrecision == fe.PubDatePrecision &&
		e.year == int64(fe.Year) &&
		e.season == int64(fe.Season) &&
		e.episodeNo == int64(fe.EpisodeNo) &&
		e.episodeType == string(episodeTypeOr(fe.EpisodeType)) &&
		e.durationMS == fe.DurationMS &&
		e.explicit == fe.Explicit &&
		e.enclosureURL == fe.EnclosureURL &&
		e.enclosureType == fe.EnclosureType &&
		e.enclosureSize == fe.EnclosureSize &&
		e.transcriptURL == fe.TranscriptURL &&
		e.transcriptType == fe.TranscriptType &&
		e.chaptersURL == fe.ChaptersURL &&
		e.imageURL == fe.ImageURL
}

// writeEpisodeRow upserts the episode subtype row (shared by the create and update
// paths). It never touches playable_item.state, so a downloaded episode stays present
// across a metadata re-sync. On the conflict update, pinned is rewritten only when the
// caller manages it (managePinned): a feed re-sync passes managePinned=false and so
// never un-pins a user-pinned episode, while the explicit UpsertEpisode path passes
// true and can pin/un-pin. A new episode always inserts with the given pinned value.
func writeEpisodeRow(ctx context.Context, tx *sql.Tx, itemID, podcastID int64, fe model.FeedEpisode, extrasHash string, pinned, managePinned bool, now int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO episode
		(item_id, podcast_id, guid, description, link, pub_date, pub_date_precision, year, season, episode_no,
		 episode_type, duration_ms, explicit, enclosure_url, enclosure_type, enclosure_size,
		 transcript_url, transcript_type, chapters_url, image_url, extras_hash, pinned, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(item_id) DO UPDATE SET
			podcast_id=excluded.podcast_id, guid=excluded.guid, description=excluded.description,
			link=excluded.link, pub_date=excluded.pub_date, pub_date_precision=excluded.pub_date_precision,
			year=excluded.year, season=excluded.season,
			episode_no=excluded.episode_no, episode_type=excluded.episode_type,
			duration_ms=excluded.duration_ms, explicit=excluded.explicit,
			enclosure_url=excluded.enclosure_url, enclosure_type=excluded.enclosure_type,
			enclosure_size=excluded.enclosure_size, transcript_url=excluded.transcript_url,
			transcript_type=excluded.transcript_type, chapters_url=excluded.chapters_url,
			image_url=excluded.image_url, extras_hash=excluded.extras_hash,
			pinned=CASE WHEN ? THEN excluded.pinned ELSE pinned END,
			updated_at=excluded.updated_at`,
		itemID, podcastID, fe.GUID, fe.Description, fe.Link, nullInt64(fe.PubDateNS), string(fe.PubDatePrecision), nullInt(fe.Year),
		nullInt(fe.Season), nullInt(fe.EpisodeNo), string(episodeTypeOr(fe.EpisodeType)),
		nullInt64(fe.DurationMS), boolInt(fe.Explicit), fe.EnclosureURL, fe.EnclosureType,
		fe.EnclosureSize, fe.TranscriptURL, fe.TranscriptType, fe.ChaptersURL, fe.ImageURL,
		extrasHash, boolInt(pinned), now, now, boolInt(managePinned))
	return err
}

// syncPodcastPersonsTx replaces one scope's <podcast:person> rows when the parsed
// set differs from what is stored: a show's channel credits when itemID is 0, else
// one episode's. The read-compare (the chaptersInSync pattern) keeps a
// byte-identical re-sync from rewriting rows, so the child rowids stay stable.
// The read helper closes its cursor before the writes below run, which a tx's
// single connection requires.
func syncPodcastPersonsTx(ctx context.Context, tx *sql.Tx, podcastID, itemID int64, persons []model.FeedPerson) (bool, error) {
	scope := " AND item_id IS NULL"
	args := []any{podcastID}
	if itemID != 0 {
		scope = " AND item_id = ?"
		args = append(args, itemID)
	}
	stored, err := queryPersons(ctx, tx,
		"SELECT name, role, grp, img, href FROM podcast_person WHERE podcast_id = ?"+scope+" ORDER BY position", args...)
	if err != nil {
		return false, err
	}
	if slices.Equal(stored, persons) {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM podcast_person WHERE podcast_id = ?"+scope, args...); err != nil {
		return false, err
	}
	return true, insertPodcastPersonsTx(ctx, tx, podcastID, itemID, persons)
}

// insertPodcastPersonsTx writes one scope's person rows in feed order. It is the
// write half of syncPodcastPersonsTx, called directly on the create paths where
// the scope is known empty and a read-compare would be wasted.
func insertPodcastPersonsTx(ctx context.Context, tx *sql.Tx, podcastID, itemID int64, persons []model.FeedPerson) error {
	for pos, p := range persons {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO podcast_person(podcast_id, item_id, position, name, role, grp, img, href) VALUES (?,?,?,?,?,?,?,?)",
			podcastID, nullInt64(itemID), pos, p.Name, p.Role, p.Group, p.Img, p.Href); err != nil {
			return err
		}
	}
	return nil
}

// syncEpisodeSoundbitesTx replaces an episode's <podcast:soundbite> rows when the
// parsed set differs from what is stored, mirroring syncPodcastPersonsTx.
func syncEpisodeSoundbitesTx(ctx context.Context, tx *sql.Tx, itemID int64, bites []model.FeedSoundbite) (bool, error) {
	stored, err := querySoundbites(ctx, tx,
		"SELECT start_ms, duration_ms, title FROM episode_soundbite WHERE item_id = ? ORDER BY position", itemID)
	if err != nil {
		return false, err
	}
	if slices.Equal(stored, bites) {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM episode_soundbite WHERE item_id = ?", itemID); err != nil {
		return false, err
	}
	return true, insertEpisodeSoundbitesTx(ctx, tx, itemID, bites)
}

// insertEpisodeSoundbitesTx writes an episode's soundbite rows in feed order,
// the write half of syncEpisodeSoundbitesTx.
func insertEpisodeSoundbitesTx(ctx context.Context, tx *sql.Tx, itemID int64, bites []model.FeedSoundbite) error {
	for pos, b := range bites {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO episode_soundbite(item_id, position, start_ms, duration_ms, title) VALUES (?,?,?,?,?)",
			itemID, pos, b.StartMS, b.DurationMS, b.Title); err != nil {
			return err
		}
	}
	return nil
}

// syncEpisodeSearchFTS rebuilds an episode's metadata FTS row: the title carries
// the heavy weight, the podcast title stands in as artist/album, and the
// description goes to the low-weight extra field. The description is HTML-stripped
// first (feeds often put markup in content:encoded), so search matches the prose,
// not tag names like "href" or "span". The transcript lives in transcript_fts (a
// separate table) so a title hit outranks a body hit.
func syncEpisodeSearchFTS(ctx context.Context, tx *sql.Tx, itemID int64, fe model.FeedEpisode, podcastTitle string) error {
	return writeSearchRowTx(ctx, tx, itemID, episodeSearchRow(fe, podcastTitle))
}

// stripHTML removes HTML tags and decodes entities, reducing a marked-up feed
// description to the searchable prose underneath. It is a no-op for plain text.
func stripHTML(s string) string {
	if !strings.ContainsAny(s, "<&") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	inTag := false
	for _, r := range s {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
			b.WriteByte(' ') // a tag boundary separates words: "a<br>b" -> "a b"
		case !inTag:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(html.UnescapeString(b.String())), " ")
}

// PutEpisodeChapters stores an episode's Podcasting-2.0 chapters (source
// 'podcast_url'), replacing only the URL-sourced rows. They are kept on the episode
// rather than on a file, so they are stored before any download and outlast an unfetch,
// retention and a re-download, and they outrank the chapters a downloaded file carries
// (EpisodeChapters). It emits an item delta on a real change.
func (s *Store) PutEpisodeChapters(ctx context.Context, episodePID model.PID, chapters []model.Chapter) error {
	const op = "store.PutEpisodeChapters"
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		itemID, kind, err := s.itemIDKindByPIDTx(ctx, tx, episodePID, op)
		if err != nil {
			return err
		}
		if kind != string(model.KindEpisode) {
			return waxerr.New(waxerr.CodeInvalid, op, "item is not an episode: "+string(episodePID))
		}
		changed, err := syncChaptersForItemSourceTx(ctx, tx, itemID, "podcast_url", chapters)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if changed {
			return appendChange(ctx, tx, "item", episodePID, model.OpUpdate)
		}
		return nil
	})
}

// AttachEpisodeFile records a downloaded enclosure: it creates the file row in the
// podcast library, makes it the episode's primary file, flips the episode to
// present, and ingests any episode artwork. A prior download for the same episode
// is replaced (its file row removed) so a re-download does not leak a row.
func (s *Store) AttachEpisodeFile(ctx context.Context, in model.AttachEpisodeFileInput) (model.PID, error) {
	const op = "store.AttachEpisodeFile"
	var filePID model.PID
	image, err := s.examineArt(ctx, in.Image)
	if err != nil {
		return "", waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	err = s.writeTx(ctx, func(tx *sql.Tx) error {
		itemID, kind, err := s.itemIDKindByPIDTx(ctx, tx, in.EpisodePID, op)
		if err != nil {
			return err
		}
		if kind != string(model.KindEpisode) {
			return waxerr.New(waxerr.CodeInvalid, op, "item is not an episode: "+string(in.EpisodePID))
		}

		// Replace any prior download: drop the existing primary file row (its
		// item_file edge cascades) so the new one is the sole backing file.
		if err := deletePrimaryFileTx(ctx, tx, itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		now := nowNS()
		pid := model.NewPID()
		fileID, err := insertFileRow(ctx, tx, in.LibraryID, pid, in.File, artistIDLists{}, now)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		filePID = pid
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO item_file(item_id, file_id, role, position) VALUES (?, ?, 'primary', 0)",
			itemID, fileID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE playable_item SET state=?, archive_reason='', updated_at=? WHERE id=?",
			string(model.StatePresent), now, itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// Guarded like the show cover: a download re-attaches the episode image every
		// time, so an unguarded attach would let the machine through a lock that already
		// refuses the user.
		if _, err := attachEntityArtUnlessLockedTx(ctx, tx, model.ArtEpisode, itemID, image); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := appendChange(ctx, tx, "file", filePID, model.OpCreate); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return appendChange(ctx, tx, "item", in.EpisodePID, model.OpUpdate)
	})
	if err != nil {
		return "", err
	}
	return filePID, nil
}

// DropEpisodeFile removes an episode's downloaded file from the catalog and returns
// it to remote, the catalog half of retention. The play_state row is keyed on the
// item (which survives), so resume/finished state is preserved across a download/
// retention cycle. The on-disk file is removed by the caller (the prune path
// bypasses the trash to reclaim space). It is a no-op for an episode with no file.
func (s *Store) DropEpisodeFile(ctx context.Context, episodePID model.PID) error {
	const op = "store.DropEpisodeFile"
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		itemID, kind, err := s.itemIDKindByPIDTx(ctx, tx, episodePID, op)
		if err != nil {
			return err
		}
		if kind != string(model.KindEpisode) {
			return waxerr.New(waxerr.CodeInvalid, op, "item is not an episode: "+string(episodePID))
		}
		var filePID model.PID
		err = tx.QueryRowContext(ctx,
			`SELECT f.pid FROM item_file itf JOIN file f ON f.id = itf.file_id
			 WHERE itf.item_id = ? AND itf.role = 'primary'`, itemID).Scan(&filePID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // not downloaded: nothing to drop
		}
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := deletePrimaryFileTx(ctx, tx, itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE playable_item SET state=?, updated_at=? WHERE id=?",
			string(model.StateRemote), nowNS(), itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := appendChange(ctx, tx, "file", filePID, model.OpDelete); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return appendChange(ctx, tx, "item", episodePID, model.OpUpdate)
	})
}

// PutTranscript stores an episode's transcript body and indexes it in
// transcript_fts, keyed by the episode item id.
func (s *Store) PutTranscript(ctx context.Context, in model.PutTranscriptInput) error {
	const op = "store.PutTranscript"
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		itemID, kind, err := s.itemIDKindByPIDTx(ctx, tx, in.EpisodePID, op)
		if err != nil {
			return err
		}
		if kind != string(model.KindEpisode) {
			return waxerr.New(waxerr.CodeInvalid, op, "item is not an episode: "+string(in.EpisodePID))
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO episode_transcript(item_id, format, body, source_url, created_at)
			 VALUES (?,?,?,?,?)
			 ON CONFLICT(item_id) DO UPDATE SET format=excluded.format, body=excluded.body,
				source_url=excluded.source_url`,
			itemID, in.Format, in.Body, in.SourceURL, nowNS()); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// Rebuild the transcript FTS row (episode_id stored, body indexed).
		if _, err := tx.ExecContext(ctx, "DELETE FROM transcript_fts WHERE episode_id = ?", itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO transcript_fts(episode_id, body) VALUES (?, ?)", itemID, proseIndexText(in.Body)); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return appendChange(ctx, tx, "item", in.EpisodePID, model.OpUpdate)
	})
}

// RemovePodcast unsubscribes: it deletes the podcast, all its episode items (and
// via cascade their files/edges/play_state/transcript), and orphaned art. It
// returns the display paths of any downloaded files the caller should remove from
// disk to reclaim space. The logical history is intentionally not kept here, since
// unsubscribing is an explicit user action distinct from retention.
func (s *Store) RemovePodcast(ctx context.Context, podcastPID model.PID) ([]string, error) {
	const op = "store.RemovePodcast"
	var files []string
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		podcastID, err := idByPIDTx(ctx, tx, "podcast", podcastPID, op)
		if err != nil {
			return err
		}
		// All the episode items of this podcast, reused as a subquery by the bulk
		// deletes below so a feed with thousands of episodes drops in a handful of
		// statements rather than O(episodes) round-trips.
		const epItems = "SELECT item_id FROM episode WHERE podcast_id = ?"

		// 1. Collect downloaded file paths before deleting, so the caller can reclaim
		//    them from disk.
		rows, err := tx.QueryContext(ctx,
			"SELECT f.display_path FROM item_file itf JOIN file f ON f.id = itf.file_id WHERE itf.item_id IN ("+epItems+")",
			podcastID)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				rows.Close()
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if p != "" {
				files = append(files, p)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		rows.Close()

		var holders entryHolders
		if err := holders.addTx(ctx, tx, "item_id IN ("+epItems+")", podcastID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		// 2. Emit one 'item' delete delta per episode (read pi.pid before the rows are
		//    gone) so delta-sync consumers drop each episode from their caches.
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO change_log(ts, entity_type, entity_pid, op) "+
				"SELECT ?, 'item', pi.pid, 'delete' FROM playable_item pi WHERE pi.id IN ("+epItems+")",
			nowNS(), podcastID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		// 3-6. Bulk-delete the derived/backing state, then the items (which cascades the
		//      episode rows, remaining item_file edges, play_state, and chapters).
		stmts := []string{
			"DELETE FROM file WHERE id IN (SELECT file_id FROM item_file WHERE item_id IN (" + epItems + "))",
			"DELETE FROM transcript_fts WHERE episode_id IN (" + epItems + ")",
			"DELETE FROM search_fts WHERE rowid IN (" + epItems + ")",
			// Each episode's own art rows go with it, before the item rows they hang
			// off are gone (deleteEntityArtTx explains why GCArt cannot be left to it).
			"DELETE FROM art_map WHERE entity_type = 'episode' AND entity_id IN (" + epItems + ")",
			"DELETE FROM entity_curation WHERE entity_type = 'episode'" +
				" AND (field = 'art' OR field LIKE 'art.%')" +
				" AND entity_id IN (" + epItems + ")",
			"DELETE FROM playable_item WHERE id IN (" + epItems + ")",
		}
		for _, stmt := range stmts {
			if _, err := tx.ExecContext(ctx, stmt, podcastID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		if err := holders.settleTx(ctx, tx); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		// 7. Drop the show's own feed art, then the podcast row and its delta. The
		//    orphaned source images are reclaimed by GCArt.
		if err := deleteEntityArtTx(ctx, tx, "podcast", podcastID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM podcast WHERE id = ?", podcastID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return appendChange(ctx, tx, "podcast", podcastPID, model.OpDelete)
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// SetPodcastRetention updates a podcast's retention policy (keep newest N
// downloaded episodes; 0 keeps all).
func (s *Store) SetPodcastRetention(ctx context.Context, podcastPID model.PID, keep int) error {
	return s.updatePodcastField(ctx, podcastPID, "retention_keep", keep, "store.SetPodcastRetention")
}

// SetPodcastAuth records a private feed's basic-auth login in one transaction: the user
// on the show and the password in the secret table under model.PodcastSecretKey, sealed
// like SetSecret's. A login is a user name, with or without a password, and always has
// its secret row, so a row that is missing means a password lost, as a restore of a
// backup trimmed of its secrets leaves; an empty login clears both, and a password with
// no user is refused.
func (s *Store) SetPodcastAuth(ctx context.Context, podcastPID model.PID, user, pass string) error {
	const op = "store.SetPodcastAuth"
	stored, err := s.storedLogin(op, podcastPID, model.FeedLogin{User: user, Pass: pass})
	if err != nil {
		return err
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, "UPDATE podcast SET updated_at = ? WHERE pid = ?", nowNS(), string(podcastPID))
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return waxerr.New(waxerr.CodeNotFound, op, "no such podcast: "+string(podcastPID))
		}
		if err := writeLoginTx(ctx, tx, podcastPID, user, stored); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return appendChange(ctx, tx, "podcast", podcastPID, model.OpUpdate)
	})
}

// storedLogin checks a login and seals its password for the secret row of the show pid.
func (s *Store) storedLogin(op string, pid model.PID, l model.FeedLogin) (string, error) {
	switch {
	case l.User == "" && l.Pass != "":
		return "", waxerr.New(waxerr.CodeInvalid, op, "a feed login needs a user name")
	case l.User == "":
		return "", nil
	}
	return s.storedSecret(op, model.PodcastSecretKey(pid), l.Pass)
}

// writeLoginTx sets the show's login user and its secret row (stored, already sealed), or
// clears both for an empty user.
func writeLoginTx(ctx context.Context, tx *sql.Tx, pid model.PID, user, stored string) error {
	if _, err := tx.ExecContext(ctx, "UPDATE podcast SET auth_user = ? WHERE pid = ?", user, string(pid)); err != nil {
		return err
	}
	key := model.PodcastSecretKey(pid)
	if user == "" {
		_, err := tx.ExecContext(ctx, "DELETE FROM secret WHERE key = ?", key)
		return err
	}
	return putSecretTx(ctx, tx, key, stored)
}

func (s *Store) updatePodcastField(ctx context.Context, podcastPID model.PID, col string, val any, op string) error {
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx,
			"UPDATE podcast SET "+col+" = ?, updated_at = ? WHERE pid = ?", val, nowNS(), string(podcastPID))
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return waxerr.New(waxerr.CodeNotFound, op, "no such podcast: "+string(podcastPID))
		}
		return appendChange(ctx, tx, "podcast", podcastPID, model.OpUpdate)
	})
}

// --- helpers ---------------------------------------------------------------

func episodeTypeOr(t model.EpisodeType) model.EpisodeType {
	if t == "" {
		return model.EpisodeFull
	}
	return t
}

// deletePrimaryFileTx removes an item's current primary file row (cascading its
// item_file edge), if any. Episodes are single-file, so this is the whole backing
// file; it is a no-op when none is attached.
func deletePrimaryFileTx(ctx context.Context, tx *sql.Tx, itemID int64) error {
	var fileID int64
	err := tx.QueryRowContext(ctx,
		"SELECT file_id FROM item_file WHERE item_id = ? AND role = 'primary' LIMIT 1", itemID).Scan(&fileID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM file WHERE id = ?", fileID)
	return err
}

// idByPIDTx resolves an entity pid to its rowid within a transaction.
func idByPIDTx(ctx context.Context, tx *sql.Tx, table string, pid model.PID, op string) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, "SELECT id FROM "+table+" WHERE pid = ?", string(pid)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, waxerr.New(waxerr.CodeNotFound, op, "no such "+table+": "+string(pid))
	}
	if err != nil {
		return 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return id, nil
}

// itemIDKindByPIDTx resolves an item pid to its rowid and kind within a transaction.
func (s *Store) itemIDKindByPIDTx(ctx context.Context, tx *sql.Tx, pid model.PID, op string) (int64, string, error) {
	var id int64
	var kind string
	err := tx.QueryRowContext(ctx, "SELECT id, kind FROM playable_item WHERE pid = ?", string(pid)).Scan(&id, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", waxerr.New(waxerr.CodeNotFound, op, "no such item: "+string(pid))
	}
	if err != nil {
		return 0, "", waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return id, kind, nil
}
