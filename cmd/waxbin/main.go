// Command waxbin is the scriptable CLI for the WaxBin audio library engine.
//
// Every data command supports --json and returns a stable exit code mapped from
// the error's waxerr.Code (see `waxbin exit-codes`). The library never prints;
// the CLI owns all human/JSON output, and logs go to stderr.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/podcast"
	"github.com/colespringer/waxbin/port"
	"github.com/colespringer/waxbin/waxerr"
)

func main() {
	g := &globals{}
	err := newRootCmd(g).ExecuteContext(interruptible())
	// Close out any maintenance-mode hand-off before exiting, so a server this
	// command borrowed the lock from is returned to service (runs after the
	// command's deferred Close released the lock).
	g.cleanup()
	if err != nil {
		// Cobra already prints the error; map it to a stable exit code.
		fmt.Fprintln(os.Stderr, "waxbin: "+err.Error())
		for _, hint := range []string{hintFor(err), respelledPIDHint(err, os.Args[1:])} {
			if hint != "" {
				fmt.Fprintln(os.Stderr, "waxbin: "+hint)
			}
		}
		os.Exit(exitCodeFor(err))
	}
}

// interruptible is the context the commands run under. The first Ctrl-C or SIGTERM cancels it, so
// a command stops with what it did on record, its job ended and the catalog closed. The next one
// ends the process wherever it is.
func interruptible() context.Context {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, func() {
		stop()
		fmt.Fprintln(os.Stderr, "waxbin: stopping; press Ctrl-C again to quit at once")
	})
	return ctx
}

// hinted is an error a command that met it knows how to mend, with how.
type hinted struct {
	error
	hint string
}

func (h *hinted) Unwrap() error { return h.error }

// withHint gives err the hint printed after it. A nil err stays nil, and one with no hint of
// its own keeps the one its reason has.
func withHint(err error, hint string) error {
	if err == nil || hint == "" {
		return err
	}
	return &hinted{err, hint}
}

// hintFor says which command mends what err refuses, "" when none does. The library words a
// refusal for any host and gives it a reason, so the commands are named here, from that
// reason or by the command that met it (withHint).
func hintFor(err error) string {
	if h, ok := errors.AsType[*hinted](err); ok {
		return h.hint
	}
	switch waxerr.ReasonOf(err) {
	case model.ReasonNotInitialized:
		return "run `waxbin init` to make the catalog"
	case model.ReasonStaleBaseline:
		return "re-create the catalog with `waxbin db reset` and then `waxbin rebuild`"
	case port.ReasonStaleBackup:
		return "read what it still holds with `waxbin --db <backup> --read-only --allow-stale ...`"
	case podcast.ReasonPasswordMissing:
		return "run `waxbin podcast auth <podcast-pid> <user> --pass <password>`"
	case waxbin.ReasonPodcastEpisode:
		return "unfetch it with `waxbin podcast unfetch <episode-pid>`"
	}
	return ""
}

// hintForShow is hintFor what syncing show met, with the show's pid filled in.
func hintForShow(err error, show model.PID) string {
	return strings.ReplaceAll(hintFor(err), "<podcast-pid>", string(show))
}

// respelledPIDHint says how a pid among args should be spelled when a command found
// nothing. A pid is matched as text in upper case, so one typed in lower case reads as
// no such item, and nothing else tells the user why.
func respelledPIDHint(err error, args []string) string {
	if !waxerr.Is(err, waxerr.CodeNotFound) {
		return ""
	}
	for _, a := range args {
		if flag, v, ok := strings.Cut(a, "="); ok && strings.HasPrefix(flag, "-") {
			a = v
		}
		if up := strings.ToUpper(a); up != a && model.PID(up).Valid() {
			return "a pid is written in upper case: " + up
		}
	}
	return ""
}

// Exit codes are part of the public contract (see the exit-codes command).
const (
	exitOK          = 0
	exitError       = 1 // generic/internal
	exitUsage       = 2 // invalid arguments / config
	exitNotFound    = 3
	exitConflict    = 4 // write ownership / lease conflict
	exitLocked      = 5
	exitIO          = 6
	exitUnsupported = 7
	exitCanceled    = 8 // context cancellation / deadline
)

func exitCodeFor(err error) int {
	if errors.Is(err, context.Canceled) {
		return exitCanceled // a lookup the cancel cut off reads as an I/O error
	}
	switch waxerr.CodeOf(err) {
	case waxerr.CodeInvalid:
		return exitUsage
	case waxerr.CodeNotFound:
		return exitNotFound
	case waxerr.CodeConflict:
		return exitConflict
	case waxerr.CodeLocked:
		return exitLocked
	case waxerr.CodeIO:
		return exitIO
	case waxerr.CodeUnsupported:
		return exitUnsupported
	case waxerr.CodeCanceled:
		return exitCanceled
	default:
		return exitError
	}
}
