package main

import (
	"net/http"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// botGate requires the bots entitlement on /api/me/bot* for everything the app does there (session) and for an
// extension code. A bot code passes without it: the deployed agent posts its status, events, results, logs and
// late-cashout checks, and on a 403 it forgets its code and drops unsent order events, losing the results of real
// bets. The gate against new orders is the pause (planPause), not a refusal of the agent. A request without a valid
// credential passes untouched, so the routes keep their own 401 / session_required / bot_code_required.
func botGate(acc *accounts.Service, next http.Handler) http.Handler {
	return acc.RequireEntitlementExceptBotCode(accounts.EntBots, next)
}
