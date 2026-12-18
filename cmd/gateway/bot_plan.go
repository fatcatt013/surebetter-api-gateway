package main

import "github.com/rs/zerolog/log"

// planPauseReason is the pause reason when the account's plan no longer includes bots.
const planPauseReason = "Plan ended"

// planPause pauses userID's bots because their plan has no bots entitlement, whether or not an agent is connected. It
// is a quiet pause (pauseLocked with planPauseReason, quietPause): the setting is saved, waiting orders end, the app
// is told and new orders (app and auto) are refused, but no {"type":"pause"} goes to the agents, neither now nor on a
// socket's first protocol-2 status while this pause lasts (decided from the stored reason, so also after a gateway
// restart): what already runs at an agent, orders past the gateway and a protocol-13 standalone late cashout, finishes
// (owner 2026-12-18). Only a user with a bot code (a user without one has no agent), and only once: a user paused
// already (any reason; a loud pause stays loud), also in memory while the settings are unreadable (memPause), is left
// as is. The agent's sockets stay open (architecture note 7: it must keep reporting what it placed). A manual pause
// over it is today's pause (sent, re-sent); the owner resumes by hand once the plan includes bots again. Call it
// without b.mu (connRegistry.AccessChanged).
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
