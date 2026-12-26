package podcast

import (
	"bytes"
	"cmp"
	"container/heap"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/diskfree"
	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/netsafe"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/source"
	"github.com/colespringer/waxbin/waxerr"
)

// DownloadResult reports a completed episode download.
type DownloadResult struct {
	EpisodePID model.PID
	FilePID    model.PID
	Path       string
	Bytes      int64
	Transcript bool // a transcript was fetched and stored
	Chapters   bool // podcast:chapters JSON was fetched and stored
}

// Download fetches an episode's enclosure into the podcast directory, catalogs it
// as the episode's file (flipping the episode to present), and opportunistically fetches
// its transcript and artwork. It enforces a free-space preflight and the configured
// size cap. Re-downloading an episode replaces the prior file. The show's login goes
// only to requests at its feed's origin. A provider's failure, including an enclosure
// that is not media (source.ReasonMediaType), is a *source.ProviderError, as for Sync;
// a file that refuses the bytes is the catalog's.
//
// An episode has one download at a time: a call for one already on its way waits for that
// one and gets its answer. A call whose ctx ends stops waiting, and the download stops with
// the last of them.
func (s *Service) Download(ctx context.Context, episodePID model.PID) (*DownloadResult, error) {
	const op = "podcast.Download"
	d := s.downloads.join(ctx, episodePID, func(ctx context.Context) (*DownloadResult, error) {
		return s.download(ctx, episodePID)
	})
	select {
	case <-d.done:
	case <-ctx.Done():
		if !s.downloads.leave(episodePID, d) {
			return nil, waxerr.FromContext(op, ctx.Err(), waxerr.CodeCanceled)
		}
		// The last to leave sees the partial file gone, or the download done after all.
		<-d.done
		if d.err != nil {
			return nil, waxerr.FromContext(op, ctx.Err(), waxerr.CodeCanceled)
		}
	}
	if d.err != nil {
		return nil, d.err
	}
	res := *d.res
	return &res, nil
}

// download is Download's work, done once for everybody waiting. A panic, an injected
// provider's most likely, is its failure rather than the process's, since it runs on a
// goroutine no caller can recover for.
func (s *Service) download(ctx context.Context, episodePID model.PID) (res *DownloadResult, err error) {
	const op = "podcast.Download"
	defer func() {
		if p := recover(); p != nil {
			s.log.Error("fetching an episode panicked", "episode", episodePID, "panic", p, "stack", string(debug.Stack()))
			res, err = nil, waxerr.New(waxerr.CodeInternal, op, fmt.Sprintf("panic: %v", p))
		}
	}()
	if strings.TrimSpace(s.cfg.Dir) == "" {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "no podcast download directory configured")
	}
	ep, err := s.store.EpisodeMeta(ctx, episodePID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(ep.EnclosureURL) == "" {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "episode has no enclosure to download")
	}
	pod, err := s.store.PodcastByPID(ctx, ep.PodcastPID)
	if err != nil {
		return nil, err
	}
	user, pass, err := s.authFor(ctx, pod)
	if err != nil {
		return nil, err
	}

	// Checked before the fetch so a misconfigured podcast dir costs no download; the
	// id itself is read again at the commit.
	if _, err := s.podcastLibrary(ctx); err != nil {
		return nil, err
	}

	folder := filepath.Join(s.cfg.Dir, folderName(pod))
	if err := os.MkdirAll(pathx.Long(folder), 0o755); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	s.clearPartials(folder)
	if err := s.preflightSpace(folder, ep.EnclosureSize); err != nil {
		return nil, err
	}

	// The partial file is this attempt's own: one called off can still be ending as the next
	// begins.
	filename := downloadFilename(ep)
	dst := filepath.Join(folder, filename)
	tmp := dst + "." + string(model.NewPID()) + partialExt
	defer func() { _ = os.Remove(pathx.Long(tmp)) }() // gone already once it is the episode's file

	// Stream to a temp file then rename, so an interrupted download never leaves a
	// truncated file masquerading as a complete episode. The content hash is computed
	// as the bytes stream past, avoiding a second full read of the finished file. The
	// provider is selected by the show's source type, falling back to the built-in
	// HTTP provider for a manual episode's plain enclosure (and erroring for an absent
	// platform provider).
	prov, err := s.fetchProvider(pod.SourceType)
	if err != nil {
		return nil, err
	}
	login := loginOf(pod.FeedURL, user, pass)
	n, contentHash, err := s.fetchTo(ctx, prov, tmp, source.FetchRequest{
		URL: ep.EnclosureURL, User: user, Pass: pass, AuthOrigin: pod.FeedURL, MaxBytes: s.cfg.MaxEnclosureBytes,
	})
	if err != nil {
		return nil, err
	}
	// Fetched above the lease region below, deliberately: it is an HTTP GET of up to
	// episodeImageMaxBytes bounded only by cfg.Timeout, and evaluating it as an
	// argument to AttachEpisodeFile would hold the lease across it.
	image := s.fetchImage(ctx, ep.ImageURL, login)

	// Only the commit tail is leased, and with a bounded wait. Holding the lease
	// across the enclosure fetch would discard a finished multi-hundred-megabyte
	// download whenever the lease happened to be busy at the moment it completed,
	// since fetchTo streams from scratch with no range-request resume. The tail is
	// where the hazard actually is, on disk and in the catalog both: a concurrent
	// unfetch could unlink the file this is renaming into place, or drop the episode's
	// file row just after AttachEpisodeFile flipped it to present, leaving state and
	// disk disagreeing.
	//
	// The wait is what makes the split worth its complexity, since the bytes are
	// already paid for by the time the lease is needed. It is bounded, not unbounded,
	// and two contenders on this scope are bulk passes rather than brief verbs:
	// ApplyRetentionAll walks every subscription and Remove every episode of one, both
	// unlinking a file at a time. Either can outlast the budget on a large library, and
	// the download is then discarded and has to be re-run. That is the accepted
	// failure: waiting forever would hang a command behind a pass that is itself
	// unbounded.
	var filePID model.PID
	if err := s.leaseWait(ctx, func(ctx context.Context) error {
		// Read at the commit: a maintenance hand-off during the fetch can land this
		// download in a restored catalog whose podcast library has another id.
		libID, err := s.podcastLibrary(ctx)
		if err != nil {
			return err
		}
		if err := os.Rename(pathx.Long(tmp), pathx.Long(dst)); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		file, err := s.fileRow(ctx, dst, n, contentHash)
		if err != nil {
			return err
		}
		filePID, err = s.store.AttachEpisodeFile(ctx, model.AttachEpisodeFileInput{
			EpisodePID: episodePID,
			LibraryID:  libID,
			File:       file,
			Image:      image,
		})
		if err != nil {
			// The catalog write failed after bytes landed at dst. Remove the new file only
			// when the catalog cannot still reference it. A first download, or a re-download
			// with a different name, leaves dst orphaned; a same-path re-download leaves dst
			// as the live file still referenced by the existing episode row.
			if ep.DisplayPath != dst {
				_ = os.Remove(pathx.Long(dst))
			}
			return err
		}
		// A re-download whose filename changed leaves the prior file uncataloged after
		// AttachEpisodeFile drops its row. Remove it here so retention and unsubscribe do
		// not miss it.
		if ep.Downloaded && ep.DisplayPath != "" && ep.DisplayPath != dst {
			if err := os.Remove(pathx.Long(ep.DisplayPath)); err != nil && !os.IsNotExist(err) {
				s.log.Warn("removing superseded episode file", "path", ep.DisplayPath, "err", err)
			}
			s.pruneFolders(ep.DisplayPath)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	res = &DownloadResult{EpisodePID: episodePID, FilePID: filePID, Path: dst, Bytes: n}
	if ep.TranscriptURL != "" {
		if s.fetchTranscript(ctx, login, episodePID, ep.TranscriptURL, ep.TranscriptType) {
			res.Transcript = true
		}
	}
	if ep.ChaptersURL != "" {
		if s.fetchChapters(ctx, login, episodePID, ep.ChaptersURL) {
			res.Chapters = true
		}
	}
	return res, nil
}

// partialExt ends the name of a download still coming in. One unwritten for partialAge was
// left behind; a running download keeps its own fresh (keepFresh), which says so to another
// process too, such as a command borrowing a server's catalog.
const (
	partialExt = ".part"
	partialAge = time.Hour
)

// keepFresh marks the partial file at path as in use until stop is called, however long
// nothing is written to it: a host can hold a download for hours.
func keepFresh(path string) (stop func()) {
	done, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		t := time.NewTicker(partialAge / 4)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				now := time.Now()
				_ = os.Chtimes(pathx.Long(path), now, now)
			}
		}
	}()
	return func() { close(done); <-ended }
}

// clearPartials removes the partial files that downloads into a show's folder left when their
// process was killed.
func (s *Service) clearPartials(folder string) {
	s.removePartials(folder, func(e fs.DirEntry) bool {
		stem := strings.TrimSuffix(e.Name(), partialExt)
		attempt := strings.LastIndexByte(stem, '.')
		episode, _, dashed := strings.Cut(stem, "-")
		if !dashed || attempt < 0 || !model.PID(stem[attempt+1:]).Valid() || !model.PID(episode).Valid() {
			return false
		}
		info, err := e.Info()
		return err == nil && time.Since(info.ModTime()) >= partialAge
	})
}

// removePartials removes the files of a folder with a partial file's extension that left
// picks out.
func (s *Service) removePartials(folder string, left func(fs.DirEntry) bool) {
	entries, err := os.ReadDir(pathx.Long(folder))
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), partialExt) || !left(e) {
			continue
		}
		path := filepath.Join(folder, e.Name())
		if err := os.Remove(pathx.Long(path)); err != nil && !os.IsNotExist(err) {
			s.log.Warn("removing a partial download", "path", path, "err", err)
		}
	}
}

// FetchChapters fetches and stores the chapters document an episode's feed declared, on
// demand, as FetchTranscript does a transcript: errors propagate, and a chapters host's
// refusal or a document that does not parse or lists no chapters is a
// *source.ProviderError, the chapters already stored staying. The episode need not be
// downloaded. The show's login goes only to its feed's origin, and one the catalog
// cannot read fails the fetch before it is made. A sync does not fetch chapters again
// when a feed's chapters URL changes; this is the verb for that.
func (s *Service) FetchChapters(ctx context.Context, episodePID model.PID) error {
	const op = "podcast.FetchChapters"
	ep, err := s.store.EpisodeMeta(ctx, episodePID)
	if err != nil {
		return err
	}
	url := strings.TrimSpace(ep.ChaptersURL)
	if url == "" {
		return waxerr.New(waxerr.CodeInvalid, op, "episode declares no chapters url")
	}
	pod, err := s.store.PodcastByPID(ctx, ep.PodcastPID)
	if err != nil {
		return err
	}
	user, pass, err := s.authFor(ctx, pod)
	if err != nil {
		return err
	}
	chapters, err := s.fetchChapterDoc(ctx, loginOf(pod.FeedURL, user, pass), url)
	if err == nil && len(chapters) == 0 {
		err = waxerr.New(waxerr.CodeInvalid, op, "the chapters document lists no chapters")
	}
	if err != nil {
		return providerErr(ctx, op, model.SourceRSS, "fetch", err)
	}
	return s.store.PutEpisodeChapters(ctx, episodePID, chapters)
}

// fetchChapters is Download's best-effort fetch of an episode's chapters: a failure is
// logged, not fatal to the download. It reports whether chapters were stored.
func (s *Service) fetchChapters(ctx context.Context, login *netsafe.Credentials, episodePID model.PID, url string) bool {
	chapters, err := s.fetchChapterDoc(ctx, login, url)
	if err != nil {
		s.log.Debug("chapters fetch failed", "host", netsafe.ShownHost(url), "err", err)
		return false
	}
	if len(chapters) == 0 {
		return false
	}
	if err := s.store.PutEpisodeChapters(ctx, episodePID, chapters); err != nil {
		s.log.Warn("storing episode chapters", "episode", episodePID, "err", err)
		return false
	}
	return true
}

// fetchChapterDoc fetches and parses a Podcasting-2.0 chapters document through netsafe
// (redirect/size/MIME/SSRF guards), login going only to its origin.
func (s *Service) fetchChapterDoc(ctx context.Context, login *netsafe.Credentials, url string) ([]model.Chapter, error) {
	resp, err := s.client.Do(ctx, netsafe.Request{URL: url, AcceptMIME: chaptersMIME, MaxBytes: s.cfg.MaxFeedBytes,
		Credentials: login})
	if err != nil {
		return nil, err
	}
	chapters, err := parseChapterDoc(resp.Body)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeInvalid, "podcast.FetchChapters", err)
	}
	return chapters, nil
}

// parseChapterDoc decodes a Podcasting-2.0 chapters JSON body into ordered chapters.
// A feed may list chapters out of time order, which the spec permits, so it orders them
// by start time. That keeps Position tracking the timeline, and it keeps the read path
// (which fills each chapter's end from the next one's start) from ever producing an
// inverted span. A malformed entry with a negative or absurd start is skipped, and
// Positions are assigned contiguously after that filtering. It keeps the first
// MaxChaptersPerDoc chapters by start, each title one line of at most MaxTitleChars
// characters, and reads the entries one at a time so a document of endless entries costs
// no more memory than the ones kept. A decode error is returned unchanged so the caller
// can log it.
func parseChapterDoc(body []byte) ([]model.Chapter, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil || tok == nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("the chapters document is not a JSON object")
	}
	var kept chapterHeap
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if k, _ := key.(string); !strings.EqualFold(k, "chapters") {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return nil, err
			}
			continue
		}
		// A repeated key replaces the list, as it would in a decoded struct.
		kept = kept[:0]
		if err := decodeChapterList(dec, &kept); err != nil {
			return nil, err
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data after the chapters document")
	}
	slices.SortFunc(kept, compareEntries)
	chapters := make([]model.Chapter, len(kept))
	for i, c := range kept {
		chapters[i] = model.Chapter{
			Position:    i,
			Title:       model.CapText(strings.TrimSpace(c.title), MaxTitleChars),
			FileStartMS: int64(c.start * 1000),
		}
	}
	return chapters, nil
}

// maxChapterSec bounds a chapter's start: one past it would overflow the milliseconds an
// offset holds.
const maxChapterSec = float64(1 << 40)

// decodeChapterList reads a chapters array entry by entry into kept, which holds the
// earliest MaxChaptersPerDoc of them. A null list is none.
func decodeChapterList(dec *json.Decoder, kept *chapterHeap) error {
	tok, err := dec.Token()
	if err != nil || tok == nil {
		return err
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return errors.New("the chapters member is not a list")
	}
	for seq := 0; dec.More(); seq++ {
		var c struct {
			StartTime float64 `json:"startTime"`
			Title     string  `json:"title"`
		}
		if err := dec.Decode(&c); err != nil {
			return err
		}
		if c.StartTime < 0 || c.StartTime > maxChapterSec {
			continue
		}
		heap.Push(kept, chapterEntry{start: c.StartTime, seq: seq, title: c.Title})
		if kept.Len() > MaxChaptersPerDoc {
			heap.Pop(kept)
		}
	}
	_, err = dec.Token()
	return err
}

// chapterEntry is one chapter as a document lists it, seq its place in the list.
type chapterEntry struct {
	start float64
	seq   int
	title string
}

// compareEntries orders entries by start, then by their place in the document.
func compareEntries(a, b chapterEntry) int {
	return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.seq, b.seq))
}

// chapterHeap keeps its latest entry on top, the one to drop past the bound.
type chapterHeap []chapterEntry

func (h chapterHeap) Len() int           { return len(h) }
func (h chapterHeap) Less(i, j int) bool { return compareEntries(h[i], h[j]) > 0 }
func (h chapterHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *chapterHeap) Push(x any)        { *h = append(*h, x.(chapterEntry)) }
func (h *chapterHeap) Pop() any {
	old := *h
	e := old[len(old)-1]
	*h = old[:len(old)-1]
	return e
}

// fetchTo downloads an item through the provider into a temp file, returning the byte
// count and tagged content hash (computed from the streamed bytes, no second read).
// It creates and closes the file; the caller renames it into place on success.
func (s *Service) fetchTo(ctx context.Context, prov source.Provider, path string, req source.FetchRequest) (int64, string, error) {
	const op = "podcast.Download"
	f, err := os.Create(pathx.Long(path))
	if errors.Is(err, fs.ErrNotExist) {
		// The show folder is made outside the podcast lease, so an unfetch may have pruned
		// it since.
		if err = os.MkdirAll(pathx.Long(filepath.Dir(path)), 0o755); err == nil {
			f, err = os.Create(pathx.Long(path))
		}
	}
	if err != nil {
		return 0, "", waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer f.Close() // for a provider that panics; closed for real below
	defer keepFresh(path)()
	dst := &destWriter{w: f}
	if s.cfg.EnclosurePace != nil && prov == s.builtin {
		dst.pace = func(n int) error { return s.cfg.EnclosurePace(ctx, n) }
	}
	res, ferr := prov.Fetch(ctx, req, dst)
	cerr := f.Close()
	switch {
	case dst.err != nil:
		// The file's own refusal comes first: a provider that failed after it, or carried
		// on over it, did not fail on its own account, and a success over it is truncated.
		return 0, "", waxerr.Wrap(waxerr.CodeIO, op, dst.err)
	case dst.paceErr != nil:
		return 0, "", waxerr.FromContext(op, dst.paceErr, waxerr.CodeIO)
	case ferr != nil:
		return 0, "", providerErr(ctx, op, prov.SourceType(), "fetch", ferr)
	case cerr != nil:
		return 0, "", waxerr.Wrap(waxerr.CodeIO, op, cerr)
	case res == nil:
		// An injected provider could return (nil, nil); guard rather than nil-deref.
		return 0, "", providerErr(ctx, op, prov.SourceType(), "fetch",
			waxerr.New(waxerr.CodeInternal, op, "provider returned no fetch result"))
	}
	return res.Bytes, res.ContentHash, nil
}

// paceStretch is the most of a download written between two calls of Config.EnclosurePace.
const paceStretch = 32 << 10

// destWriter writes a download's own file a stretch at a time, calling pace, when set,
// after each. It keeps the first error of either apart, the file's being the catalog's
// failure and the pace's the host's, neither the provider's.
type destWriter struct {
	w            io.Writer
	pace         func(n int) error
	err, paceErr error
}

func (d *destWriter) Write(p []byte) (int, error) {
	done := 0
	for done < len(p) {
		n, err := d.w.Write(p[done:min(len(p), done+paceStretch)])
		done += n
		if err != nil {
			d.err = cmp.Or(d.err, err)
			return done, err
		}
		if d.pace == nil {
			continue
		}
		if err := d.pace(n); err != nil {
			d.paceErr = cmp.Or(d.paceErr, err)
			return done, err
		}
	}
	return done, nil
}

// ImportEpisodeFile places an already-acquired local media file as an episode's
// downloaded file: it moves (or copies) the file into the podcast directory, records
// it as the episode's primary file, and flips the episode to present. It is the
// acquired-episode ingest path, for example a file another provider already fetched,
// distinct from Download, which fetches from a remote URL.
func (s *Service) ImportEpisodeFile(ctx context.Context, episodePID model.PID, srcPath string, keepOriginal bool) (*DownloadResult, error) {
	const op = "podcast.ImportEpisodeFile"
	if strings.TrimSpace(s.cfg.Dir) == "" {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "no podcast download directory configured")
	}
	ep, err := s.store.EpisodeMeta(ctx, episodePID)
	if err != nil {
		return nil, err
	}
	pod, err := s.store.PodcastByPID(ctx, ep.PodcastPID)
	if err != nil {
		return nil, err
	}
	// Checked before the file is touched; the id itself is read again at the commit,
	// as Download does.
	if _, err := s.podcastLibrary(ctx); err != nil {
		return nil, err
	}
	info, err := os.Stat(pathx.Long(srcPath))
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	contentHash, err := identity.ContentHash(srcPath)
	if err != nil {
		return nil, err
	}

	folder := filepath.Join(s.cfg.Dir, folderName(pod))
	if err := os.MkdirAll(pathx.Long(folder), 0o755); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	// Cap the basename (like Download's downloadFilename) so a pathological source name
	// stays within the filesystem segment limit rather than failing with ENAMETOOLONG.
	dst := filepath.Join(folder, string(episodePID)+"-"+capFilename(netsafe.SafeFilename(filepath.Base(srcPath), "episode"), 120))
	// Fetched above the lease region, like Download's: it is a bounded-but-slow HTTP GET.
	// A login the catalog cannot read sends none rather than half of one; the import is
	// of a file already here, so it goes on without whatever image that costs.
	var image *model.ArtImage
	if strings.TrimSpace(ep.ImageURL) != "" {
		user, pass, err := s.authFor(ctx, pod)
		if err != nil {
			s.log.Warn("importing an episode file without the show's login", "podcast", pod.PID, "err", err)
		}
		image = s.fetchImage(ctx, ep.ImageURL, loginOf(pod.FeedURL, user, pass))
	}

	// Both leases, in the fixed fs-mutate then podcast-fs order: this is the one verb
	// that moves a file out of an arbitrary source path (which may sit in a user
	// library tree) and into the podcast tree, so the embedder may refuse the move.
	var filePID model.PID
	if err := s.leaseImport(ctx, srcPath, !keepOriginal, func(ctx context.Context) error {
		libID, err := s.podcastLibrary(ctx)
		if err != nil {
			return err
		}
		if err := fsx.MoveOrCopy(srcPath, dst, keepOriginal); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		file, err := s.fileRow(ctx, dst, info.Size(), contentHash)
		if err != nil {
			return err
		}
		filePID, err = s.store.AttachEpisodeFile(ctx, model.AttachEpisodeFileInput{
			EpisodePID: episodePID, LibraryID: libID, File: file, Image: image,
		})
		if err != nil {
			// The catalog write failed after the file landed at dst. If it was copied, the
			// original at srcPath survives, so remove the orphan. If it was moved, dst is the
			// user's only copy; restore it to srcPath rather than deleting it. If restore
			// fails, leave the file at dst.
			if keepOriginal {
				_ = os.Remove(pathx.Long(dst))
			} else if rerr := fsx.Move(dst, srcPath); rerr != nil {
				s.log.Warn("could not restore acquired episode file after a catalog failure; left in place",
					"dst", dst, "src", srcPath, "err", rerr)
			}
			return err
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return &DownloadResult{EpisodePID: episodePID, FilePID: filePID, Path: dst, Bytes: info.Size()}, nil
}

// fileRow builds the catalog file row for a downloaded enclosure, given the content
// hash already computed during streaming. Codec and duration are read from the file
// opportunistically. Podcast metadata comes from the feed, not the file's tags, so a
// read failure is non-fatal.
func (s *Service) fileRow(ctx context.Context, dst string, size int64, contentHash string) (model.File, error) {
	const op = "podcast.Download"
	info, err := os.Stat(pathx.Long(dst))
	if err != nil {
		return model.File{}, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	rel := pathx.RelUnder(s.cfg.Dir, dst)
	file := model.File{
		Path:        []byte(dst),
		DisplayPath: dst,
		RelPath:     []byte(rel),
		Kind:        model.FileAudio,
		Size:        size,
		MTimeNS:     info.ModTime().UnixNano(),
		ContentHash: contentHash,
		EssenceHash: contentHash,
		ScanState:   model.ScanIndexed,
	}
	if fm, err := s.reader.Read(ctx, dst); err == nil {
		file.Container = fm.Tags.Container
		file.Codec = fm.Tags.Codec
		file.DurationMS = fm.Tags.DurationMS
		file.Bitrate = fm.Tags.Bitrate
		file.SampleRate = fm.Tags.SampleRate
		file.Channels = fm.Tags.Channels
		if fm.EssenceHash != "" {
			file.EssenceHash = fm.EssenceHash
		}
	}
	return file, nil
}

// RetentionResult reports a retention pass.
type RetentionResult struct {
	PodcastPID     model.PID
	Removed        int
	ReclaimedBytes int64
}

// ApplyRetention enforces a podcast's keep-newest-N policy by deleting the oldest
// downloaded episodes beyond N. It bypasses the trash to reclaim space and keeps
// play_state on the episode item, which returns to remote and can be downloaded
// again. A keep value of 0 keeps everything.
//
// The work is split out of the exported form because ApplyRetentionAll calls it per
// podcast: leasing both entry points around the same body would fail CodeConflict
// against itself on the first podcast of every watch tick. Each exported form leases
// once, and the CLI calls this one directly.
func (s *Service) ApplyRetention(ctx context.Context, podcastPID model.PID) (*RetentionResult, error) {
	var res *RetentionResult
	err := s.lease(ctx, func(ctx context.Context) error {
		r, err := s.applyRetention(ctx, podcastPID)
		res = r
		return err
	})
	return res, err
}

func (s *Service) applyRetention(ctx context.Context, podcastPID model.PID) (*RetentionResult, error) {
	pod, err := s.store.PodcastByPID(ctx, podcastPID)
	if err != nil {
		return nil, err
	}
	res := &RetentionResult{PodcastPID: podcastPID}
	if pod.RetentionKeep <= 0 {
		return res, nil // keep all
	}
	downloaded, err := s.store.DownloadedEpisodes(ctx, podcastPID)
	if err != nil {
		return nil, err
	}
	if len(downloaded) <= pod.RetentionKeep {
		return res, nil
	}
	var removed []string
	defer func() { s.pruneFolders(removed...) }()
	for _, ep := range downloaded[pod.RetentionKeep:] {
		if ctx.Err() != nil {
			return res, waxerr.FromContext("podcast.ApplyRetention", ctx.Err(), waxerr.CodeCanceled)
		}
		size := onDiskSize(ep.DisplayPath)
		// Remove the file from disk first (reclaim), then update the catalog, mirroring
		// the prune delete path; a failed unlink leaves the episode present and retryable.
		if ep.DisplayPath != "" {
			if err := os.Remove(pathx.Long(ep.DisplayPath)); err != nil && !os.IsNotExist(err) {
				s.log.Warn("retention unlink failed", "path", ep.DisplayPath, "err", err)
				continue
			}
		}
		removed = append(removed, ep.DisplayPath)
		if err := s.store.DropEpisodeFile(ctx, ep.PID); err != nil {
			return res, err
		}
		res.Removed++
		res.ReclaimedBytes += size
	}
	return res, nil
}

// ApplyRetentionAll runs retention for every podcast and sums the results under a
// single lease, calling the unexported body rather than the leased per-podcast form.
func (s *Service) ApplyRetentionAll(ctx context.Context) (*RetentionResult, error) {
	total := &RetentionResult{}
	err := s.lease(ctx, func(ctx context.Context) error {
		pods, err := s.store.Podcasts(ctx)
		if err != nil {
			return err
		}
		for _, p := range pods {
			r, err := s.applyRetention(ctx, p.PID)
			if err != nil {
				return err
			}
			total.Removed += r.Removed
			total.ReclaimedBytes += r.ReclaimedBytes
		}
		return nil
	})
	return total, err
}

// preflightSpace refuses a download when the volume holding the show folder lacks room
// for the enclosure size the feed declares plus the configured reserve. An unknown size
// checks only the reserve, and a platform with no probe skips the check. The show folder
// is measured because a show can sit on a disk of its own, mounted or linked there. An
// unfetch can prune that folder before the fetch makes it again, and then the download
// folder above it, which no prune removes, answers.
func (s *Service) preflightSpace(folder string, enclosureSize int64) error {
	const op = "podcast.Download"
	// A hostile feed can declare any length, which Need holds within an int64.
	need := diskfree.Need(enclosureSize, s.cfg.ReserveBytes)
	if need == 0 {
		return nil
	}
	avail, err := s.freeSpace(folder)
	if errors.Is(err, fs.ErrNotExist) {
		avail, err = s.freeSpace(s.cfg.Dir)
	}
	if errors.Is(err, diskfree.ErrUnsupported) {
		return nil
	}
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if avail < need {
		return waxerr.New(waxerr.CodeIO, op, "insufficient free space for download")
	}
	return nil
}

// ImportResult is one feed's outcome from an OPML import.
type ImportResult struct {
	FeedURL string
	Title   string
	PID     model.PID
	Err     string // non-empty when the feed could not be added
}

// ImportOPML subscribes to every feed in an OPML document, returning a per-feed
// result. A failed feed is recorded and the import continues. A document longer than
// MaxFeedBytes, or listing more than MaxOPMLEntries feeds, is refused whole.
func (s *Service) ImportOPML(ctx context.Context, data []byte) ([]ImportResult, error) {
	if int64(len(data)) > s.cfg.MaxFeedBytes {
		return nil, waxerr.New(waxerr.CodeInvalid, "podcast.ImportOPML",
			fmt.Sprintf("the OPML document is longer than %d bytes", s.cfg.MaxFeedBytes))
	}
	entries, err := ParseOPML(data)
	if err != nil {
		return nil, err
	}
	out := make([]ImportResult, 0, len(entries))
	for _, e := range entries {
		if ctx.Err() != nil {
			return out, waxerr.FromContext("podcast.ImportOPML", ctx.Err(), waxerr.CodeCanceled)
		}
		r := ImportResult{FeedURL: e.FeedURL, Title: e.Title}
		pod, err := s.Add(ctx, e.FeedURL, AddOptions{})
		if err != nil {
			r.Err = err.Error()
			s.log.Warn("OPML import: feed failed", "host", netsafe.ShownHost(e.FeedURL), "err", err)
		} else {
			r.PID, r.Title = pod.PID, pod.Title
		}
		out = append(out, r)
	}
	return out, nil
}

// ExportOPML writes every subscription as an OPML document.
func (s *Service) ExportOPML(ctx context.Context, w io.Writer) error {
	pods, err := s.store.Podcasts(ctx)
	if err != nil {
		return err
	}
	entries := make([]model.OPMLEntry, 0, len(pods))
	for _, p := range pods {
		// OPML lists re-subscribable RSS feeds. A manual show's synthetic feed_url and a
		// youtube channel URL are not RSS, and netsafe rejects a non-http(s) xmlUrl on
		// re-import, so skip non-rss shows rather than emit a broken round-trip entry.
		if p.SourceType == model.SourceManual || p.SourceType == model.SourceYouTube {
			continue
		}
		entries = append(entries, model.OPMLEntry{Title: p.Title, FeedURL: p.FeedURL})
	}
	return WriteOPML(w, "WaxBin podcast subscriptions", entries)
}

// --- helpers ---------------------------------------------------------------

// folderName derives a filesystem-safe directory name for a podcast, falling back
// to its pid when the title sanitizes to nothing.
func folderName(pod *model.Podcast) string {
	s := sanitizeSegment(pod.Title)
	if s == "" {
		return string(pod.PID)
	}
	return s
}

// downloadFilename derives a safe, collision-free local filename for an episode
// enclosure: the episode pid, then the enclosure URL's sanitized last path segment.
// It caps the basename length and adds an audio extension when the URL has none.
// The pid prefix is unconditional, so two enclosures of one podcast that share a
// basename never map to the same on-disk path.
func downloadFilename(ep *model.Episode) string {
	name := netsafe.SafeFilename(ep.EnclosureURL, "episode")
	if filepath.Ext(name) == "" {
		name += extForType(ep.EnclosureType)
	}
	name = capFilename(name, 120)
	return string(ep.PID) + "-" + name
}

// capFilename bounds a filename's length (in bytes) while preserving its extension
// and not splitting a UTF-8 rune, so a pathological remote name stays within
// filesystem segment limits.
func capFilename(name string, max int) string {
	if len(name) <= max {
		return name
	}
	ext := filepath.Ext(name)
	if len(ext) >= max {
		ext = "" // absurdly long "extension": drop it
	}
	stem := name[:len(name)-len(ext)]
	keep := max - len(ext)
	for keep > 0 && !utf8.RuneStart(stem[keep]) {
		keep-- // back up to a rune boundary
	}
	return stem[:keep] + ext
}

// extForType maps an enclosure MIME type to a file extension, defaulting to .mp3
// (the dominant podcast format) when unknown.
func extForType(mimeType string) string {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "audio/mp4", "audio/x-m4a", "audio/m4a", "video/mp4":
		return ".m4a"
	case "audio/ogg", "audio/opus":
		return ".ogg"
	case "audio/aac":
		return ".aac"
	case "audio/wav", "audio/x-wav":
		return ".wav"
	case "audio/flac", "audio/x-flac":
		return ".flac"
	default:
		return ".mp3"
	}
}

// sanitizeSegment makes a single path segment safe across platforms: it drops path
// separators and control characters, collapses whitespace, trims leading/trailing
// dots and spaces, and caps the length. It is deliberately conservative.
func sanitizeSegment(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 0x20 || r == 0x7f:
			// drop control characters
		case r == '/' || r == '\\' || r == ':' || r == 0 || r == '<' || r == '>' ||
			r == '|' || r == '?' || r == '*' || r == '"':
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	out = strings.Trim(out, ". ")
	if len(out) > 80 {
		// Back up to a UTF-8 rune boundary so the cap never splits a multibyte rune into
		// an invalid directory name.
		keep := 80
		for keep > 0 && !utf8.RuneStart(out[keep]) {
			keep--
		}
		out = strings.TrimRight(out[:keep], " ")
	}
	// Escape a Windows reserved device name (CON, NUL, COM1, ...) so a podcast whose
	// title sanitizes to one can still be a directory cross-platform.
	return pathx.EscapeReserved(out)
}

// onDiskSize returns a file's size in bytes, or 0 when it cannot be stat'd.
func onDiskSize(path string) int64 {
	info, err := os.Stat(pathx.Long(path))
	if err != nil {
		return 0
	}
	return info.Size()
}
