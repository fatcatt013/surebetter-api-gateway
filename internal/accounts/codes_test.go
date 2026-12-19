package accounts

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
)

// wrongCode is a 6-digit code that is not right.
func wrongCode(right string) string {
	if right == "000000" {
		return "111111"
	}
	return "000000"
}

// I1: the attempts limit holds under parallel guesses: at most 5 comparisons on one code, each from its own IP.
func TestVerify_ParallelWrongGuessesSpendAtMostFiveAttempts(t *testing.T) {
	s, _, _ := newTestService(t)
	openSignups(t, s)
	if _, err := s.Signup("1.1.1.1", validSignup("p@example.com")); err != nil {
		t.Fatal(err)
	}
	code := lastCode(t, s, "p@example.com")
	var wrongs atomic.Int64
	parallel(300, func(i int) {
		_, _, err := s.VerifyEmail(ClientInfo{IP: fmt.Sprintf("10.%d.%d.1", i/200, i%200)}, "p@example.com", wrongCode(code), testPassword)
		var cw *CodeWrongError
		if errors.As(err, &cw) {
			wrongs.Add(1)
		}
	})
	var attempts int
	if err := s.db.QueryRow(`SELECT attempts FROM email_codes ORDER BY id DESC LIMIT 1`).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != codeAttempts || wrongs.Load() != codeAttempts-1 {
		t.Fatalf("300 parallel wrong guesses: %d attempts counted, %d answered code_wrong (want 5 and 4)", attempts, wrongs.Load())
	}
	if _, _, err := s.VerifyEmail(ClientInfo{IP: "9.9.9.9"}, "p@example.com", code, testPassword); !errors.Is(err, ErrCodeLocked) {
		t.Fatalf("the right code after the guesses: %v", err)
	}
}

// I1: the per-IP limit counts each attempt before the work, so parallel requests from one IP get at most 20 through.
func TestVerify_ParallelRequestsFromOneIPStopAtTwenty(t *testing.T) {
	s, _, _ := newTestService(t)
	var through atomic.Int64
	parallel(200, func(i int) {
		_, _, err := s.VerifyEmail(ClientInfo{IP: "7.7.7.7"}, fmt.Sprintf("n%d@example.com", i), "123456", testPassword)
		var locked *LockedError
		if !errors.As(err, &locked) {
			through.Add(1)
		}
	})
	if n := through.Load(); n > 20 {
		t.Fatalf("200 parallel verifies from one IP: %d got past the limit, want at most 20", n)
	}
}

// I1: email-change codes share the attempts limit: parallel wrong guesses spend at most 5 attempts.
func TestChangeEmailVerify_ParallelWrongGuessesSpendAtMostFiveAttempts(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "old@example.com", RoleUser)
	if _, err := s.ChangeEmailStart(p, "9.9.9.9", "new@example.com", testPassword); err != nil {
		t.Fatal(err)
	}
	code := lastCode(t, s, "new@example.com")
	parallel(300, func(i int) {
		s.ChangeEmailVerify(p, fmt.Sprintf("10.%d.%d.1", i/200, i%200), wrongCode(code))
	})
	var attempts int
	if err := s.db.QueryRow(`SELECT attempts FROM email_codes ORDER BY id DESC LIMIT 1`).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != codeAttempts {
		t.Fatalf("300 parallel wrong guesses counted %d attempts, want 5", attempts)
	}
	if _, err := s.ChangeEmailVerify(p, "9.9.9.8", code); !errors.Is(err, ErrCodeLocked) {
		t.Fatalf("the right code after the guesses: %v", err)
	}
}
