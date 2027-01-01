package waxbin

import (
	"slices"
	"testing"

	"github.com/colespringer/waxbin/model"
)

// TestAPaymentThatCouldNotRunSaysWhy: a write that failed before it came to any file is why each of them
// still owes what it did.
func TestAPaymentThatCouldNotRunSaysWhy(t *testing.T) {
	t.Parallel()
	p := payer{failed: map[model.PID][]WriteBackFailure{}}
	p.note([]model.ItemFileRef{{FilePID: "a"}, {FilePID: "b"}}, &WriteBackError{Failures: []WriteBackFailure{
		{Reason: "write-back could not run"}, {FilePID: "b", Key: "GENRE", Reason: "refused"}}})
	got := []string{p.why("a", "genre").Reason, p.why("b", "genre").Reason, p.why("b", "title").Reason}
	if want := []string{"write-back could not run", "refused", "write-back could not run"}; !slices.Equal(got, want) {
		t.Errorf("reasons = %q, want %q", got, want)
	}
}
