package accounts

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
