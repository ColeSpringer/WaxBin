package podcast

import (
	"time"

	"github.com/colespringer/waxbin/model"
)

// SetClock replaces the service's clock for the external test package, so a test can
// pin the fetch time a sync records rather than compare it against a wall clock that
// may not have moved.
func SetClock(s *Service, now func() time.Time) { s.now = now }

// DownloadWaiters is how many callers wait for an episode's running download, 0 when none
// runs.
func DownloadWaiters(s *Service, episode model.PID) int {
	s.downloads.mu.Lock()
	defer s.downloads.mu.Unlock()
	if d := s.downloads.running[episode]; d != nil {
		return d.waiting
	}
	return 0
}
