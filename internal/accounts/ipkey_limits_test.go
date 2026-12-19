package accounts

import (
	"errors"
	"fmt"
	"testing"
)

// I-1: the per-IP limiters key on ipKey (the /64 for IPv6), so rotating addresses inside one /64 does not get past them.
func TestIPLimits_RotatingInsideASlash64StillCounts(t *testing.T) {
	v6 := func(i int) string { return fmt.Sprintf("2001:db8:1:1::%x", i+1) }
	var locked *LockedError

	s, _, _ := newTestService(t)
	for i := 0; i < 10; i++ {
		if _, err := s.Forgot(v6(i), fmt.Sprintf("f%d@example.com", i)); err != nil {
			t.Fatalf("forgot %d: %v", i, err)
		}
	}
	if _, err := s.Forgot(v6(10), "f10@example.com"); !errors.As(err, &locked) {
		t.Fatalf("forgot from an 11th address in the /64: %v", err)
	}

	s, _, _ = newTestService(t)
	openSignups(t, s)
	for i := 0; i < 10; i++ {
		if _, err := s.Signup(v6(i), validSignup(fmt.Sprintf("s%d@example.com", i))); err != nil {
			t.Fatalf("signup %d: %v", i, err)
		}
	}
	if _, err := s.Signup(v6(10), validSignup("s10@example.com")); !errors.As(err, &locked) {
		t.Fatalf("signup from an 11th address in the /64: %v", err)
	}

	s, _, _ = newTestService(t)
	for i := 0; i < 20; i++ {
		if _, err := s.ResendCode(v6(i), "nobody@example.com"); err != nil {
			t.Fatalf("resend %d: %v", i, err)
		}
	}
	if _, err := s.ResendCode(v6(20), "nobody@example.com"); !errors.As(err, &locked) {
		t.Fatalf("resend from a 21st address in the /64: %v", err)
	}

	s, _, _ = newTestService(t)
	for i := 0; i < 20; i++ {
		s.VerifyEmail(ClientInfo{IP: v6(i)}, "nobody@example.com", "000000", "x")
	}
	if _, _, err := s.VerifyEmail(ClientInfo{IP: v6(20)}, "nobody@example.com", "000000", "x"); !errors.As(err, &locked) {
		t.Fatalf("verify from a 21st address in the /64: %v", err)
	}

	s, _, _ = newTestService(t)
	p, _ := mustUser(t, s, "ce@example.com", RoleUser)
	for i := 0; i < 20; i++ {
		s.ChangeEmailVerify(p, v6(i), "000000")
	}
	if _, err := s.ChangeEmailVerify(p, v6(20), "000000"); !errors.As(err, &locked) {
		t.Fatalf("change-email verify from a 21st address in the /64: %v", err)
	}
}
