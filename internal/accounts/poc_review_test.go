package accounts

import (
	"errors"
	"testing"
)

// Proofs of concept from the security review, turned into regression tests.

// Squatter signs up (email off) as the address of a staff invite; the invitee registers; squatter's session was admin.
// Now the address is reserved by the invite, so the sign-up is refused, and the invitee registers normally.
func TestPoC_InviteTakeoverKeepsSquatterSession(t *testing.T) {
	s, _ := offService(t)
	owner, _ := mustUser(t, s, "owner@example.com", RoleAdmin)
	inv, err := s.CreateInviteAs(Actor{ID: owner.UserID, Email: owner.Email, Role: StaffOwner}, InviteInput{Role: RoleAdmin, Email: "newstaff@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	_, squatTok, err := s.SignupFrom(ClientInfo{IP: "9.9.9.9"}, validSignup("newstaff@example.com"))
	if !errors.Is(err, ErrEmailTaken) || squatTok != "" {
		t.Fatalf("VULN: squatter signs up as the invited address: %q %v", squatTok, err)
	}
	p, _, err := s.RegisterFrom(ClientInfo{IP: "8.8.8.8"}, RegisterInput{Code: inv.Code, Email: "newstaff@example.com", Password: "another-Strong-pass-123"})
	if err != nil || p.Role != RoleAdmin {
		t.Fatalf("invitee: %+v %v", p, err)
	}
}

// Open invite (no email) holder takes over an email-off self sign-up.
func TestPoC_OpenInviteTakesOverEmailOffAccount(t *testing.T) {
	s, _ := offService(t)
	_, victimTok, _ := s.SignupFrom(ClientInfo{IP: "1.1.1.1"}, validSignup("victim@example.com"))
	inv, _ := s.CreateInvite(0, RoleUser)
	_, _, err := s.RegisterFrom(ClientInfo{IP: "2.2.2.2"}, RegisterInput{Code: inv.Code, Email: "victim@example.com", Password: "attacker-Strong-pass-1"})
	if !errors.Is(err, ErrEmailTaken) {
		t.Errorf("VULN: an open invite takes over a live email-off account: %v", err)
	}
	if _, vok, _ := s.AuthenticateSession(victimTok); !vok {
		t.Error("victim session ended")
	}
}
