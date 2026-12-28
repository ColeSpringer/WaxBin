package enrich

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/colespringer/waxbin/internal/netsafe"
	"github.com/colespringer/waxbin/waxerr"
)

// Pace lets a host that asks the same services itself hold a pass's requests to one limit
// with its own, since a service counts both against one address. The built-in clients call
// it around every request they send, one asked again included, and their own spacing stays
// beneath it. The hosts a request is redirected to are not paced: both funcs hear the one
// that was asked, in lower case and without a port. An injected provider paces itself and
// does not pass through it. Either func may be nil, and both have to be safe for concurrent
// use.
type Pace struct {
	// Before runs ahead of a request, and may wait. That wait counts neither against the time
	// a provider has to answer nor against how long a busy MusicBrainz is asked again, and it
	// should end when ctx does, which cancels the run. Any other error keeps the request from
	// going out and stands for a service that did not answer: what was asked is left for a
	// later pass, however often it is refused, and three in a row leave the service out of
	// this one (AcoustID after the first).
	Before func(ctx context.Context, host string) error
	// After runs once a request Before let through is over, with the status of its answer, 0
	// when none came, how long a refusal's Retry-After asked to be left alone, 0 when it did
	// not say, and the error the client made of it, nil for an answer it took.
	After func(host string, status int, retryAfter time.Duration, err error)
}

// pacedClient sends the built-in clients' requests through the host's Pace.
type pacedClient struct {
	web  *netsafe.Client
	pace Pace
}

func (c *pacedClient) Do(ctx context.Context, r netsafe.Request) (*netsafe.Response, error) {
	resp, _, err := c.do(ctx, r)
	return resp, err
}

// do is Do, reporting how long Before held the request too.
func (c *pacedClient) do(ctx context.Context, r netsafe.Request) (resp *netsafe.Response, held time.Duration, err error) {
	host := ""
	if u, err := url.Parse(r.URL); err == nil {
		host = strings.ToLower(u.Hostname())
	}
	if c.pace.Before != nil {
		if held, err = c.hold(ctx, host); err != nil {
			return nil, held, err
		}
	}
	resp, err = c.web.Do(ctx, r)
	if errors.Is(err, context.Canceled) && errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		// The lookup's clock ends its context by canceling it.
		err = waxerr.FromContext("enrich.pace", context.Cause(ctx), waxerr.CodeCanceled)
	}
	if c.pace.After != nil {
		status, retry := 0, time.Duration(0)
		if resp != nil {
			status = resp.Status
		}
		if refused, ok := errors.AsType[*netsafe.StatusError](err); ok {
			retry = refused.RetryAfter
		}
		c.pace.After(host, status, retry, err)
	}
	return resp, held, err
}

// heldBackError marks a request the host's Pace kept from going out.
type heldBackError struct{ err error }

func (e *heldBackError) Error() string { return e.err.Error() }
func (e *heldBackError) Unwrap() error { return e.err }

func isHeldBack(err error) bool {
	_, ok := errors.AsType[*heldBackError](err)
	return ok
}

// hold waits in Before, stopping the clock of the provider call ctx belongs to. A refusal
// is given a class of its own, since a caller reads some of the classes a host's error can
// carry as an answer.
func (c *pacedClient) hold(ctx context.Context, host string) (time.Duration, error) {
	const op = "enrich.pace"
	if ctx.Err() != nil {
		return 0, waxerr.FromContext(op, ctx.Err(), waxerr.CodeCanceled)
	}
	clock, _ := ctx.Value(clockKey{}).(*lookupClock)
	clock.stop()
	began := time.Now()
	err := c.pace.Before(ctx, host)
	held := time.Since(began)
	clock.start()
	switch {
	case err == nil:
		return held, nil // let through, for After to hear of even where ctx has ended
	case ctx.Err() != nil:
		return held, waxerr.FromContext(op, ctx.Err(), waxerr.CodeCanceled)
	}
	return held, waxerr.Classifyf(waxerr.CodeIO, op, &heldBackError{err}, "the host held back a request to %s", host)
}

// lookupClock ends a provider call once it has run for the time left to it, not counting
// what passes while it is stopped. A nil one does nothing.
type lookupClock struct {
	left  time.Duration
	since time.Time
	timer *time.Timer
}

type clockKey struct{}

func (c *lookupClock) stop() {
	if c != nil {
		c.timer.Stop()
		c.left -= time.Since(c.since)
	}
}

func (c *lookupClock) start() {
	if c != nil {
		c.since = time.Now()
		c.timer.Reset(c.left)
	}
}

// bounded gives p's lookup the time a provider has to answer, a clock the pace can stop
// where p's requests go through one.
func (s *Service) bounded(ctx context.Context, p Provider) (context.Context, context.CancelFunc) {
	if s.cfg.Pace.Before == nil || !ReservedProviderName(p.Name()) {
		return context.WithTimeout(ctx, s.lookupTime)
	}
	clock := &lookupClock{left: s.lookupTime, since: time.Now()}
	ctx, cancel := context.WithCancelCause(context.WithValue(ctx, clockKey{}, clock))
	clock.timer = time.AfterFunc(clock.left, func() { cancel(context.DeadlineExceeded) })
	return ctx, func() { clock.timer.Stop(); cancel(nil) }
}

// outOfTime says so of an error a lookup under ctx ended with because its time was up.
func (s *Service) outOfTime(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		return fmt.Errorf("no answer within %v: %w", s.lookupTime, err)
	}
	return err
}
