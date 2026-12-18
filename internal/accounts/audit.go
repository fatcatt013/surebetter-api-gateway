package accounts

import (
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
