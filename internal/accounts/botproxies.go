package accounts

import (
	"database/sql"
	"errors"
)

// BotProxyRow is one of a user's named upstream proxies (bot_proxies, migration 18). Secret is nil without a login,
// else nonce ‖ AES-256-GCM of the user name and password, sealed by cmd/gateway with the key KeyID for this row's id;
// this package never sees them in clear. UserTag is the masked user name ("ja…ak"; "" = no login). CheckOK is nil
// when never checked. RevealsDay is the Prague day (YYYY-MM-DD) Reveals counts. Times are Unix ms.
type BotProxyRow struct {
	ID         int64
	UserID     int64
	Name       string
	Type       string
	Host       string
	Port       int
	Secret     []byte
	KeyID      string
	UserTag    string
	UpdatedAt  int64
	CheckOK    *bool
	CheckMs    int64
	CheckIP    string
	CheckError string
	CheckAt    int64
	RevealsDay string
	Reveals    int
}

// ProxyUse is one window assigned to a proxy: the agent (bot code) and its window id.
type ProxyUse struct {
	CodeID   int64
	WindowID string
}

// WindowProxy is one assignment of a code: the window and its proxy.
type WindowProxy struct {
	WindowID string
	Proxy    BotProxyRow
}

// ProxyCheck is a check result an agent posted.
type ProxyCheck struct {
	OK    bool
	Ms    int64
	IP    string
	Error string
	At    int64
}

// MaxBotProxies is how many proxies one user may have.
const MaxBotProxies = 50

var (
	ErrUnknownProxy   = errors.New("unknown_proxy")
	ErrProxyNameTaken = errors.New("proxy_name_taken")
	ErrTooManyProxies = errors.New("too_many_proxies")
	ErrProxyInUse     = errors.New("proxy_in_use")
	// ErrStaleProxy: a check result was for a proxy edited since (its updated_at differs).
	ErrStaleProxy = errors.New("stale_proxy")
)

const botProxyCols = `id, user_id, name, type, host, port, secret, key_id, user_tag, updated_at, check_ok, check_ms, check_ip, check_error,
	check_at, reveals_day, reveals`

func scanBotProxy(row interface{ Scan(...any) error }) (BotProxyRow, error) {
	var p BotProxyRow
	var ok sql.NullBool
	err := row.Scan(&p.ID, &p.UserID, &p.Name, &p.Type, &p.Host, &p.Port, &p.Secret, &p.KeyID, &p.UserTag, &p.UpdatedAt, &ok, &p.CheckMs,
		&p.CheckIP, &p.CheckError, &p.CheckAt, &p.RevealsDay, &p.Reveals)
	if ok.Valid {
		p.CheckOK = &ok.Bool
	}
	return p, err
}

func collectBotProxies(rows *sql.Rows) ([]BotProxyRow, error) {
	defer rows.Close()
	out := []BotProxyRow{}
	for rows.Next() {
		p, err := scanBotProxy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

type queryer interface {
	QueryRow(query string, args ...any) *sql.Row
}

// nameTaken: userID has another proxy (id other than exceptID) named name.
func nameTaken(q queryer, userID, exceptID int64, name string) (bool, error) {
	var one int
	err := q.QueryRow(`SELECT 1 FROM bot_proxies WHERE user_id = ? AND name = ? AND id <> ?`, userID, name, exceptID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// CreateBotProxy inserts r (name, type, host, port, user tag, updated_at) for r.UserID, in one transaction: at most
// MaxBotProxies per user (ErrTooManyProxies), a name the user has not used (ErrProxyNameTaken); then, when seal is not
// nil (a login), the secret seal returns for the new row's id is stored. Returns the stored row.
func (s *Service) CreateBotProxy(r BotProxyRow, seal func(id int64) (secret []byte, keyID string, err error)) (BotProxyRow, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return BotProxyRow{}, err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM bot_proxies WHERE user_id = ?`, r.UserID).Scan(&n); err != nil {
		return BotProxyRow{}, err
	}
	if n >= MaxBotProxies {
		return BotProxyRow{}, ErrTooManyProxies
	}
	if taken, err := nameTaken(tx, r.UserID, 0, r.Name); err != nil {
		return BotProxyRow{}, err
	} else if taken {
		return BotProxyRow{}, ErrProxyNameTaken
	}
	res, err := tx.Exec(`INSERT INTO bot_proxies (user_id, name, type, host, port, user_tag, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		r.UserID, r.Name, r.Type, r.Host, r.Port, r.UserTag, r.UpdatedAt)
	if err != nil {
		return BotProxyRow{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return BotProxyRow{}, err
	}
	if seal != nil {
		secret, keyID, err := seal(id)
		if err != nil {
			return BotProxyRow{}, err
		}
		if _, err := tx.Exec(`UPDATE bot_proxies SET secret = ?, key_id = ? WHERE id = ?`, secret, keyID, id); err != nil {
			return BotProxyRow{}, err
		}
	}
	row, err := scanBotProxy(tx.QueryRow(`SELECT `+botProxyCols+` FROM bot_proxies WHERE id = ?`, id))
	if err != nil {
		return BotProxyRow{}, err
	}
	return row, tx.Commit()
}

// UpdateBotProxy changes userID's proxy id in one transaction: change gets the stored row and returns the new one
// (name, type, host, port, secret, key id, user tag, updated_at are taken from it; any error from it is returned and
// nothing changes). The check result is reset to never and the reveal count to 0. ErrUnknownProxy: not userID's;
// ErrProxyNameTaken: the new name is another of the user's proxies.
func (s *Service) UpdateBotProxy(userID, id int64, change func(old BotProxyRow) (BotProxyRow, error)) (BotProxyRow, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return BotProxyRow{}, err
	}
	defer tx.Rollback()
	old, err := scanBotProxy(tx.QueryRow(`SELECT `+botProxyCols+` FROM bot_proxies WHERE id = ? AND user_id = ?`, id, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return BotProxyRow{}, ErrUnknownProxy
	}
	if err != nil {
		return BotProxyRow{}, err
	}
	r, err := change(old)
	if err != nil {
		return BotProxyRow{}, err
	}
	if taken, err := nameTaken(tx, userID, id, r.Name); err != nil {
		return BotProxyRow{}, err
	} else if taken {
		return BotProxyRow{}, ErrProxyNameTaken
	}
	if _, err := tx.Exec(`UPDATE bot_proxies SET name = ?, type = ?, host = ?, port = ?, secret = ?, key_id = ?, user_tag = ?, updated_at = ?,
		check_ok = NULL, check_ms = 0, check_ip = '', check_error = '', check_at = 0, reveals_day = '', reveals = 0 WHERE id = ?`,
		r.Name, r.Type, r.Host, r.Port, r.Secret, r.KeyID, r.UserTag, r.UpdatedAt, id); err != nil {
		return BotProxyRow{}, err
	}
	row, err := scanBotProxy(tx.QueryRow(`SELECT `+botProxyCols+` FROM bot_proxies WHERE id = ?`, id))
	if err != nil {
		return BotProxyRow{}, err
	}
	return row, tx.Commit()
}

// BotProxy returns userID's proxy id; found is false when there is none (or it is another user's).
func (s *Service) BotProxy(userID, id int64) (BotProxyRow, bool, error) {
	p, err := scanBotProxy(s.db.QueryRow(`SELECT `+botProxyCols+` FROM bot_proxies WHERE id = ? AND user_id = ?`, id, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return BotProxyRow{}, false, nil
	}
	return p, err == nil, err
}

// ListBotProxies returns userID's proxies by name.
func (s *Service) ListBotProxies(userID int64) ([]BotProxyRow, error) {
	rows, err := s.db.Query(`SELECT `+botProxyCols+` FROM bot_proxies WHERE user_id = ? ORDER BY name, id`, userID)
	if err != nil {
		return nil, err
	}
	return collectBotProxies(rows)
}

// BotProxyUses returns, per proxy id of userID, the windows of non-revoked codes assigned to it, by code then window.
func (s *Service) BotProxyUses(userID int64) (map[int64][]ProxyUse, error) {
	rows, err := s.db.Query(`SELECT w.proxy_id, w.code_id, w.window_id FROM bot_window_proxies w
		JOIN extension_codes c ON c.id = w.code_id AND c.user_id = w.user_id AND c.revoked_at IS NULL
		WHERE w.user_id = ? ORDER BY w.proxy_id, w.code_id, w.window_id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]ProxyUse{}
	for rows.Next() {
		var id int64
		var u ProxyUse
		if err := rows.Scan(&id, &u.CodeID, &u.WindowID); err != nil {
			return nil, err
		}
		out[id] = append(out[id], u)
	}
	return out, rows.Err()
}

// DeleteBotProxy deletes userID's proxy id: ErrUnknownProxy when it is not theirs; ErrProxyInUse with the windows of
// non-revoked codes while any assignment row points at it (nothing is deleted).
func (s *Service) DeleteBotProxy(userID, id int64) ([]ProxyUse, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var one int
	err = tx.QueryRow(`SELECT 1 FROM bot_proxies WHERE id = ? AND user_id = ?`, id, userID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnknownProxy
	}
	if err != nil {
		return nil, err
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM bot_window_proxies WHERE proxy_id = ?`, id).Scan(&n); err != nil {
		return nil, err
	}
	if n > 0 {
		tx.Rollback()
		uses, err := s.BotProxyUses(userID)
		if err != nil {
			return nil, err
		}
		u := uses[id]
		if u == nil {
			u = []ProxyUse{}
		}
		return u, ErrProxyInUse
	}
	if _, err := tx.Exec(`DELETE FROM bot_proxies WHERE id = ?`, id); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

// SetWindowProxy assigns userID's proxy proxyID to codeID's window (inserted or replaced). ErrUnknownProxy: the proxy
// is not userID's; ErrNotFound: codeID is not a live code of userID.
func (s *Service) SetWindowProxy(userID, codeID int64, windowID string, proxyID int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var one int
	err = tx.QueryRow(`SELECT 1 FROM bot_proxies WHERE id = ? AND user_id = ?`, proxyID, userID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUnknownProxy
	}
	if err != nil {
		return err
	}
	res, err := tx.Exec(`INSERT INTO bot_window_proxies (user_id, code_id, window_id, proxy_id)
		SELECT ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM extension_codes WHERE id = ? AND user_id = ? AND revoked_at IS NULL)
		ON CONFLICT (code_id, window_id) DO UPDATE SET user_id = excluded.user_id, proxy_id = excluded.proxy_id`,
		userID, codeID, windowID, proxyID, codeID, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// DeleteWindowProxy deletes the assignment of codeID's window; false when there was none.
func (s *Service) DeleteWindowProxy(codeID int64, windowID string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM bot_window_proxies WHERE code_id = ? AND window_id = ?`, codeID, windowID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ListProxiesOfCode returns every assignment of codeID with its proxy, by window id.
func (s *Service) ListProxiesOfCode(codeID int64) ([]WindowProxy, error) {
	rows, err := s.db.Query(`SELECT w.window_id, `+prefixed("p.", botProxyCols)+` FROM bot_window_proxies w
		JOIN bot_proxies p ON p.id = w.proxy_id AND p.user_id = w.user_id
		WHERE w.code_id = ? ORDER BY w.window_id`, codeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WindowProxy{}
	for rows.Next() {
		var wp WindowProxy
		var ok sql.NullBool
		p := &wp.Proxy
		if err := rows.Scan(&wp.WindowID, &p.ID, &p.UserID, &p.Name, &p.Type, &p.Host, &p.Port, &p.Secret, &p.KeyID, &p.UserTag, &p.UpdatedAt,
			&ok, &p.CheckMs, &p.CheckIP, &p.CheckError, &p.CheckAt, &p.RevealsDay, &p.Reveals); err != nil {
			return nil, err
		}
		if ok.Valid {
			p.CheckOK = &ok.Bool
		}
		out = append(out, wp)
	}
	return out, rows.Err()
}

// ProxyAssignedToCode: one of codeID's windows is assigned to proxyID.
func (s *Service) ProxyAssignedToCode(codeID, proxyID int64) (bool, error) {
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM bot_window_proxies WHERE code_id = ? AND proxy_id = ? LIMIT 1`, codeID, proxyID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ProxyCodes returns the non-revoked codes with a window assigned to proxyID, ascending.
func (s *Service) ProxyCodes(proxyID int64) ([]int64, error) {
	rows, err := s.db.Query(`SELECT DISTINCT w.code_id FROM bot_window_proxies w
		JOIN extension_codes c ON c.id = w.code_id AND c.user_id = w.user_id AND c.revoked_at IS NULL
		WHERE w.proxy_id = ? ORDER BY w.code_id`, proxyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// RevealBotProxy hands proxy id's row to use, with today's reveal count so far (0 when reveals_day is another day),
// inside one transaction: when use returns nil the count goes up by one and reveals_day becomes day; any error from
// use is returned and nothing changes. use must not touch the database. ErrUnknownProxy without a row.
func (s *Service) RevealBotProxy(id int64, day string, use func(row BotProxyRow, today int) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	row, err := scanBotProxy(tx.QueryRow(`SELECT `+botProxyCols+` FROM bot_proxies WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUnknownProxy
	}
	if err != nil {
		return err
	}
	today := row.Reveals
	if row.RevealsDay != day {
		today = 0
	}
	if err := use(row, today); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE bot_proxies SET reveals = ?, reveals_day = ? WHERE id = ?`, today+1, day, id); err != nil {
		return err
	}
	return tx.Commit()
}

// SetBotProxyCheck stores a check result on proxy id. With updatedAt set and no longer the row's updated_at (the proxy
// was edited since), nothing changes and ErrStaleProxy is returned. ErrUnknownProxy without a row. Returns the row
// before the change.
func (s *Service) SetBotProxyCheck(id int64, c ProxyCheck, updatedAt *int64) (BotProxyRow, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return BotProxyRow{}, err
	}
	defer tx.Rollback()
	row, err := scanBotProxy(tx.QueryRow(`SELECT `+botProxyCols+` FROM bot_proxies WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return BotProxyRow{}, ErrUnknownProxy
	}
	if err != nil {
		return BotProxyRow{}, err
	}
	if updatedAt != nil && *updatedAt != row.UpdatedAt {
		return row, ErrStaleProxy
	}
	if _, err := tx.Exec(`UPDATE bot_proxies SET check_ok = ?, check_ms = ?, check_ip = ?, check_error = ?, check_at = ? WHERE id = ?`,
		c.OK, c.Ms, c.IP, c.Error, c.At, id); err != nil {
		return BotProxyRow{}, err
	}
	return row, tx.Commit()
}

// RekeyBotProxies seals every proxy login of key fromKeyID again (key rotation at start), in one transaction: reseal
// returns a row's new secret and key id. A row reseal fails on is left as it is and counted in skipped.
func (s *Service) RekeyBotProxies(fromKeyID string, reseal func(BotProxyRow) (secret []byte, keyID string, err error)) (done, skipped int, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT `+botProxyCols+` FROM bot_proxies WHERE key_id = ? AND secret IS NOT NULL ORDER BY id`, fromKeyID)
	if err != nil {
		return 0, 0, err
	}
	list, err := collectBotProxies(rows)
	if err != nil {
		return 0, 0, err
	}
	for _, p := range list {
		secret, keyID, err := reseal(p)
		if err != nil {
			skipped++
			continue
		}
		if _, err := tx.Exec(`UPDATE bot_proxies SET secret = ?, key_id = ? WHERE id = ?`, secret, keyID, p.ID); err != nil {
			return 0, 0, err
		}
		done++
	}
	return done, skipped, tx.Commit()
}
