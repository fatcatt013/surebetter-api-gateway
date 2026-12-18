package accounts

import (
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"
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
