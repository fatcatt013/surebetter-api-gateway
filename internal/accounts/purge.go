package accounts

// txExec is what the purge helpers need from a transaction.
type txExec = rowsQuerier

// purged is what purgeAccess ended: the ids whose sockets must close once the transaction has committed.
type purged struct {
	userID   int64
	sessions []int64
	codes    []int64
}

// purgeOpts says how far purgeAccess goes.
type purgeOpts struct {
	exceptSession int64 // a session that stays (0 = none)
	secrets       bool  // also delete the bot logins, proxies and recordings (they belong to the old holder)
}

// purgeAccess ends userID's access inside q: its sessions (except o.exceptSession), extension and bot codes (revoked,
// the code text dropped), its Telegram link and, with o.secrets, its bot logins, window proxies, proxies and
// recordings. Call s.closePurged after the commit.
func (s *Service) purgeAccess(q txExec, userID, now int64, o purgeOpts) (purged, error) {
	pu := purged{userID: userID}
	var err error
	if pu.sessions, err = returningIDs(q, `DELETE FROM sessions WHERE user_id = ? AND id <> ? RETURNING id`, userID, o.exceptSession); err != nil {
		return pu, err
	}
	if pu.codes, err = returningIDs(q, `UPDATE extension_codes SET revoked_at = ?, code_enc = NULL WHERE user_id = ? AND revoked_at IS NULL
		RETURNING id`, now, userID); err != nil {
		return pu, err
	}
	stmts := []string{`DELETE FROM telegram_links WHERE user_id = ?`}
	if o.secrets {
		stmts = append(stmts,
			`DELETE FROM bot_logins WHERE user_id = ?`,
			`DELETE FROM bot_window_proxies WHERE user_id = ?`, // before the proxies they reference
			`DELETE FROM bot_proxies WHERE user_id = ?`,
			`DELETE FROM bot_recordings WHERE user_id = ?`)
	}
	for _, st := range stmts {
		if _, err := q.Exec(st, userID); err != nil {
			return pu, err
		}
	}
	return pu, nil
}

// closePurged, after the commit: ws tickets void, the revoked codes' sockets close, and the user's sockets close (all
// of them when allSockets, else only those of the ended sessions).
func (s *Service) closePurged(pu purged, allSockets bool) {
	s.tickets.revokeUser(pu.userID)
	for _, id := range pu.codes {
		s.conns.CloseCode(id)
	}
	if allSockets {
		s.conns.CloseUser(pu.userID)
		return
	}
	for _, id := range pu.sessions {
		s.conns.CloseSession(id)
	}
}
