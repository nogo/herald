package webhook

import (
	"crypto/sha256"
	"sync"
)

// replayWindow is how many recent deliveries are remembered. GitHub sends
// each delivery once; a signed body seen again is a replay, by an attacker
// who captured it or by a redelivery from GitHub's settings page.
const replayWindow = 1024

// seenBodies remembers the digests of the last replayWindow signed bodies.
// Its memory is fixed: a ring of digests and a set over the same digests.
type seenBodies struct {
	mu   sync.Mutex // guards ring, next and set
	ring [replayWindow][sha256.Size]byte
	next int
	set  map[[sha256.Size]byte]struct{}
}

// firstTime records body and reports whether it was not seen before.
func (s *seenBodies) firstTime(body []byte) bool {
	d := sha256.Sum256(body)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.set == nil {
		s.set = make(map[[sha256.Size]byte]struct{}, replayWindow)
	}
	if _, ok := s.set[d]; ok {
		return false
	}
	if len(s.set) == replayWindow {
		delete(s.set, s.ring[s.next])
	}
	s.ring[s.next] = d
	s.next = (s.next + 1) % replayWindow
	s.set[d] = struct{}{}
	return true
}
