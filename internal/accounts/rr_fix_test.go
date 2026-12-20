package accounts

import "testing"

// R1: "Add team member" never promotes an account whose email was never proven (a squatter's session would turn staff).
func TestRR_AddTeamMemberRefusesUnverified(t *testing.T) {
	s, _ := offService(t)
	_, tok, err := s.SignupFrom(ClientInfo{IP: "9.9.9.9"}, validSignup("jan@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	owner, _ := mustUser(t, s, "owner@example.com", RoleAdmin)
	if _, err := s.AddTeamMember(Actor{ID: owner.UserID, Email: owner.Email, Role: StaffOwner}, "jan@example.com", StaffAdmin); err != ErrUserUnverified {
		t.Fatalf("add: %v, want user_unverified", err)
	}
	if p, ok, _ := s.AuthenticateSession(tok); !ok || p.StaffRole != "" {
		t.Fatalf("session ok=%v staff=%q", ok, p.StaffRole)
	}
}

// R2: a staff reset of an unverified account (the rescue of a squatted address) ends the old holder's codes and secrets.
func TestRR_StaffResetOfUnverifiedPurges(t *testing.T) {
	s, _ := offService(t)
	if _, _, err := s.SignupFrom(ClientInfo{IP: "9.9.9.9"}, validSignup("victim@example.com")); err != nil {
		t.Fatal(err)
	}
	uid := mustUserID(t, s, "victim@example.com")
	seedSecrets(t, s, uid, "victim@example.com")
	bc, err := s.CreateCode(uid, "agent", KindBot)
	if err != nil {
		t.Fatal(err)
	}
	owner, _ := mustUser(t, s, "owner@example.com", RoleAdmin)
	r, err := s.CreateReset(owner.UserID, uid)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ResetPassword("1.2.3.4", r.Code, "rescued-Strong-pass-1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.AuthenticateCode(bc.Code); ok {
		t.Error("old bot code still authenticates")
	}
	for name, q := range map[string]string{
		"bot logins": `SELECT COUNT(*) FROM bot_logins WHERE user_id = ?`,
		"proxies":    `SELECT COUNT(*) FROM bot_proxies WHERE user_id = ?`,
		"telegram":   `SELECT COUNT(*) FROM telegram_links WHERE user_id = ?`,
	} {
		if n := countRows(t, s, q, uid); n != 0 {
			t.Errorf("%s left %d", name, n)
		}
	}
}

// A staff reset of a verified account keeps its codes (unchanged behaviour).
func TestRR_StaffResetOfVerifiedKeepsCodes(t *testing.T) {
	s, _ := offService(t)
	u, _ := mustUser(t, s, "member@example.com", RoleUser)
	bc, err := s.CreateCode(u.UserID, "agent", KindBot)
	if err != nil {
		t.Fatal(err)
	}
	owner, _ := mustUser(t, s, "owner@example.com", RoleAdmin)
	r, err := s.CreateReset(owner.UserID, u.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ResetPassword("1.2.3.4", r.Code, "rescued-Strong-pass-1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.AuthenticateCode(bc.Code); !ok {
		t.Error("verified account's bot code revoked")
	}
}
