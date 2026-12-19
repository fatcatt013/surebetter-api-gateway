package accounts

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// errKey is a FieldError's field, else the error's text ("" for nil).
func errKey(err error) string {
	var f *FieldError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &f):
		return "field:" + f.Field
	}
	return err.Error()
}

func TestInvite_CreateWithPlanFreeEmailExpiry(t *testing.T) {
	s, _, _ := newTestService(t)
	a := testActor(t, s)
	live := planID(t, s, "live")
	inv, err := s.CreateInviteAs(a, InviteInput{Email: " Radek.Zeman@Seznam.cz ", PlanID: live, Free: "1m", ExpiresIn: "24h"})
	if err != nil {
		t.Fatal(err)
	}
	if want := s.nowMs() + (24 * time.Hour).Milliseconds(); inv.ExpiresAt != want {
		t.Fatalf("expires_at = %d, want %d", inv.ExpiresAt, want)
	}
	list, err := s.ListInvites()
	if err != nil {
		t.Fatal(err)
	}
	got := list[0] // newest first
	if got.ID != inv.ID || got.Email == nil || *got.Email != "radek.zeman@seznam.cz" || got.PlanID == nil || *got.PlanID != live ||
		got.PlanName != "Live" || got.Free == nil || *got.Free != "1m" {
		t.Fatalf("invite row = %+v", got)
	}
	if want := "admin@example.com:invite.created:radek.zeman@seznam.cz:Live · 1 month free from sign-up:185.62.40.xx"; staffAudit(t, s) != want {
		t.Fatalf("audit = %q, want %q", staffAudit(t, s), want)
	}
}

func TestInvite_CreateDefaults(t *testing.T) {
	s, _, _ := newTestService(t)
	a := testActor(t, s)
	inv, err := s.CreateInviteAs(a, InviteInput{})
	if err != nil {
		t.Fatal(err)
	}
	if want := s.nowMs() + (7 * 24 * time.Hour).Milliseconds(); inv.ExpiresAt != want {
		t.Fatalf("default expiry = %d, want 7 days (%d)", inv.ExpiresAt, want)
	}
	list, _ := s.ListInvites()
	got := list[0]
	if got.Email != nil || got.PlanName != "Pro" || got.Free == nil || *got.Free != "forever" || got.Role != RoleUser {
		t.Fatalf("default invite = %+v", got)
	}
	// A Phase 1 invite (the legacy helper) keeps NULLs and 14 days.
	old, _ := s.CreateInvite(0, RoleUser)
	list, _ = s.ListInvites()
	if list[0].ID != old.ID || list[0].PlanID != nil || list[0].PlanName != "" || list[0].Free != nil || list[0].Email != nil {
		t.Fatalf("legacy invite = %+v", list[0])
	}
	if want := s.nowMs() + InviteTTL.Milliseconds(); old.ExpiresAt != want {
		t.Fatalf("legacy expiry = %d, want %d", old.ExpiresAt, want)
	}
	if want := "admin@example.com:invite.created:User invite:Pro · free without end:185.62.40.xx"; staffAudit(t, s) != want {
		t.Fatalf("audit = %q, want %q", staffAudit(t, s), want)
	}
}

func TestInvite_CreateRefusals(t *testing.T) {
	s, _, _ := newTestService(t)
	a := testActor(t, s)
	prematch := planID(t, s, "prematch")
	if _, err := s.SetPlanArchived(a, prematch, true); err != nil {
		t.Fatal(err)
	}
	for i, c := range []struct {
		in   InviteInput
		want string
	}{
		{InviteInput{Free: "2w"}, "field:free"},
		{InviteInput{ExpiresIn: "1y"}, "field:expires_in"},
		{InviteInput{Email: "not-an-email"}, "field:email"},
		{InviteInput{PlanID: 9999}, "field:plan_id"},
		{InviteInput{PlanID: prematch}, "plan_archived"},
		{InviteInput{Email: "ADMIN@example.com"}, "email_taken"},
		{InviteInput{Role: "boss"}, ErrBadRole.Error()},
		{InviteInput{Role: RoleAdmin}, "forbidden"}, // an Admin may not invite staff (team)
	} {
		if _, err := s.CreateInviteAs(a, c.in); errKey(err) != c.want {
			t.Errorf("case %d %+v: %v, want %s", i, c.in, err, c.want)
		}
	}
	owner := Actor{ID: a.ID, Email: a.Email, Role: StaffOwner, IP: a.IP}
	if _, err := s.CreateInviteAs(owner, InviteInput{Role: RoleAdmin}); err != nil {
		t.Fatalf("owner admin invite: %v", err)
	}
	if n := len(staffAudit(t, s)); n == 0 {
		t.Fatal("the owner's invite was not audited")
	}
}

func TestInvite_HTTPCreate(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	_, owner := staffUser(t, s, "owner@example.com", StaffOwner)
	live := planID(t, s, "live")
	code, b := a.call(newClient(), "POST", "/api/admin/invites", map[string]any{"plan_id": live, "free": "3m", "expires_in": "30d", "email": "x@example.com"}, owner)
	if code != 201 {
		t.Fatalf("create: %d %s", code, b)
	}
	code, b = a.call(newClient(), "POST", "/api/admin/invites", map[string]any{"free": "x"}, owner)
	if code != 400 || obj(t, b)["field"] != "free" {
		t.Fatalf("bad free: %d %s", code, b)
	}
	code, b = a.call(newClient(), "GET", "/api/admin/invites", nil, owner)
	if code != 200 {
		t.Fatalf("list: %d %s", code, b)
	}
	var rows []map[string]any
	if err := json.Unmarshal(b, &rows); err != nil || rows[0]["email"] != "x@example.com" || rows[0]["plan_name"] != "Live" || rows[0]["free"] != "3m" {
		t.Fatalf("list rows: %s", b)
	}
}
