package waxbin

import (
	"context"
	"testing"

	"github.com/colespringer/waxbin/internal/testcatalog"
)

// openSeeded is Open on a seeded catalog where a read-write open would create one, so a
// test does not pay for building the schema. A read-only open, or one a test expects to
// be refused, calls Open itself, since whether a catalog comes to exist is then part of
// what it checks. The facade tests in tests/ have the same helper.
func openSeeded(tb testing.TB, ctx context.Context, opts Options) (*Library, error) {
	tb.Helper()
	if !opts.ReadOnly {
		testcatalog.Seed(tb, opts.DBPath)
	}
	return Open(ctx, opts)
}
