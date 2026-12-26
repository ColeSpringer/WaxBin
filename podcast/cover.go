package podcast

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/colespringer/waxbin/art"
	"github.com/colespringer/waxbin/internal/netsafe"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// The wait before a sync asks again for a show image it could not have: coverWaitFirst,
// then twice as long each time, up to coverWaitMost.
const (
	coverWaitFirst = time.Hour
	coverWaitMost  = 24 * time.Hour
)

// coverDue reports whether a sync is to fetch the image its feed names at url for show, nil
// for one not subscribed yet: the cover is not from there, no lock holds it, and nothing says
// to leave the image alone for now (model.CoverWait).
func (s *Service) coverDue(ctx context.Context, show *model.Podcast, url string) (bool, error) {
	switch {
	case url == "":
		return false, nil
	case show == nil:
		return true, nil
	case show.CoverLocked || url == show.CoverSourceURL:
		return false, nil
	}
	w, err := s.store.PodcastCoverWait(ctx, show.PID)
	if err != nil || w == nil || w.URL != url {
		return err == nil, err
	}
	if w.Held != "" {
		return w.Held != show.ArtHash, nil
	}
	since := s.now().UnixNano() - w.AskedAtNS
	return since < 0 || since >= w.WaitNS, nil
}

// noteCover keeps what asking for show's image at url came to, for the syncs after it. asked
// is why it could not be had, nil once it was had and stored. A cancellation says nothing
// about the image. A failure to keep it is logged: the next sync asks again.
func (s *Service) noteCover(ctx context.Context, show model.PID, url string, asked error) {
	if asked != nil && ctx.Err() != nil {
		return
	}
	err := func() error {
		prior, err := s.store.PodcastCoverWait(ctx, show)
		if err != nil {
			return err
		}
		if asked != nil {
			w, level := &model.CoverWait{URL: url, AskedAtNS: s.now().UnixNano(), WaitNS: int64(coverWaitFirst)}, slog.LevelWarn
			if prior != nil && prior.URL == url && prior.Held == "" {
				w.WaitNS, level = min(2*prior.WaitNS, int64(coverWaitMost)), slog.LevelDebug
			}
			s.log.Log(ctx, level, "podcast image fetch failed", "podcast", show, "host", netsafe.ShownHost(url), "err", asked)
			return s.store.SetPodcastCoverWait(ctx, show, w)
		}
		pod, err := s.store.PodcastByPID(ctx, show)
		if err != nil {
			return err
		}
		// A cover that is no feed's after the feed's was stored is the same picture, which
		// stays the user's.
		if !pod.CoverLocked && pod.ArtHash != "" && pod.CoverSourceURL != url {
			return s.store.SetPodcastCoverWait(ctx, show, &model.CoverWait{URL: url, Held: pod.ArtHash})
		}
		if prior == nil {
			return nil
		}
		return s.store.SetPodcastCoverWait(ctx, show, nil)
	}()
	if err != nil {
		s.log.Warn("keeping what became of a podcast image", "podcast", show, "err", err)
	}
}

// fillCover gives a show the image its row names when the cover it holds did not come from
// there: one that could not be had when the feed last changed, or one the user cleared or
// unlocked since. A feed that answers not modified brings neither back.
func (s *Service) fillCover(ctx context.Context, pod *model.Podcast, login *netsafe.Credentials) error {
	due, err := s.coverDue(ctx, pod, pod.ImageURL)
	if err != nil || !due {
		return err
	}
	img, asked := s.getImage(ctx, pod.ImageURL, login)
	if asked == nil {
		// A cover locked while the image was on its way stands.
		if _, err := s.store.AttachPodcastCover(ctx, pod.PID, img); err != nil && !waxerr.Is(err, waxerr.CodeLocked) {
			return err
		}
	}
	s.noteCover(ctx, pod.PID, pod.ImageURL, asked)
	return nil
}

// RefreshCover fetches the image a show's feed names and makes it the show's cover, however
// lately a sync asked for it and though the cover came from the same address, and reports
// whether the cover changed. A host that refuses, or an answer that is no picture, is a
// *source.ProviderError, as for Sync, and leaves the cover as it is. A cover the user
// locked is CodeLocked, and a show whose feed names no image CodeInvalid.
func (s *Service) RefreshCover(ctx context.Context, showPID model.PID) (bool, error) {
	const op = "podcast.RefreshCover"
	pod, err := s.store.PodcastByPID(ctx, showPID)
	if err != nil {
		return false, err
	}
	switch {
	case pod.CoverLocked:
		return false, waxerr.New(waxerr.CodeLocked, op, "the show's cover is locked: "+string(showPID))
	case pod.ImageURL == "":
		return false, waxerr.New(waxerr.CodeInvalid, op, "the show's feed names no image: "+string(showPID))
	}
	user, pass, err := s.authFor(ctx, pod)
	if err != nil {
		return false, err
	}
	img, err := s.getImage(ctx, pod.ImageURL, loginOf(pod.FeedURL, user, pass))
	if err != nil {
		return false, providerErr(ctx, op, model.SourceRSS, "fetch", err)
	}
	changed, err := s.store.AttachPodcastCover(ctx, showPID, img)
	if err == nil {
		s.noteCover(ctx, showPID, pod.ImageURL, nil)
	}
	return changed, err
}

// fetchImage is getImage for a picture its caller does without: a failure is logged and
// brings none. An episode's own image is one, the show's cover standing in for it.
func (s *Service) fetchImage(ctx context.Context, url string, login *netsafe.Credentials) *model.ArtImage {
	if strings.TrimSpace(url) == "" {
		return nil
	}
	img, err := s.getImage(ctx, url, login)
	if err != nil {
		s.log.Debug("podcast image fetch failed", "host", netsafe.ShownHost(url), "err", err)
		return nil
	}
	return img
}

// getImage downloads and decodes an image for the art store. It is the one constructor
// behind the show image, the episode image, and the manual import, so stamping "feed" and
// the fetched URL here covers all three. login is the show's, sent only at its origin.
func (s *Service) getImage(ctx context.Context, url string, login *netsafe.Credentials) (*model.ArtImage, error) {
	resp, err := s.client.Do(ctx, netsafe.Request{URL: url, AcceptMIME: imageMIME, MaxBytes: episodeImageMaxBytes,
		Credentials: login})
	if err != nil {
		return nil, err
	}
	// Describe recognizes an AVIF/HEIC channel image on its magic alone, the same second
	// chance probeArtImage gives a user-supplied one. Without it a feed publishing an
	// exotic-but-valid image attaches nothing.
	//
	// The response's own Content-Type is deliberately not a fallback here, where it is
	// one for a hand-set cover. A remote server naming its bytes image/anything would get
	// them attached, and a sync then skips the fetch while the feed advertises the same
	// URL, so one bad answer pins a broken cover until someone intervenes. Discarding it
	// costs a re-download later and heals itself.
	info := art.Describe(resp.Body)
	if info.Format == "" {
		// Re-probe for the reason, the way the cover-art provider does: a feed serving an
		// error page and one serving a truncated image should not log identically.
		_, _, _, perr := art.Probe(resp.Body)
		return nil, waxerr.Wrapf(waxerr.CodeInvalid, "podcast", perr, "the %d bytes at the image's address are no picture", len(resp.Body))
	}
	return &model.ArtImage{
		Data: resp.Body, Hash: info.Hash, Format: info.Format, Width: info.Width, Height: info.Height,
		Attribution: model.Attribution{Source: model.SourceFeed, SourceURL: url},
	}, nil
}
