package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/colespringer/waxbin/waxerr"
)

// TestWatchRefusesWithNoLibrary: `waxbin watch` with no library registered refuses, as
// it always has, since nothing can register one while it holds the catalog.
func TestWatchRefusesWithNoLibrary(t *testing.T) {
	t.Parallel()
	cmd := newRootCmd(&globals{getenv: func(string) string { return "" }})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--db", filepath.Join(t.TempDir(), "catalog.db"), "watch", "--interval", "1h"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := cmd.ExecuteContext(ctx)
	if !waxerr.Is(err, waxerr.CodeInvalid) || !strings.Contains(err.Error(), "no library roots configured") {
		t.Fatalf("watch with no library = %v, want CodeInvalid saying no library roots are configured", err)
	}
}

// cancelOn is an output that ends the command once what it printed holds want.
type cancelOn struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	want   string
	cancel func()
}

func (w *cancelOn) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.buf.Write(p)
	if strings.Contains(w.buf.String(), w.want) {
		w.cancel()
	}
	return n, err
}

func (w *cancelOn) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// TestWatchSaysARootIsOutOfReach: a root that is not there is said as a reach event under
// --json and as a line in text, with the scheduled rescans off.
func TestWatchSaysARootIsOutOfReach(t *testing.T) {
	t.Parallel()
	for _, jsonOut := range []bool{true, false} {
		root := filepath.Join(t.TempDir(), "mount")
		args := []string{"--db", filepath.Join(t.TempDir(), "catalog.db"), "--root", root + ":in-place", "watch", "--interval", "0", "--full-interval", "0"}
		want := "is not reachable"
		if jsonOut {
			args, want = append([]string{"--json"}, args...), `"event": "reach"`
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		out := &cancelOn{want: want, cancel: cancel}
		cmd := newRootCmd(&globals{getenv: func(string) string { return "" }})
		cmd.SetOut(out)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(args)
		err := cmd.ExecuteContext(ctx)
		cancel()
		if !waxerr.Is(err, waxerr.CodeCanceled) {
			t.Fatalf("watch = %v, want it stopped once it spoke:\n%s", err, out.String())
		}
		if !jsonOut {
			if text := out.String(); !strings.Contains(text, "watching (interval off, live=false)") || !strings.Contains(text, "root "+root+" is not reachable: ") {
				t.Errorf("watch printed %q, want the interval off and the root out of reach", text)
			}
			continue
		}
		dec := json.NewDecoder(strings.NewReader(out.String()))
		var reach []map[string]any
		for {
			var env struct {
				Data map[string]any `json:"data"`
			}
			if err := dec.Decode(&env); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatalf("watch --json printed %q: %v", out.String(), err)
			}
			if env.Data["event"] == "reach" {
				reach = append(reach, env.Data)
			}
		}
		if len(reach) != 1 {
			t.Fatalf("reach events %v, want one", reach)
		}
		pid, _ := reach[0]["libraryPid"].(string)
		why, _ := reach[0]["error"].(string)
		if pid == "" || reach[0]["root"] != root || reach[0]["reachable"] != false || reach[0]["reason"] != "gone" || why == "" {
			t.Errorf("reach event %v, want it to name the library and root, out of reach as gone, and why", reach[0])
		}
	}
}
