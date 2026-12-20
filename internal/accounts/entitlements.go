package accounts

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

// Entitlements is a set of entitlement keys (spec "Entitlements and enforcement"), one bit each. The plan of the
// account's current subscription carries them while its state is entitled. The two arb bits are also cmd/gateway's
// feed classes (prematch 1, live 2).
type Entitlements uint8

const (
	EntArbsPrematch Entitlements = 1 << iota
	EntArbsLive
	EntValueBets
	EntExtension
	EntTelegramAlerts
	EntBots
	EntStatistics

	EntAll = EntArbsPrematch | EntArbsLive | EntValueBets | EntExtension | EntTelegramAlerts | EntBots | EntStatistics
)

// entitlementKeys is every key in display order (the mockup's plan cards); plan_entitlements' CHECK lists the same.
var entitlementKeys = []struct {
	key string
	bit Entitlements
}{
	{"arbs_prematch", EntArbsPrematch}, {"arbs_live", EntArbsLive}, {"value_bets", EntValueBets},
	{"extension", EntExtension}, {"telegram_alerts", EntTelegramAlerts}, {"bots", EntBots}, {"statistics", EntStatistics},
}

// EntitlementOf is a key's bit; false for an unknown key.
func EntitlementOf(key string) (Entitlements, bool) {
	for _, k := range entitlementKeys {
		if k.key == key {
			return k.bit, true
		}
	}
	return 0, false
}

// Has reports whether e holds every bit of need (an empty need always holds).
func (e Entitlements) Has(need Entitlements) bool { return e&need == need }

// Keys lists e's keys in display order; never nil.
func (e Entitlements) Keys() []string {
	out := []string{}
	for _, k := range entitlementKeys {
		if e&k.bit != 0 {
			out = append(out, k.key)
		}
	}
	return out
}

// MarshalJSON writes e as its list of keys (the /api/auth/me "entitlements" array).
func (e Entitlements) MarshalJSON() ([]byte, error) { return json.Marshal(e.Keys()) }

// UnmarshalJSON reads the key list MarshalJSON writes (unknown keys are skipped).
func (e *Entitlements) UnmarshalJSON(b []byte) error {
	var keys []string
	if err := json.Unmarshal(b, &keys); err != nil {
		return err
	}
	*e = parseEntitlements(strings.Join(keys, ","))
	return nil
}

// parseEntitlements reads a comma-separated key list (SQLite group_concat; "" = none). Unknown keys are skipped.
func parseEntitlements(csv string) Entitlements {
	var e Entitlements
	for _, k := range strings.Split(csv, ",") {
		if bit, ok := EntitlementOf(strings.TrimSpace(k)); ok {
			e |= bit
		}
	}
	return e
}

// Subscription states. Stored in subscriptions.state: trialing, active, past_due, free, expired, cancelled. Effective
// only (effectiveState): cancels (a paid subscription whose access ends at cancel_at) and none (no current
// subscription).
const (
	StateTrialing  = "trialing"
	StateActive    = "active"
	StatePastDue   = "past_due"
	StateFree      = "free"
	StateExpired   = "expired"
	StateCancelled = "cancelled"
	StateCancels   = "cancels"
	StateNone      = "none"
)

// DefaultGraceDays is the grace period after a missed renewal while the settings row is missing or unreadable (spec:
// default 5 days, so the feed stays on through FAPI's 5 daily retries).
const DefaultGraceDays = 5

// effectiveState is a current subscription's state at now (Unix ms). Free time ends at its end (NULL = never; cancel_at
// is ignored). A paid subscription (trialing, active, past due) fails closed: without a period end it is expired
// (unless cancel_at is still ahead). Past its period end it is past due for grace, then expired. cancel_at only
// shortens access: while now < cancel_at (and the period end is NULL or ahead) it is "cancels", from cancel_at on it
// is expired, and a period end already passed with cancel_at still ahead falls to the period-end and grace logic.
// Ended states stay as they are; anything unknown is expired.
func effectiveState(stored string, periodEnd, cancelAt sql.NullInt64, now int64, grace time.Duration) string {
	switch stored {
	case StateFree:
		if periodEnd.Valid && now >= periodEnd.Int64 {
			return StateExpired
		}
		return StateFree
	case StateTrialing, StateActive, StatePastDue:
		if cancelAt.Valid {
			if now >= cancelAt.Int64 {
				return StateExpired
			}
			if !periodEnd.Valid || now < periodEnd.Int64 {
				return StateCancels
			}
		}
		if !periodEnd.Valid {
			return StateExpired
		}
		if now < periodEnd.Int64 {
			return stored
		}
		if now < periodEnd.Int64+grace.Milliseconds() {
			return StatePastDue
		}
		return StateExpired
	case StateExpired, StateCancelled:
		return stored
	}
	return StateExpired
}

// entitledState reports whether a subscription in effective state st gives its plan's entitlements: Trialing, Active,
// Cancels <date>, Past due (within grace) or Free.
func entitledState(st string) bool {
	switch st {
	case StateTrialing, StateActive, StateCancels, StatePastDue, StateFree:
		return true
	}
	return false
}

// graceOf reads the grace_days setting (a decimal integer of days, 0-30); anything else
// (missing, negative, above 30 or malformed) → DefaultGraceDays.
func graceOf(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 || n > 30 {
		n = DefaultGraceDays
	}
	return time.Duration(n) * 24 * time.Hour
}

// access reads userID's staff role and active entitlements now, in one query: the current subscription's effective
// state (grace from the grace_days setting) and its plan's keys. An unknown user or no current subscription has none.
func (s *Service) access(q querier, userID int64) (string, Entitlements, error) {
	var staff, state, keys, grace sql.NullString
	var periodEnd, cancelAt sql.NullInt64
	err := q.QueryRow(`SELECT u.staff_role, s.state, s.current_period_end, s.cancel_at,
			(SELECT group_concat(e.key) FROM plan_entitlements e WHERE e.plan_id = s.plan_id),
			(SELECT value FROM settings WHERE key = 'grace_days')
		FROM users u LEFT JOIN subscriptions s ON s.user_id = u.id AND s.ended_at IS NULL
		WHERE u.id = ?`, userID).Scan(&staff, &state, &periodEnd, &cancelAt, &keys, &grace)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	if !state.Valid || !entitledState(effectiveState(state.String, periodEnd, cancelAt, s.nowMs(), s.graceFor(grace.String))) {
		return staff.String, 0, nil
	}
	return staff.String, parseEntitlements(keys.String), nil
}

// Entitlements is userID's active entitlements now.
func (s *Service) Entitlements(userID int64) (Entitlements, error) {
	_, ent, err := s.access(s.db, userID)
	return ent, err
}

// fillAccess sets p's StaffRole and Ent. It reads s.db: never call it while a transaction is open (one connection).
func (s *Service) fillAccess(p *Principal) error {
	staff, ent, err := s.access(s.db, p.UserID)
	if err != nil {
		return err
	}
	p.StaffRole, p.Ent = staff, ent
	return nil
}

// codeAllowed: an extension code authenticates only while its account has the extension entitlement. A bot code always
// authenticates: its surfaces (the bot socket, the remote agent socket, /api/me/bot*) check bots in cmd/gateway, so an
// agent whose account lost bots mid-order can still report what it placed.
func codeAllowed(kind string, ent Entitlements) bool { return kind == KindBot || ent.Has(EntExtension) }

// fillCodeAccess is fillAccess for a code principal: a bot code needs no entitlement, so a failed read is logged and
// the code goes on with none (Ent 0, no staff role); an extension code fails closed as before.
func (s *Service) fillCodeAccess(p *Principal) error {
	err := s.fillAccess(p)
	if err != nil && p.CodeKind == KindBot {
		log.Warn().Err(err).Int64("code", p.CodeID).Msg("bot code access read failed, continuing without entitlements")
		p.StaffRole, p.Ent = "", 0
		return nil
	}
	return err
}
