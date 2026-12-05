package webhook

import (
	"strconv"
	"testing"
)

func TestSeenBodies_ForgetsOnlyTheOldest(t *testing.T) {
	var s seenBodies
	for i := range replayWindow {
		if !s.firstTime([]byte(strconv.Itoa(i))) {
			t.Fatalf("body %d reported as seen", i)
		}
	}
	if s.firstTime([]byte("0")) {
		t.Fatal("a body inside the window was not recognised")
	}
	// A seen body is not recorded again, so "0" is still the oldest, and one
	// more body evicts it.
	if !s.firstTime([]byte("new")) {
		t.Fatal("new body reported as seen")
	}
	if !s.firstTime([]byte("0")) {
		t.Fatal("the evicted oldest body is still remembered")
	}
	if len(s.set) != replayWindow {
		t.Fatalf("set holds %d digests, want the bound %d", len(s.set), replayWindow)
	}
}
