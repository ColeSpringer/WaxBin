// Package testcancel cancels a test's work at a point of its own choosing.
package testcancel

import (
	"context"
	"os"
	"testing"
)

// OnceWritten returns a context that is live until the file at path is written, by a replacement
// or in place, and canceled from then on, as a cancel arriving with the write would leave it.
// It is for handing straight to the code under test: a context derived from it is never canceled.
func OnceWritten(tb testing.TB, path string) context.Context {
	tb.Helper()
	was, err := os.Stat(path)
	if err != nil {
		tb.Fatal(err)
	}
	return written{context.Background(), path, was}
}

type written struct {
	context.Context
	path string
	was  os.FileInfo
}

var closed = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

func (c written) Done() <-chan struct{} {
	if c.Err() != nil {
		return closed
	}
	return nil
}

func (c written) Err() error {
	now, err := os.Stat(c.path)
	if err == nil && os.SameFile(now, c.was) && now.Size() == c.was.Size() && now.ModTime().Equal(c.was.ModTime()) {
		return nil
	}
	return context.Canceled
}
