package main

import "github.com/rs/zerolog/log"

// planPauseReason is the pause reason when the account's plan no longer includes bots.
const planPauseReason = "Plan ended"

// planPause pauses userID's bots because their plan lost the bots entitlement: today's pause (pauseLocked: waiting
// orders end, each protocol-2 agent gets {"type":"pause","id"}), unless they are paused already. The owner resumes by
// hand once the plan includes bots again. Call it without b.mu (connRegistry.AccessChanged, before the bot sockets
// close).
func (b *botHub) planPause(userID int64) {
	if err := b.loadSettings(userID); err != nil {
		log.Error().Err(err).Int64("user", userID).Msg("plan pause: bot settings unreadable; the pause is kept in memory")
	}
	b.mu.Lock()
	fx := &effects{}
	if st, ok := b.settings[userID]; !ok || !st.Paused {
		b.pauseLocked(userID, planPauseReason, fx)
	}
	b.release(fx)
}
