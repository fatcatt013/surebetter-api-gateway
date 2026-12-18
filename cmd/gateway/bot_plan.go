package main

import "github.com/rs/zerolog/log"

// planPauseReason is the pause reason when the account's plan no longer includes bots.
const planPauseReason = "Plan ended"

// planPause pauses userID's bots because their plan has no bots entitlement: today's pause (pauseLocked: the setting
// saved, waiting orders end, each protocol-2 agent gets {"type":"pause","id"}; an agent connecting later gets it on its
// first protocol-2 status), whether or not an agent is connected. Only a user with a bot code (a user without one has
// no agent to stop), and only once: a user paused already, also in memory while the settings are unreadable
// (memPause), is left as is, so repeated plan changes never mint new pause ids. The agent's sockets stay open
// (architecture note 7: it must keep reporting what it placed). The owner resumes by hand once the plan includes bots
// again. Call it without b.mu (connRegistry.AccessChanged).
func (b *botHub) planPause(userID int64) {
	if b.acc != nil {
		has, err := b.acc.HasBotCode(userID)
		switch {
		case err != nil: // an agent may be running: pause rather than leave it betting
			log.Error().Err(err).Int64("user", userID).Msg("plan pause: bot codes unreadable; pausing anyway")
		case !has:
			return
		}
	}
	if err := b.loadSettings(userID); err != nil {
		log.Error().Err(err).Int64("user", userID).Msg("plan pause: bot settings unreadable; the pause is kept in memory")
	}
	b.mu.Lock()
	fx := &effects{}
	if !b.settingsLocked(userID).Paused { // the cached settings, else the in-memory pause (memPause)
		b.pauseLocked(userID, planPauseReason, fx)
		log.Info().Int64("user", userID).Msg("bot pause applied (plan without bots)")
	}
	b.release(fx)
}
