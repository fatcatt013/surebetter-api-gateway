package accounts

import (
	"testing"
	"time"
)

// M-4: shutdown waits for background jobs, bounded.
func TestWaitBackground_IsBounded(t *testing.T) {
	s, _, _ := newTestService(t)
	release := make(chan struct{})
	s.background(func() { <-release })
	if s.WaitBackground(50 * time.Millisecond) {
		t.Fatal("reported done while a job still runs")
	}
	close(release)
	if !s.WaitBackground(5 * time.Second) {
		t.Fatal("did not report done after the job ended")
	}
}
