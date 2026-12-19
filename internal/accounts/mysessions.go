package accounts

// MySession is one of the signed-in user's live sessions (Account → Sessions).
type MySession struct {
	ID         int64  `json:"id"`
	Device     string `json:"device"`
	DeviceKind string `json:"device_kind"`
	IP         string `json:"ip"`
	CreatedAt  int64  `json:"created_at"`
	LastSeenAt int64  `json:"last_seen_at"`
	Current    bool   `json:"current"` // the session of this request
}

// MySessions lists p's live sessions, most recently used first.
func (s *Service) MySessions(p Principal) ([]MySession, error) {
	list, err := s.customerSessions(p.UserID)
	if err != nil {
		return nil, err
	}
	out := make([]MySession, 0, len(list))
	for _, c := range list {
		out = append(out, MySession{ID: c.ID, Device: c.Device, DeviceKind: c.DeviceKind, IP: c.IP, CreatedAt: c.CreatedAt,
			LastSeenAt: c.LastSeenAt, Current: c.ID == p.SessionID})
	}
	return out, nil
}

// SignOutSession ends one of p's other sessions and closes its sockets: ErrCurrentSession for p's own (Log out does
// that), ErrNotFound for a session that is not p's.
func (s *Service) SignOutSession(p Principal, id int64) error {
	if id == p.SessionID {
		return ErrCurrentSession
	}
	res, err := s.db.Exec(`DELETE FROM sessions WHERE id = ? AND user_id = ?`, id, p.UserID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	s.conns.CloseSession(id)
	return nil
}

// SignOutOtherSessions ends every session of p's account except p's own, closes their sockets, and returns how many.
func (s *Service) SignOutOtherSessions(p Principal) (int, error) {
	rows, err := s.db.Query(`DELETE FROM sessions WHERE user_id = ? AND id <> ? RETURNING id`, p.UserID, p.SessionID)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		s.conns.CloseSession(id)
	}
	return len(ids), nil
}
