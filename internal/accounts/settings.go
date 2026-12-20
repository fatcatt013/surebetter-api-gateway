package accounts

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"
)

// AdminSettings is the admin Settings screen (payment provider settings come in Phase 4).
type AdminSettings struct {
	SignupMode    string           `json:"signup_mode"` // open, invite_only (open since 2026-12-20; the default stays invite_only)
	GraceDays     int              `json:"grace_days"`  // past due → expired after this many days
	Require2FA    []string         `json:"require_2fa"` // staff roles that must use 2FA (Phase 5)
	TermsVersions []TermsVersion   `json:"terms_versions"`
	Billing       *BillingSettings `json:"billing"` // the payment card (Settings() fills it; nil on the transaction read)
}

// TermsVersion is one published version of the terms, privacy notice or withdrawal form.
type TermsVersion struct {
	ID          int64  `json:"id"`
	Kind        string `json:"kind"`
	Version     string `json:"version"`
	URL         string `json:"url"`
	PublishedAt int64  `json:"published_at"`
	Current     bool   `json:"current"` // the newest version of its kind (list only)
}

// SettingsInput changes the settings present (null or absent = unchanged).
type SettingsInput struct {
	SignupMode *string   `json:"signup_mode"`
	GraceDays  *int      `json:"grace_days"`
	Require2FA *[]string `json:"require_2fa"`
}

// Settings reads the settings (defaults for missing rows) and the terms versions, newest first.
func (s *Service) Settings() (AdminSettings, error) {
	out, err := s.readSettings(s.db)
	if err != nil {
		return out, err
	}
	out.Billing, err = s.billingSettings(s.db)
	return out, err
}

// settingsQuerier is what readSettings needs: a connection or a transaction.
type settingsQuerier interface {
	querier
	Query(query string, args ...any) (*sql.Rows, error)
}

func (s *Service) readSettings(q settingsQuerier) (AdminSettings, error) {
	out := AdminSettings{SignupMode: "invite_only", GraceDays: DefaultGraceDays, Require2FA: []string{}, TermsVersions: []TermsVersion{}}
	rows, err := q.Query(`SELECT key, value FROM settings`)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			rows.Close()
			return out, err
		}
		switch key {
		case "signup_mode":
			json.Unmarshal([]byte(value), &out.SignupMode)
		case "grace_days":
			json.Unmarshal([]byte(value), &out.GraceDays)
		case "require_2fa":
			json.Unmarshal([]byte(value), &out.Require2FA)
		}
	}
	if err := rows.Close(); err != nil {
		return out, err
	}
	rows, err = q.Query(`SELECT id, kind, version, url, published_at FROM terms_versions ORDER BY published_at DESC, id DESC`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	seenKind := map[string]bool{}
	for rows.Next() {
		var v TermsVersion
		if err := rows.Scan(&v.ID, &v.Kind, &v.Version, &v.URL, &v.PublishedAt); err != nil {
			return out, err
		}
		if !seenKind[v.Kind] { // newest published_at first, ties highest id: the first of a kind is current
			seenKind[v.Kind], v.Current = true, true
		}
		out.TermsVersions = append(out.TermsVersions, v)
	}
	return out, rows.Err()
}

// orderedRoles keeps the staff roles of in once, in role order; false for an unknown role.
func orderedRoles(in []string) ([]string, bool) {
	seen := map[string]bool{}
	for _, r := range in {
		if !validStaffRole(r) {
			return nil, false
		}
		seen[r] = true
	}
	out := []string{}
	for _, r := range []string{StaffOwner, StaffAdmin, StaffSupport} {
		if seen[r] {
			out = append(out, r)
		}
	}
	return out, true
}

func listLabel(v []string) string {
	if len(v) == 0 {
		return "none"
	}
	return strings.Join(v, ", ")
}

// UpdateSettings writes the settings in changes, one audit row per changed setting (settings.updated).
func (s *Service) UpdateSettings(a Actor, in SettingsInput) (AdminSettings, error) {
	defer s.clearPublicPlans()
	tx, err := s.db.Begin()
	if err != nil {
		return AdminSettings{}, err
	}
	defer tx.Rollback()
	cur, err := s.readSettings(tx)
	if err != nil {
		return cur, err
	}
	type change struct {
		key, label, detail string
		value              any
	}
	var changes []change
	if in.SignupMode != nil {
		if *in.SignupMode != "open" && *in.SignupMode != "invite_only" {
			return cur, &FieldError{Field: "signup_mode"}
		}
		if *in.SignupMode != cur.SignupMode {
			changes = append(changes, change{"signup_mode", "Sign-ups", cur.SignupMode + " → " + *in.SignupMode, *in.SignupMode})
		}
	}
	if in.GraceDays != nil {
		if *in.GraceDays < 0 || *in.GraceDays > 30 {
			return cur, &FieldError{Field: "grace_days"}
		}
		if *in.GraceDays != cur.GraceDays {
			changes = append(changes, change{"grace_days", "Grace period", fmt.Sprintf("%d → %d days", cur.GraceDays, *in.GraceDays), *in.GraceDays})
		}
	}
	if in.Require2FA != nil {
		roles, ok := orderedRoles(*in.Require2FA)
		if !ok {
			return cur, &FieldError{Field: "require_2fa"}
		}
		if listLabel(roles) != listLabel(cur.Require2FA) {
			changes = append(changes, change{"require_2fa", "Require 2FA", listLabel(cur.Require2FA) + " → " + listLabel(roles), roles})
		}
	}
	for _, c := range changes {
		b, err := json.Marshal(c.value)
		if err != nil {
			return cur, err
		}
		if _, err := tx.Exec(`INSERT INTO settings (key, value, updated_at, updated_by) VALUES (?, ?, ?, ?)
			ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
			c.key, string(b), s.nowMs(), a.ID); err != nil {
			return cur, err
		}
		if err := s.writeAudit(tx, a.entry("settings.updated", "settings", 0, c.label, c.detail)); err != nil {
			return cur, err
		}
	}
	if err := tx.Commit(); err != nil {
		return cur, err
	}
	return s.Settings()
}

var termsLabels = map[string]string{"terms": "Terms", "privacy": "Privacy notice", "withdrawal": "Withdrawal form"}

// PublishTerms records a new version of a legal document (kind terms, privacy, withdrawal; version 1–20 characters;
// url "" or an https:// or site path), audited (terms.published). ErrVersionExists for a version already recorded.
func (s *Service) PublishTerms(a Actor, kind, version, url string) (TermsVersion, error) {
	defer s.clearPublicPlans()
	label, ok := termsLabels[kind]
	if !ok {
		return TermsVersion{}, &FieldError{Field: "kind"}
	}
	version, url = strings.TrimSpace(version), strings.TrimSpace(url)
	if version == "" || utf8.RuneCountInString(version) > 20 {
		return TermsVersion{}, &FieldError{Field: "version"}
	}
	if !safeTermsURL(url) {
		return TermsVersion{}, &FieldError{Field: "url"}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return TermsVersion{}, err
	}
	defer tx.Rollback()
	now := s.nowMs()
	res, err := tx.Exec(`INSERT INTO terms_versions (kind, version, url, published_at) VALUES (?, ?, ?, ?)`, kind, version, url, now)
	if isUnique(err) {
		return TermsVersion{}, ErrVersionExists
	}
	if err != nil {
		return TermsVersion{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return TermsVersion{}, err
	}
	if err := s.writeAudit(tx, a.entry("terms.published", "terms", id, label, version)); err != nil {
		return TermsVersion{}, err
	}
	if err := tx.Commit(); err != nil {
		return TermsVersion{}, err
	}
	return TermsVersion{ID: id, Kind: kind, Version: version, URL: url, PublishedAt: now}, nil
}

// safeTermsURL accepts "", an https URL with a host, or a site path (one leading "/", not "//", no backslash).
func safeTermsURL(raw string) bool {
	if raw == "" {
		return true
	}
	if len(raw) > 300 || strings.Contains(raw, `\`) || strings.HasPrefix(raw, "//") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme == "" {
		return u.Host == "" && strings.HasPrefix(raw, "/")
	}
	return u.Scheme == "https" && u.Host != ""
}
