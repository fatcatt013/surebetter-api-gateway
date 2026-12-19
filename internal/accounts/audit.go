package accounts

import (
	"database/sql"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/rs/zerolog/log"
)

// Audit actor kinds (audit_log.actor_kind).
const (
	ActorStaff   = "staff"
	ActorSystem  = "system"
	ActorWebhook = "webhook"
)

// AuditEntry is one audit_log row to write. The table is insert-only (triggers abort UPDATE and DELETE).
type AuditEntry struct {
	ActorKind   string
	ActorID     int64 // 0 = none (system, webhook)
	ActorEmail  string
	Action      string // dotted key, e.g. subscription.granted (the mockup's audit log shows it under the label)
	TargetKind  string // user, plan, invite, settings, terms
	TargetID    int64  // 0 = none
	TargetLabel string // the customer's email, the plan's name, the setting's label
	Detail      string
	IP          string // masked; staff actions only
}

// writeAudit inserts e at now. q may be a transaction.
func (s *Service) writeAudit(q querier, e AuditEntry) error {
	_, err := q.Exec(`INSERT INTO audit_log (at, actor_kind, actor_id, actor_email, action, target_kind, target_id, target_label, detail, ip)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, s.nowMs(), e.ActorKind, nullID(e.ActorID), e.ActorEmail, e.Action, e.TargetKind,
		nullID(e.TargetID), e.TargetLabel, e.Detail, e.IP)
	return err
}

// Actor is the staff member behind an admin request.
type Actor struct {
	ID    int64
	Email string
	Role  string // staff role
	IP    string // masked (maskIP)
}

// ActorOf is the signed-in staff member of r (behind RequireStaff).
func ActorOf(r *http.Request) Actor {
	p := principal(r)
	return Actor{ID: p.UserID, Email: p.Email, Role: p.StaffRole, IP: maskIP(clientIP(r))}
}

// entry is an audit row of a's action.
func (a Actor) entry(action, targetKind string, targetID int64, label, detail string) AuditEntry {
	return AuditEntry{ActorKind: ActorStaff, ActorID: a.ID, ActorEmail: a.Email, Action: action, TargetKind: targetKind,
		TargetID: targetID, TargetLabel: label, Detail: detail, IP: a.IP}
}

// logAudit writes e on its own, after the action it records succeeded (actions that are not one transaction with
// their audit row); a failure is logged.
func (s *Service) logAudit(e AuditEntry) {
	if err := s.writeAudit(s.db, e); err != nil {
		log.Error().Err(err).Str("action", e.Action).Int64("actor", e.ActorID).Msg("audit row not written")
	}
}

// maskIP keeps an IPv4 address's first three bytes (185.62.40.xx, the mockup's audit log) and an IPv6 address's /48;
// "" when ip is not an address. The full address is never stored.
func maskIP(ip string) string {
	a := net.ParseIP(strings.TrimSpace(ip))
	if a == nil {
		return ""
	}
	if v4 := a.To4(); v4 != nil {
		return fmt.Sprintf("%d.%d.%d.xx", v4[0], v4[1], v4[2])
	}
	return a.Mask(net.CIDRMask(48, 128)).String() + "xx"
}

// AuditRow is one audit_log row as the admin audit log shows it.
type AuditRow struct {
	ID          int64  `json:"id"`
	At          int64  `json:"at"`
	ActorKind   string `json:"actor_kind"` // staff, system, webhook
	ActorID     *int64 `json:"actor_id"`
	ActorEmail  string `json:"actor_email"`
	Action      string `json:"action"`
	TargetKind  string `json:"target_kind"`
	TargetID    *int64 `json:"target_id"`
	TargetLabel string `json:"target_label"`
	Detail      string `json:"detail"`
	IP          string `json:"ip"` // masked
}

// AuditQuery filters the audit log (the mockup's filters). Zero values do not filter.
type AuditQuery struct {
	Actor  string // staff, system, webhook
	Group  string // payments, subscriptions, accounts, plans, settings (auditGroups)
	From   int64  // at >= From (Unix ms)
	To     int64  // at < To
	Q      string // part of the actor's email, action, target or detail (any case)
	Target int64  // rows about this user
	Before int64  // rows with an id below (the previous page's next_before)
	Limit  int    // 1–200, default 50
}

// auditGroups maps the audit log's action filter to action prefixes.
var auditGroups = map[string][]string{
	"payments":      {"payment."},
	"subscriptions": {"subscription."},
	"accounts":      {"user.", "invite.", "note.", "code."},
	"plans":         {"plan.", "coupon."},
	"settings":      {"settings.", "team.", "terms."},
}

// QueryAudit returns the rows matching f, newest first (at most Limit).
func (s *Service) QueryAudit(f AuditQuery) ([]AuditRow, error) {
	rows, _, err := s.QueryAuditPage(f)
	return rows, err
}

// auditWhere is the WHERE clause (without the keyword) and its arguments for f; Before only when withBefore.
func auditWhere(f AuditQuery, withBefore bool) (string, []any, error) {
	where := []string{"1 = 1"}
	var args []any
	if f.Actor != "" {
		if f.Actor != ActorStaff && f.Actor != ActorSystem && f.Actor != ActorWebhook {
			return "", nil, &FieldError{Field: "actor"}
		}
		where, args = append(where, "actor_kind = ?"), append(args, f.Actor)
	}
	if f.Group != "" {
		prefixes, ok := auditGroups[f.Group]
		if !ok {
			return "", nil, &FieldError{Field: "group"}
		}
		var or []string
		for _, p := range prefixes {
			or, args = append(or, "substr(action, 1, ?) = ?"), append(args, len(p), p)
		}
		where = append(where, "("+strings.Join(or, " OR ")+")")
	}
	if f.From > 0 {
		where, args = append(where, "at >= ?"), append(args, f.From)
	}
	if f.To > 0 {
		where, args = append(where, "at < ?"), append(args, f.To)
	}
	if f.Target > 0 {
		where, args = append(where, "target_kind = 'user' AND target_id = ?"), append(args, f.Target)
	}
	if withBefore && f.Before > 0 {
		where, args = append(where, "id < ?"), append(args, f.Before)
	}
	if q := strings.TrimSpace(f.Q); q != "" {
		where = append(where, "instr(lower(actor_email || ' ' || action || ' ' || target_label || ' ' || detail), lower(?)) > 0")
		args = append(args, q)
	}
	if f.From > 0 && f.To > 0 && f.From > f.To {
		return "", nil, &FieldError{Field: "from"}
	}
	return strings.Join(where, " AND "), args, nil
}

// QueryAuditPage is QueryAudit plus nextBefore: the id to pass as Before for the next page, 0 when no further row
// matches (it fetches Limit+1 rows to know).
func (s *Service) QueryAuditPage(f AuditQuery) (rows []AuditRow, nextBefore int64, err error) {
	where, args, err := auditWhere(f, true)
	if err != nil {
		return nil, 0, err
	}
	if f.Limit < 1 || f.Limit > 200 {
		f.Limit = 50
	}
	r, err := s.db.Query(`SELECT id, at, actor_kind, actor_id, actor_email, action, target_kind, target_id, target_label, detail, ip
		FROM audit_log WHERE `+where+` ORDER BY id DESC LIMIT ?`, append(args, f.Limit+1)...)
	if err != nil {
		return nil, 0, err
	}
	defer r.Close()
	out := []AuditRow{}
	for r.Next() {
		var a AuditRow
		var actor, target sql.NullInt64
		if err := r.Scan(&a.ID, &a.At, &a.ActorKind, &actor, &a.ActorEmail, &a.Action, &a.TargetKind, &target,
			&a.TargetLabel, &a.Detail, &a.IP); err != nil {
			return nil, 0, err
		}
		a.ActorID, a.TargetID = nullable(actor), nullable(target)
		out = append(out, a)
	}
	if err := r.Err(); err != nil {
		return nil, 0, err
	}
	if len(out) > f.Limit {
		out = out[:f.Limit]
		nextBefore = out[len(out)-1].ID
	}
	return out, nextBefore, nil
}

// CountAudit is how many rows match f, ignoring Before and Limit (the admin pager's "of N").
func (s *Service) CountAudit(f AuditQuery) (int, error) {
	where, args, err := auditWhere(f, false)
	if err != nil {
		return 0, err
	}
	var n int
	err = s.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE `+where, args...).Scan(&n)
	return n, err
}

// ipKey is the key the per-IP limiter uses: the address itself for IPv4, the /64 for IPv6.
func ipKey(ip string) string {
	a := net.ParseIP(strings.TrimSpace(ip))
	if a == nil || a.To4() != nil {
		return ip
	}
	return a.Mask(net.CIDRMask(64, 128)).String()
}
