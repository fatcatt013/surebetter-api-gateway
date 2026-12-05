package accounts

import (
	"database/sql"
	"errors"
)

// BotAgentStatus is what an agent's status post stores on its registry row.
type BotAgentStatus struct {
	Version     string
	HostName    string
	WindowsJSON string // a JSON array of window objects; "" is stored as "[]"
}

// BotAgentRow is one agent of a user: a non-revoked bot code that has connected at least once.
type BotAgentRow struct {
	CodeID int64
	Name   string // the code's name
	BotAgentStatus
	FirstSeenAt int64
	LastSeenAt  int64
	HasFlows    bool  // the agent has uploaded its Flows
	FlowsAt     int64 // when its Flows last changed; 0 = never
	HumanMode   bool  // the agent's human-mode switch
	// VerboseUntil is when its verbose log ends (Unix ms); 0 or past = off.
	VerboseUntil int64
}

// codeExists (one argument: the code id) keeps the agent inserts from re-creating the row of a code deleted for good
// meanwhile (its socket's last touch, an in-flight status): nothing is inserted then, and no foreign-key error.
const codeExists = `EXISTS (SELECT 1 FROM extension_codes WHERE id = ?)`

// TouchBotAgent records that codeID's agent is connected (or just disconnected): it inserts the
// agent's row (first and last seen now) or moves its last seen to now.
func (s *Service) TouchBotAgent(userID, codeID int64) error {
	now := s.nowMs()
	_, err := s.db.Exec(`INSERT INTO bot_agents (code_id, user_id, first_seen_at, last_seen_at) SELECT ?, ?, ?, ? WHERE `+codeExists+`
		ON CONFLICT (code_id) DO UPDATE SET last_seen_at = excluded.last_seen_at`, codeID, userID, now, now, codeID)
	return err
}

// SaveBotAgentStatus stores an agent's version, host name and windows and moves its last seen to now
// (inserting the row if the agent has none yet).
func (s *Service) SaveBotAgentStatus(userID, codeID int64, st BotAgentStatus) error {
	if st.WindowsJSON == "" {
		st.WindowsJSON = "[]"
	}
	now := s.nowMs()
	_, err := s.db.Exec(`INSERT INTO bot_agents (code_id, user_id, version, host_name, windows_json, first_seen_at, last_seen_at)
		SELECT ?, ?, ?, ?, ?, ?, ? WHERE `+codeExists+`
		ON CONFLICT (code_id) DO UPDATE SET version = excluded.version, host_name = excluded.host_name,
			windows_json = excluded.windows_json, last_seen_at = excluded.last_seen_at`,
		codeID, userID, st.Version, st.HostName, st.WindowsJSON, now, now, codeID)
	return err
}

// ListBotAgents returns userID's agents: its non-revoked bot codes that have an agent row, by name.
func (s *Service) ListBotAgents(userID int64) ([]BotAgentRow, error) {
	rows, err := s.db.Query(`SELECT a.code_id, c.name, a.version, a.host_name, a.windows_json, a.first_seen_at, a.last_seen_at,
			a.flows_json <> '', a.flows_at, a.human_mode, a.verbose_until
		FROM bot_agents a JOIN extension_codes c ON c.id = a.code_id
		WHERE a.user_id = ? AND c.user_id = a.user_id AND c.kind = 'bot' AND c.revoked_at IS NULL
		ORDER BY c.name COLLATE NOCASE, a.code_id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BotAgentRow{}
	for rows.Next() {
		var a BotAgentRow
		if err := rows.Scan(&a.CodeID, &a.Name, &a.Version, &a.HostName, &a.WindowsJSON, &a.FirstSeenAt, &a.LastSeenAt, &a.HasFlows, &a.FlowsAt, &a.HumanMode, &a.VerboseUntil); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SaveBotAgentFlows stores codeID's Flows upload (inserting the agent's row if it has none yet).
// flows_at moves only when the JSON differs from the stored one; changed reports that.
func (s *Service) SaveBotAgentFlows(userID, codeID int64, flowsJSON string) (changed bool, err error) {
	now := s.nowMs()
	res, err := s.db.Exec(`INSERT INTO bot_agents (code_id, user_id, first_seen_at, last_seen_at, flows_json, flows_at)
		SELECT ?, ?, ?, ?, ?, ? WHERE `+codeExists+`
		ON CONFLICT (code_id) DO UPDATE SET flows_json = excluded.flows_json, flows_at = excluded.flows_at
			WHERE bot_agents.flows_json <> excluded.flows_json`, codeID, userID, now, now, flowsJSON, now, codeID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// BotAgentFlows returns codeID's stored Flows and when they last changed; "" and 0 when it has
// none or is not userID's agent.
func (s *Service) BotAgentFlows(userID, codeID int64) (string, int64, error) {
	var flows string
	var at int64
	err := s.db.QueryRow(`SELECT flows_json, flows_at FROM bot_agents WHERE code_id = ? AND user_id = ?`, codeID, userID).Scan(&flows, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	return flows, at, err
}

// BotAgentLimitIndex returns codeID's limit index (a JSON array, "[]" when none was saved); found
// false when codeID has no agent row of userID.
func (s *Service) BotAgentLimitIndex(userID, codeID int64) (js string, found bool, err error) {
	err = s.db.QueryRow(`SELECT limit_index_json FROM bot_agents WHERE code_id = ? AND user_id = ?`, codeID, userID).Scan(&js)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return js, err == nil, err
}

// SaveBotAgentLimitIndex replaces codeID's limit index with js (a validated JSON array); found false
// when codeID has no agent row of userID (nothing is written).
func (s *Service) SaveBotAgentLimitIndex(userID, codeID int64, js string) (found bool, err error) {
	res, err := s.db.Exec(`UPDATE bot_agents SET limit_index_json = ? WHERE code_id = ? AND user_id = ?`, js, codeID, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// BotAgentRoutine returns codeID's routine (a JSON object, "" when none was saved) and its human-mode
// switch; found false when codeID has no agent row of userID.
func (s *Service) BotAgentRoutine(userID, codeID int64) (routineJSON string, humanMode, found bool, err error) {
	err = s.db.QueryRow(`SELECT routine_json, human_mode FROM bot_agents WHERE code_id = ? AND user_id = ?`, codeID, userID).
		Scan(&routineJSON, &humanMode)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, nil
	}
	return routineJSON, humanMode, err == nil, err
}

// SaveBotAgentRoutine replaces codeID's routine (a validated JSON object, "" = none) and human-mode
// switch; found false when codeID has no agent row of userID (nothing is written).
func (s *Service) SaveBotAgentRoutine(userID, codeID int64, routineJSON string, humanMode bool) (found bool, err error) {
	res, err := s.db.Exec(`UPDATE bot_agents SET routine_json = ?, human_mode = ? WHERE code_id = ? AND user_id = ?`,
		routineJSON, humanMode, codeID, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// RecentBotAgent is an agent seen recently (the gateway's start check).
type RecentBotAgent struct {
	UserID int64
	CodeID int64
	Name   string // the code's name
}

// RecentBotAgents returns the agents (non-revoked bot codes with an agent row) of every user not disabled, last seen at
// or after sinceMs, by user then code id.
func (s *Service) RecentBotAgents(sinceMs int64) ([]RecentBotAgent, error) {
	rows, err := s.db.Query(`SELECT a.user_id, a.code_id, c.name FROM bot_agents a JOIN extension_codes c ON c.id = a.code_id
		JOIN users u ON u.id = a.user_id
		WHERE c.user_id = a.user_id AND c.kind = 'bot' AND c.revoked_at IS NULL AND u.disabled_at IS NULL AND a.last_seen_at >= ?
		ORDER BY a.user_id, a.code_id`, sinceMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RecentBotAgent
	for rows.Next() {
		var a RecentBotAgent
		if err := rows.Scan(&a.UserID, &a.CodeID, &a.Name); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SetBotAgentVerbose stores codeID's verbose_until (Unix ms; 0 or past = off); found false when codeID has no agent row
// of userID (nothing is written).
func (s *Service) SetBotAgentVerbose(userID, codeID, untilMs int64) (found bool, err error) {
	res, err := s.db.Exec(`UPDATE bot_agents SET verbose_until = ? WHERE code_id = ? AND user_id = ?`, untilMs, codeID, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// VerboseAgent is an agent whose verbose log ends after a given time.
type VerboseAgent struct {
	UserID, CodeID, Until int64
}

// VerboseBotAgents lists every agent whose verbose_until is after afterMs (the gateway's cache at start).
func (s *Service) VerboseBotAgents(afterMs int64) ([]VerboseAgent, error) {
	rows, err := s.db.Query(`SELECT user_id, code_id, verbose_until FROM bot_agents WHERE verbose_until > ? ORDER BY code_id`, afterMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []VerboseAgent{}
	for rows.Next() {
		var a VerboseAgent
		if err := rows.Scan(&a.UserID, &a.CodeID, &a.Until); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
