package accounts

import (
	"fmt"
	"testing"
	"time"
)

// I3: Forgot answers before it looks the email up, so a known and an unknown email take the same time. The hook holds
// the background work until the test releases it.
func TestForgot_AnswersBeforeTheLookup(t *testing.T) {
	s, _, _ := newTestService(t)
	mustUser(t, s, "f@example.com", RoleUser)
	release := make(chan struct{})
	s.bgHook = func() { <-release }
	done := make(chan error, 1)
	go func() { _, err := s.Forgot("7.7.7.7", "f@example.com"); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("Forgot waited for the lookup and the link")
	}
	if n := mailCount(t, s, "f@example.com"); n != 0 {
		close(release)
		t.Fatalf("the link was made before the answer: %d mails", n)
	}
	close(release)
	s.waitBackground()
	if n := mailCount(t, s, "f@example.com"); n != 1 {
		t.Fatalf("after the background work: %d mails", n)
	}
}

// M2: parallel forgots for one account make one link (the per-account limit is checked in the transaction).
func TestForgot_ParallelRequestsMakeOneLink(t *testing.T) {
	s, _, _ := newTestService(t)
	mustUser(t, s, "f@example.com", RoleUser)
	parallel(20, func(i int) { s.Forgot(fmt.Sprintf("7.7.%d.1", i), "f@example.com") })
	s.waitBackground()
	var links int
	s.db.QueryRow(`SELECT COUNT(*) FROM reset_links`).Scan(&links)
	if n := mailCount(t, s, "f@example.com"); n != 1 || links != 1 {
		t.Fatalf("20 parallel forgots: %d mails, %d links (want 1)", n, links)
	}
}
