package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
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
