// Package tests holds the waxbin facade tests that use only its exported API. Tests
// that reach unexported code have to stay in the root package.
package tests

import (
	"context"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testcatalog"
)

// openSeeded is waxbin.Open on a seeded catalog where a read-write open would create
// one, so a test does not pay for building the schema. A read-only open, or one a test
// expects to be refused, calls waxbin.Open itself, since whether a catalog comes to
// exist is then part of what it checks. The root package's tests have the same helper.
func openSeeded(tb testing.TB, ctx context.Context, opts waxbin.Options) (*waxbin.Library, error) {
	tb.Helper()
	if !opts.ReadOnly {
		testcatalog.Seed(tb, opts.DBPath)
	}
	return waxbin.Open(ctx, opts)
}
