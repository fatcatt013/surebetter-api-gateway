package accounts

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSettings_ReadUpdateAndTerms(t *testing.T) {
	s, clk, _ := newTestService(t)
	api := newAPI(t, s)
	_, owner := staffUser(t, s, "owner@example.com", StaffOwner)
	_, admin := staffUser(t, s, "admin@example.com", StaffAdmin)
	if code, _ := api.call(newClient(), "GET", "/api/admin/settings", nil, admin); code != 403 {
		t.Fatalf("admin on settings: %d", code)
	}
	code, b := api.call(newClient(), "GET", "/api/admin/settings", nil, owner)
	var got AdminSettings
	if code != 200 || json.Unmarshal(b, &got) != nil || got.SignupMode != "invite_only" || got.GraceDays != 5 || len(got.Require2FA) != 0 {
		t.Fatalf("defaults: %d %s", code, b)
	}
	for field, body := range map[string]map[string]any{
		"signup_mode": {"signup_mode": "anyone"},
		"grace_days":  {"grace_days": 31},
		"require_2fa": {"require_2fa": []string{"owner", "boss"}},
	} {
		if code, b := api.call(newClient(), "PUT", "/api/admin/settings", body, owner); code != 400 || obj(t, b)["field"] != field {
			t.Errorf("%s: %d %s", field, code, b)
		}
	}
	code, b = api.call(newClient(), "PUT", "/api/admin/settings", map[string]any{"grace_days": 2, "require_2fa": []string{"support", "owner", "owner"}}, owner)
	if code != 200 || json.Unmarshal(b, &got) != nil || got.GraceDays != 2 || fmt.Sprint(got.Require2FA) != "[owner support]" || got.SignupMode != "invite_only" {
		t.Fatalf("update: %d %s", code, b)
	}
	if g, _ := s.grace(s.db); g != 48*time.Hour {
		t.Fatalf("grace now %v", g)
	}
	clk.advance(time.Minute)
	if code, b := api.call(newClient(), "POST", "/api/admin/terms-versions", map[string]any{"kind": "terms", "version": "2027-01", "url": "/legal/terms-2027-01"}, owner); code != 201 || obj(t, b)["version"] != "2027-01" {
		t.Fatalf("terms: %d %s", code, b)
	}
	if code, b := api.call(newClient(), "POST", "/api/admin/terms-versions", map[string]any{"kind": "terms", "version": "2027-01"}, owner); code != 409 {
		t.Fatalf("same version: %d %s", code, b)
	}
	if code, b := api.call(newClient(), "POST", "/api/admin/terms-versions", map[string]any{"kind": "cookies", "version": "1"}, owner); code != 400 || obj(t, b)["field"] != "kind" {
		t.Fatalf("bad kind: %d %s", code, b)
	}
	if got := staffAudit(t, s); got != "owner@example.com:settings.updated:Grace period:5 → 2 days:185.62.40.xx | "+
		"owner@example.com:settings.updated:Require 2FA:none → owner, support:185.62.40.xx | "+
		"owner@example.com:terms.published:Terms:2027-01:185.62.40.xx" {
		t.Fatalf("audit: %s", got)
	}
}

func TestSettings_TermsURLMustBeSafe(t *testing.T) {
	s, _, _ := newTestService(t)
	api := newAPI(t, s)
	_, owner := staffUser(t, s, "owner@example.com", StaffOwner)
	for i, c := range []struct {
		url  string
		want int
	}{
		{"//evil.example/x", 400}, {"javascript:alert(1)", 400}, {"http://x", 400}, {`/a\b`, 400}, {`https://example.com\x`, 400},
		{"https://", 400}, {"/terms/v2", 201}, {"https://example.com/t", 201}, {"", 201},
	} {
		code, b := api.call(newClient(), "POST", "/api/admin/terms-versions", map[string]any{"kind": "terms", "version": fmt.Sprint("v", i), "url": c.url}, owner)
		if code != c.want {
			t.Errorf("url %q: %d %s, want %d", c.url, code, b, c.want)
		}
	}
	// 20 multi-byte characters are 20 characters.
	if code, b := api.call(newClient(), "POST", "/api/admin/terms-versions", map[string]any{"kind": "terms", "version": strings.Repeat("é", 20)}, owner); code != 201 {
		t.Errorf("20 runes: %d %s", code, b)
	}
	if code, _ := api.call(newClient(), "POST", "/api/admin/terms-versions", map[string]any{"kind": "terms", "version": strings.Repeat("é", 21)}, owner); code != 400 {
		t.Errorf("21 runes: %d", code)
	}
}

func TestSettings_TermsListMarksTheCurrentVersion(t *testing.T) {
	s, clk, _ := newTestService(t)
	a := Actor{Email: "o@example.com", Role: StaffOwner}
	for _, v := range [][2]string{{"terms", "1"}, {"privacy", "1"}} {
		if _, err := s.PublishTerms(a, v[0], v[1], ""); err != nil {
			t.Fatal(err)
		}
	}
	clk.advance(time.Minute)
	s.PublishTerms(a, "terms", "2", "")
	st, err := s.Settings()
	if err != nil {
		t.Fatal(err)
	}
	cur := map[string]bool{}
	for _, v := range st.TermsVersions {
		cur[v.Kind+v.Version] = v.Current
	}
	if !cur["terms2"] || cur["terms1"] || !cur["privacy1"] {
		t.Fatalf("current: %v", cur)
	}
	b, _ := json.Marshal(st.TermsVersions[0])
	if !strings.Contains(string(b), `"current":true`) {
		t.Fatalf("json: %s", b)
	}
}
