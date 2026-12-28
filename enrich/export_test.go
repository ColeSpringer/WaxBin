package enrich

import "time"

// SetBusyPatience replaces how long one lookup goes on asking a busy MusicBrainz, so a test of
// one that never answers does not wait it out.
func SetBusyPatience(s *Service, d time.Duration) { s.mb.patience = d }

// SetLookupTime replaces how long one provider has to answer.
func SetLookupTime(s *Service, d time.Duration) { s.lookupTime = d }
