// Package accounts holds SureBetter's users, invites, sessions, password resets, extension codes
// and per-user state in a SQLite file, and serves /api/auth, /api/me and /api/admin.
package accounts

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite" // registers the "sqlite" driver (pure Go: the image stays FROM scratch)
)

// migrations[i] moves the schema from version i to i+1 (PRAGMA user_version). Append only;
// never edit an entry that has shipped. All times are Unix milliseconds.
var migrations = []string{
	`CREATE TABLE users (
		id            INTEGER PRIMARY KEY,
		email         TEXT    NOT NULL UNIQUE,
		password_hash TEXT    NOT NULL,
		role          TEXT    NOT NULL CHECK (role IN ('admin', 'user')),
		created_at    INTEGER NOT NULL,
		onboarded_at  INTEGER,
		disabled_at   INTEGER,
		last_seen_at  INTEGER
	);
	CREATE TABLE invites (
		id         INTEGER PRIMARY KEY,
		code_hash  TEXT    NOT NULL UNIQUE,
		hint       TEXT    NOT NULL,
		role       TEXT    NOT NULL CHECK (role IN ('admin', 'user')),
		created_by INTEGER REFERENCES users (id),
		created_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL,
		used_by    INTEGER REFERENCES users (id),
		used_at    INTEGER,
		revoked_at INTEGER,
		bootstrap  INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE reset_codes (
		id         INTEGER PRIMARY KEY,
		user_id    INTEGER NOT NULL REFERENCES users (id),
		code_hash  TEXT    NOT NULL UNIQUE,
		hint       TEXT    NOT NULL,
		created_by INTEGER NOT NULL REFERENCES users (id),
		created_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL,
		used_at    INTEGER
	);
	CREATE TABLE sessions (
		id           INTEGER PRIMARY KEY,
		token_hash   TEXT    NOT NULL UNIQUE,
		user_id      INTEGER NOT NULL REFERENCES users (id),
		created_at   INTEGER NOT NULL,
		last_seen_at INTEGER NOT NULL,
		expires_at   INTEGER NOT NULL
	);
	CREATE INDEX sessions_user ON sessions (user_id);
	CREATE TABLE extension_codes (
		id           INTEGER PRIMARY KEY,
		user_id      INTEGER NOT NULL REFERENCES users (id),
		name         TEXT    NOT NULL,
		code_hash    TEXT    NOT NULL UNIQUE,
		hint         TEXT    NOT NULL,
		created_at   INTEGER NOT NULL,
		last_used_at INTEGER,
		revoked_at   INTEGER
	);
	CREATE TABLE user_state (
		user_id    INTEGER NOT NULL REFERENCES users (id),
		key        TEXT    NOT NULL,
		value      TEXT    NOT NULL,
		updated_at INTEGER NOT NULL,
		PRIMARY KEY (user_id, key)
	);`,
	// 2: code kinds. A bot code can also open the bot socket (/ws?bot=1) and post bot status and events.
	`ALTER TABLE extension_codes ADD COLUMN kind TEXT NOT NULL DEFAULT 'extension' CHECK (kind IN ('extension', 'bot'));`,
	// 3: bot agents (one per bot code that has connected) and their log lines (kept 7 days).
	`CREATE TABLE bot_agents (
		code_id       INTEGER PRIMARY KEY REFERENCES extension_codes (id),
		user_id       INTEGER NOT NULL REFERENCES users (id),
		version       TEXT    NOT NULL DEFAULT '',
		host_name     TEXT    NOT NULL DEFAULT '',
		windows_json  TEXT    NOT NULL DEFAULT '[]',
		first_seen_at INTEGER NOT NULL,
		last_seen_at  INTEGER NOT NULL
	);
	CREATE TABLE bot_logs (
		id        INTEGER PRIMARY KEY,
		user_id   INTEGER NOT NULL REFERENCES users (id),
		code_id   INTEGER NOT NULL,
		ts        INTEGER NOT NULL,
		level     TEXT    NOT NULL CHECK (level IN ('info', 'warn', 'error')),
		window_id TEXT    NOT NULL DEFAULT '',
		order_id  TEXT    NOT NULL DEFAULT '',
		step      TEXT    NOT NULL DEFAULT '',
		msg       TEXT    NOT NULL,
		detail    TEXT    NOT NULL DEFAULT ''
	);
	CREATE INDEX bot_logs_user_id ON bot_logs (user_id, id);
	CREATE INDEX bot_logs_ts ON bot_logs (ts);`,
	// 4: the problems filter (warn and error lines) reads only those lines.
	`CREATE INDEX bot_logs_problems ON bot_logs (user_id, id) WHERE level <> 'info';`,
	// 5: bots controller Phase 2: per-user bot settings (mode, pause, limits), the order history, each
	// agent's mouse and typing recordings, and each agent's Flows upload.
	`CREATE TABLE bot_settings (
		user_id          INTEGER PRIMARY KEY REFERENCES users (id),
		dry_run          INTEGER NOT NULL DEFAULT 1,
		paused           INTEGER NOT NULL DEFAULT 0,
		paused_reason    TEXT    NOT NULL DEFAULT '',
		max_order        INTEGER NOT NULL DEFAULT 0,
		max_leg          INTEGER NOT NULL DEFAULT 0,
		per_day          INTEGER NOT NULL DEFAULT 0,
		orders_at_once   INTEGER NOT NULL DEFAULT 1,
		pause_on_unknown INTEGER NOT NULL DEFAULT 1,
		updated_at       INTEGER NOT NULL
	);
	CREATE TABLE bot_orders (
		id          TEXT    PRIMARY KEY,
		user_id     INTEGER NOT NULL REFERENCES users (id),
		arb_key     TEXT    NOT NULL,
		code_id     INTEGER NOT NULL DEFAULT 0,
		state       TEXT    NOT NULL CHECK (state IN ('waiting', 'running', 'placed', 'stopped', 'outcome_unknown')),
		reason      TEXT    NOT NULL DEFAULT '',
		dry_run     INTEGER NOT NULL,
		stake       INTEGER NOT NULL,
		info_json   TEXT    NOT NULL DEFAULT '{}',
		legs_json   TEXT    NOT NULL,
		created_at  INTEGER NOT NULL,
		sent_at     INTEGER NOT NULL DEFAULT 0,
		ended_at    INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX bot_orders_user_created ON bot_orders (user_id, created_at);
	CREATE TABLE bot_recordings (
		code_id    INTEGER NOT NULL REFERENCES extension_codes (id),
		user_id    INTEGER NOT NULL REFERENCES users (id),
		kind       TEXT    NOT NULL CHECK (kind IN ('mouse', 'typing')),
		body_json  TEXT    NOT NULL,
		count      INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		PRIMARY KEY (code_id, kind)
	);
	ALTER TABLE bot_agents ADD COLUMN flows_json TEXT NOT NULL DEFAULT '';
	ALTER TABLE bot_agents ADD COLUMN flows_at INTEGER NOT NULL DEFAULT 0;`,
	// 6: bots controller Phase 3: the rules each user switched on, each order's last flow, and the
	// final state cashed_out. SQLite cannot change a CHECK in place, so bot_orders is rebuilt: a copy
	// with the new CHECK and column, every row copied, the old table dropped, the copy renamed and its
	// index created again (nothing references bot_orders, so foreign keys stay as they are). From
	// Phase 3 on a row's stake is its counted stake and the day sum counts stopped orders, so the live
	// stopped rows (nothing was bet on them) get stake 0. It runs in migrate's transaction: it is all
	// or nothing.
	`ALTER TABLE bot_settings ADD COLUMN rules_on TEXT NOT NULL DEFAULT '[]';
	CREATE TABLE bot_orders_v6 (
		id          TEXT    PRIMARY KEY,
		user_id     INTEGER NOT NULL REFERENCES users (id),
		arb_key     TEXT    NOT NULL,
		code_id     INTEGER NOT NULL DEFAULT 0,
		state       TEXT    NOT NULL CHECK (state IN ('waiting', 'running', 'placed', 'stopped', 'outcome_unknown', 'cashed_out')),
		reason      TEXT    NOT NULL DEFAULT '',
		dry_run     INTEGER NOT NULL,
		stake       INTEGER NOT NULL,
		info_json   TEXT    NOT NULL DEFAULT '{}',
		legs_json   TEXT    NOT NULL,
		created_at  INTEGER NOT NULL,
		sent_at     INTEGER NOT NULL DEFAULT 0,
		ended_at    INTEGER NOT NULL DEFAULT 0,
		flow_json   TEXT    NOT NULL DEFAULT ''
	);
	INSERT INTO bot_orders_v6 (id, user_id, arb_key, code_id, state, reason, dry_run, stake, info_json, legs_json, created_at, sent_at, ended_at)
		SELECT id, user_id, arb_key, code_id, state, reason, dry_run, stake, info_json, legs_json, created_at, sent_at, ended_at FROM bot_orders;
	UPDATE bot_orders_v6 SET stake = 0 WHERE state = 'stopped' AND dry_run = 0;
	DROP TABLE bot_orders;
	ALTER TABLE bot_orders_v6 RENAME TO bot_orders;
	CREATE INDEX bot_orders_user_created ON bot_orders (user_id, created_at);`,
	// 7: statistics of the arbs the Telegram bot posts: one row per message sent (edits add none),
	// its legs in their own table so they group by bookmaker. user_id is the admin who last saved
	// the bot config (NULL = unknown); no foreign key, so a stats row never fails on it. ended_at is
	// when the bot learned the arb was gone (NULL while it lives, or when the end is unknown:
	// end_reason 'unknown'). Kept forever for now (no pruning).
	`CREATE TABLE telegram_sent_arbs (
		id                INTEGER PRIMARY KEY,
		sent_at           INTEGER NOT NULL,
		user_id           INTEGER,
		message_id        INTEGER NOT NULL,
		arb_key           TEXT    NOT NULL,
		first_detected_at INTEGER,
		sport             TEXT    NOT NULL,
		is_live           INTEGER NOT NULL,
		market_type       TEXT    NOT NULL,
		line              REAL    NOT NULL DEFAULT 0,
		profit_pct        REAL    NOT NULL,
		shown_profit_pct  REAL    NOT NULL,
		currency          TEXT    NOT NULL,
		total_stake       INTEGER NOT NULL,
		payout            INTEGER NOT NULL,
		profit            INTEGER NOT NULL,
		ended_at          INTEGER,
		end_reason        TEXT CHECK (end_reason IN ('removed', 'evicted', 'redetected', 'absent', 'unknown'))
	);
	CREATE INDEX telegram_sent_arbs_sent ON telegram_sent_arbs (sent_at);
	CREATE INDEX telegram_sent_arbs_user_sent ON telegram_sent_arbs (user_id, sent_at);
	CREATE INDEX telegram_sent_arbs_open ON telegram_sent_arbs (message_id) WHERE end_reason IS NULL;
	CREATE TABLE telegram_sent_legs (
		sent_id    INTEGER NOT NULL REFERENCES telegram_sent_arbs (id) ON DELETE CASCADE,
		idx        INTEGER NOT NULL,
		bookmaker  TEXT    NOT NULL,
		outcome_id TEXT    NOT NULL,
		odds       REAL    NOT NULL,
		stake      INTEGER NOT NULL,
		PRIMARY KEY (sent_id, idx)
	);
	CREATE INDEX telegram_sent_legs_bookmaker ON telegram_sent_legs (bookmaker, sent_id);`,
	// 8: bots controller Phase 3b (rule 3): each agent's limit index, a JSON array of
	// {"bookmaker","sport","marketTypes":[…],"level":0|1|2} set by hand in the Fleet; '[]' = every cell Normal.
	`ALTER TABLE bot_agents ADD COLUMN limit_index_json TEXT NOT NULL DEFAULT '[]';`,
	// 9: bot human mode Phase A: each agent's routine (a JSON object, '' = none) and human-mode switch
	// (off by default), and when the user marked an ended order as checked (0 = not checked).
	`ALTER TABLE bot_agents ADD COLUMN routine_json TEXT NOT NULL DEFAULT '';
	ALTER TABLE bot_agents ADD COLUMN human_mode INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE bot_orders ADD COLUMN checked_at INTEGER NOT NULL DEFAULT 0;`,
	// 10: odds drop (keep a pair while it is still an arb): the user's setting ('strict' = stop the
	// pair on any drop, 'rearb' = size the stakes again while the order's minimum profit holds) and,
	// on each order, the mode it went with and its minimum profit % (0 = none).
	`ALTER TABLE bot_settings ADD COLUMN odds_drop TEXT NOT NULL DEFAULT 'strict';
	ALTER TABLE bot_orders ADD COLUMN odds_drop TEXT NOT NULL DEFAULT 'strict';
	ALTER TABLE bot_orders ADD COLUMN min_profit_pct REAL NOT NULL DEFAULT 0;`,
	// 11: bot alerts (bots controller Phase 4b): each user's alert switches (a JSON object of the four kinds ×
	// app/telegram; no row = the defaults), the alerts (kept 7 days; id = 16 hex made by the gateway; resolved_at and
	// dismissed_at 0 = not), and each user's private Telegram chat for alerts.
	`CREATE TABLE bot_alert_settings (
		user_id    INTEGER PRIMARY KEY REFERENCES users (id),
		json       TEXT    NOT NULL,
		updated_at INTEGER NOT NULL
	);
	CREATE TABLE bot_alerts (
		id            TEXT    PRIMARY KEY,
		user_id       INTEGER NOT NULL REFERENCES users (id),
		kind          TEXT    NOT NULL CHECK (kind IN ('attention', 'window', 'agent', 'order')),
		severity      TEXT    NOT NULL CHECK (severity IN ('attention', 'problem', 'info')),
		agent_code_id INTEGER NOT NULL DEFAULT 0,
		window_id     TEXT    NOT NULL DEFAULT '',
		order_id      TEXT    NOT NULL DEFAULT '',
		title         TEXT    NOT NULL,
		detail        TEXT    NOT NULL DEFAULT '',
		created_at    INTEGER NOT NULL,
		resolved_at   INTEGER NOT NULL DEFAULT 0,
		dismissed_at  INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX bot_alerts_user_created ON bot_alerts (user_id, created_at);
	CREATE TABLE telegram_links (
		user_id   INTEGER PRIMARY KEY REFERENCES users (id),
		chat_id   INTEGER NOT NULL,
		linked_at INTEGER NOT NULL
	);`,
	// 12: bot auto-login: each window's bookmaker login (user name + password encrypted with
	// BOT_LOGINS_KEY, AES-256-GCM), its last result and whether it is failing. Times are Unix ms.
	`CREATE TABLE bot_logins (
		user_id     INTEGER NOT NULL REFERENCES users (id),
		code_id     INTEGER NOT NULL,
		window_id   TEXT    NOT NULL,
		bookmaker   TEXT    NOT NULL,
		secret      BLOB    NOT NULL,
		key_id      TEXT    NOT NULL,
		user_tag    TEXT    NOT NULL,
		updated_at  INTEGER NOT NULL,
		last_ok_at  INTEGER NOT NULL DEFAULT 0,
		last_result TEXT    NOT NULL DEFAULT '' CHECK (last_result IN ('', 'ok', 'code', 'captcha', 'unexpected', 'restricted', 'wrong_password', 'blocked', 'limit')),
		last_at     INTEGER NOT NULL DEFAULT 0,
		failing     TEXT    NOT NULL DEFAULT '' CHECK (failing IN ('', 'wrong_password', 'blocked')),
		reveals_day TEXT    NOT NULL DEFAULT '',
		reveals     INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (code_id, window_id)
	);
	CREATE INDEX bot_logins_user ON bot_logins (user_id);`,
	// 13: bot automatic mode: each user's auto settings (a JSON object, '' = never set: mode
	// off), the auto pause (reason, '' = not paused, and the ids of the orders that paused it), and each order's source
	// ('app' or 'auto') and match (event_id, '' for orders older than this). Times are Unix ms.
	`ALTER TABLE bot_settings ADD COLUMN auto_json TEXT NOT NULL DEFAULT '';
	ALTER TABLE bot_settings ADD COLUMN auto_paused_reason TEXT NOT NULL DEFAULT '';
	ALTER TABLE bot_settings ADD COLUMN auto_paused_orders TEXT NOT NULL DEFAULT '[]';
	ALTER TABLE bot_orders ADD COLUMN source TEXT NOT NULL DEFAULT 'app';
	ALTER TABLE bot_orders ADD COLUMN event_id TEXT NOT NULL DEFAULT '';
	CREATE INDEX bot_orders_user_event ON bot_orders (user_id, event_id, created_at);`,
	// 14: extension codes shown again and deleted for good: each new code sealed (nonce ‖ AES-256-GCM under a key
	// derived from BOT_LOGINS_KEY; NULL = not viewable: older codes, no key, revoked), and the highest id ever deleted,
	// so a deleted code's id is never handed out again (the kept order, log and alert rows still carry it; it starts at
	// the highest code id those rows already carry, in case a code row was ever removed by hand).
	`ALTER TABLE extension_codes ADD COLUMN code_enc BLOB;
	CREATE TABLE extension_code_ids (
		id          INTEGER PRIMARY KEY CHECK (id = 1),
		max_deleted INTEGER NOT NULL
	);
	INSERT INTO extension_code_ids (id, max_deleted) SELECT 1, MAX(
		(SELECT COALESCE(MAX(code_id), 0) FROM bot_orders), (SELECT COALESCE(MAX(code_id), 0) FROM bot_logs),
		(SELECT COALESCE(MAX(agent_code_id), 0) FROM bot_alerts), (SELECT COALESCE(MAX(code_id), 0) FROM bot_logins));`,
	// 15: bot bankroll Phase 1: each window's stored balance reads (a row on a change or at most hourly), each
	// account's point 0 (its first stored read, never changed) and the ledger: one row per really placed leg of a live
	// order, with its result. Kept for good (no pruning); a removed window or code keeps its rows. Times are Unix ms.
	`CREATE TABLE bot_balances (
		user_id   INTEGER NOT NULL REFERENCES users (id),
		code_id   INTEGER NOT NULL,
		window_id TEXT    NOT NULL,
		bookmaker TEXT    NOT NULL,
		amount    REAL    NOT NULL,
		at        INTEGER NOT NULL
	);
	CREATE INDEX bot_balances_user_at ON bot_balances (user_id, at);
	CREATE TABLE bot_accounts (
		user_id      INTEGER NOT NULL REFERENCES users (id),
		code_id      INTEGER NOT NULL,
		window_id    TEXT    NOT NULL,
		bookmaker    TEXT    NOT NULL,
		start_amount REAL    NOT NULL,
		start_at     INTEGER NOT NULL,
		PRIMARY KEY (code_id, window_id)
	);
	CREATE TABLE bot_ledger_legs (
		order_id      TEXT    NOT NULL,
		leg           INTEGER NOT NULL,
		user_id       INTEGER NOT NULL REFERENCES users (id),
		code_id       INTEGER NOT NULL,
		window_id     TEXT    NOT NULL,
		bookmaker     TEXT    NOT NULL,
		source        TEXT    NOT NULL,
		match         TEXT    NOT NULL,
		market        TEXT    NOT NULL,
		market_type   TEXT    NOT NULL,
		line          REAL,
		label         TEXT    NOT NULL,
		odds          REAL    NOT NULL,
		stake         REAL    NOT NULL,
		placed_at     INTEGER NOT NULL,
		voidable      INTEGER NOT NULL,
		ticket_id     TEXT,
		result        TEXT    NOT NULL DEFAULT 'open' CHECK (result IN ('open', 'won', 'lost', 'void', 'half_won', 'half_lost', 'cashed_out')),
		payout        REAL,
		settled_at    INTEGER,
		result_source TEXT    NOT NULL DEFAULT '' CHECK (result_source IN ('', 'manual', 'bot')),
		updated_at    INTEGER NOT NULL,
		PRIMARY KEY (order_id, leg)
	);
	CREATE INDEX bot_ledger_legs_user_placed ON bot_ledger_legs (user_id, placed_at);`,
	// 16: bot bankroll v2: the leg result not_placed (a leg of an outcome_unknown or stuck order that the owner confirms
	// never reached the bookmaker; payout NULL). SQLite cannot change a CHECK in place, so bot_ledger_legs is rebuilt like
	// bot_orders in migration 6: a copy with the new CHECK, every row copied, the old table dropped, the copy renamed and
	// its index created again (nothing references bot_ledger_legs). It runs in migrate's transaction: all or nothing.
	// Back up accounts.db before deploying it.
	`CREATE TABLE bot_ledger_legs_v16 (
		order_id      TEXT    NOT NULL,
		leg           INTEGER NOT NULL,
		user_id       INTEGER NOT NULL REFERENCES users (id),
		code_id       INTEGER NOT NULL,
		window_id     TEXT    NOT NULL,
		bookmaker     TEXT    NOT NULL,
		source        TEXT    NOT NULL,
		match         TEXT    NOT NULL,
		market        TEXT    NOT NULL,
		market_type   TEXT    NOT NULL,
		line          REAL,
		label         TEXT    NOT NULL,
		odds          REAL    NOT NULL,
		stake         REAL    NOT NULL,
		placed_at     INTEGER NOT NULL,
		voidable      INTEGER NOT NULL,
		ticket_id     TEXT,
		result        TEXT    NOT NULL DEFAULT 'open' CHECK (result IN ('open', 'won', 'lost', 'void', 'half_won', 'half_lost', 'cashed_out',
			'not_placed')),
		payout        REAL,
		settled_at    INTEGER,
		result_source TEXT    NOT NULL DEFAULT '' CHECK (result_source IN ('', 'manual', 'bot')),
		updated_at    INTEGER NOT NULL,
		PRIMARY KEY (order_id, leg)
	);
	INSERT INTO bot_ledger_legs_v16 (order_id, leg, user_id, code_id, window_id, bookmaker, source, match, market, market_type, line, label,
			odds, stake, placed_at, voidable, ticket_id, result, payout, settled_at, result_source, updated_at)
		SELECT order_id, leg, user_id, code_id, window_id, bookmaker, source, match, market, market_type, line, label,
			odds, stake, placed_at, voidable, ticket_id, result, payout, settled_at, result_source, updated_at FROM bot_ledger_legs;
	DROP TABLE bot_ledger_legs;
	ALTER TABLE bot_ledger_legs_v16 RENAME TO bot_ledger_legs;
	CREATE INDEX bot_ledger_legs_user_placed ON bot_ledger_legs (user_id, placed_at);`,
	// 17: the low-balance alert: bot_alerts.kind gains 'balance'. SQLite cannot change a CHECK in place, so bot_alerts is
	// rebuilt like bot_ledger_legs in migration 16: a copy with the new CHECK, every row copied, the old table dropped,
	// the copy renamed and its index created again (nothing references bot_alerts). It runs in migrate's transaction:
	// all or nothing. Back up accounts.db before deploying it.
	`CREATE TABLE bot_alerts_v17 (
		id            TEXT    PRIMARY KEY,
		user_id       INTEGER NOT NULL REFERENCES users (id),
		kind          TEXT    NOT NULL CHECK (kind IN ('attention', 'window', 'agent', 'order', 'balance')),
		severity      TEXT    NOT NULL CHECK (severity IN ('attention', 'problem', 'info')),
		agent_code_id INTEGER NOT NULL DEFAULT 0,
		window_id     TEXT    NOT NULL DEFAULT '',
		order_id      TEXT    NOT NULL DEFAULT '',
		title         TEXT    NOT NULL,
		detail        TEXT    NOT NULL DEFAULT '',
		created_at    INTEGER NOT NULL,
		resolved_at   INTEGER NOT NULL DEFAULT 0,
		dismissed_at  INTEGER NOT NULL DEFAULT 0
	);
	INSERT INTO bot_alerts_v17 (id, user_id, kind, severity, agent_code_id, window_id, order_id, title, detail, created_at,
			resolved_at, dismissed_at)
		SELECT id, user_id, kind, severity, agent_code_id, window_id, order_id, title, detail, created_at,
			resolved_at, dismissed_at FROM bot_alerts;
	DROP TABLE bot_alerts;
	ALTER TABLE bot_alerts_v17 RENAME TO bot_alerts;
	CREATE INDEX bot_alerts_user_created ON bot_alerts (user_id, created_at);`,
	// 18: bot proxies (contract 2026-12-04-bot-proxies-contract.md §3): each user's named upstream proxies (the login
	// sealed like the bot logins, additional data "proxy:<id>"; user_tag the masked user name; the last check result;
	// the Prague day's reveal count) and each window's assignment (deleted with its window or its code).
	`CREATE TABLE bot_proxies (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id     INTEGER NOT NULL REFERENCES users (id),
		name        TEXT    NOT NULL,
		type        TEXT    NOT NULL CHECK (type IN ('http', 'socks5')),
		host        TEXT    NOT NULL,
		port        INTEGER NOT NULL CHECK (port BETWEEN 1 AND 65535),
		secret      BLOB,
		key_id      TEXT    NOT NULL DEFAULT '',
		user_tag    TEXT    NOT NULL DEFAULT '',
		updated_at  INTEGER NOT NULL,
		check_ok    INTEGER,
		check_ms    INTEGER NOT NULL DEFAULT 0,
		check_ip    TEXT    NOT NULL DEFAULT '',
		check_error TEXT    NOT NULL DEFAULT '',
		check_at    INTEGER NOT NULL DEFAULT 0,
		reveals_day TEXT    NOT NULL DEFAULT '',
		reveals     INTEGER NOT NULL DEFAULT 0,
		UNIQUE (user_id, name)
	);
	CREATE TABLE bot_window_proxies (
		user_id     INTEGER NOT NULL REFERENCES users (id),
		code_id     INTEGER NOT NULL,
		window_id   TEXT    NOT NULL,
		proxy_id    INTEGER NOT NULL REFERENCES bot_proxies (id),
		PRIMARY KEY (code_id, window_id)
	);
	CREATE INDEX bot_window_proxies_proxy ON bot_window_proxies (proxy_id);`,
	// 19: the Orders page's history is ranged and paged by end time (GET /api/me/bot/orders, BotOrderHistory: keyset on
	// (ended_at, id)). Orders are kept for good: nothing deletes bot_orders rows.
	`CREATE INDEX bot_orders_user_ended ON bot_orders (user_id, ended_at, id);`,
	// 20: the bot verbose log (contract 2026-12-05-bot-verbose-log-contract.md): each agent's verbose switch (Unix ms it ends;
	// 0 or past = off) and the verbose flag of a log line (pruned after 48 h through the partial index; ordinary lines keep
	// 7 days). Back up accounts.db before deploying it.
	`ALTER TABLE bot_agents ADD COLUMN verbose_until INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE bot_logs ADD COLUMN verbose INTEGER NOT NULL DEFAULT 0;
	CREATE INDEX bot_logs_verbose_ts ON bot_logs (ts) WHERE verbose = 1;`,
	// 21: the bot bankroll's period ("new period", point 0 reset): one row per change, the latest (created_at, then
	// rowid) counts; start_at NULL = all time (the period cleared). Nothing else is deleted or changed: the balance
	// reads, point 0 and the ledger stay; the bankroll's figures count from start_at. Kept for good.
	`CREATE TABLE bot_bankroll_periods (
		user_id    INTEGER NOT NULL REFERENCES users (id),
		start_at   INTEGER,
		created_at INTEGER NOT NULL
	);
	CREATE INDEX bot_bankroll_periods_user ON bot_bankroll_periods (user_id, created_at);`,
	// 22: the consensus fair odds of each Telegram-sent leg (the arb engine's leave-one-out fair_odds, live-match-stats
	// design phase 1), for the Betano void analysis; NULL = none known (every row sent before this migration).
	`ALTER TABLE telegram_sent_legs ADD COLUMN fair_odds REAL;`,
	// 23: the books behind that fair price (ev_books); fair_odds now holds the EV fair odds (>= 1 other book). NULL = unknown.
	`ALTER TABLE telegram_sent_legs ADD COLUMN fair_books INTEGER;`,
	// 24: score data for the live-match-stats studies (design phase 4): the arb's snapshot (odds, fair odds, scores,
	// score_check) as sent to Telegram (NULL = no score data) and when a bot order was created ('' = none), and
	// live_arb_log: one row per live arb with score data, first/last snapshot, max profit, ms the books disagreed.
	// Pruned after 120 days.
	`ALTER TABLE telegram_sent_arbs ADD COLUMN score_json TEXT;
	ALTER TABLE bot_orders ADD COLUMN score_json TEXT NOT NULL DEFAULT '';
	CREATE TABLE live_arb_log (
		id          INTEGER PRIMARY KEY,
		arb_key     TEXT    NOT NULL,
		event_id    TEXT    NOT NULL,
		sport       TEXT    NOT NULL,
		market_type TEXT    NOT NULL,
		line        REAL    NOT NULL DEFAULT 0,
		first_seen  INTEGER NOT NULL,
		last_seen   INTEGER NOT NULL,
		ended_at    INTEGER,
		end_reason  TEXT,
		first_profit REAL   NOT NULL,
		max_profit  REAL    NOT NULL,
		first_json  TEXT    NOT NULL,
		last_json   TEXT    NOT NULL,
		disagree_ms INTEGER NOT NULL DEFAULT 0,
		updates     INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX live_arb_log_event ON live_arb_log (event_id);
	CREATE INDEX live_arb_log_first ON live_arb_log (first_seen);`,
	// 25: the bookmaker limits of the bot settings (roadmap 1b, spec 2026-12-13-bot-1b-measured-limits-stake-room-design.md):
	// a JSON object {"measured": bool, "selectionCaps": {"<book>": Kč}}; '' = the defaults (measured off, no caps).
	`ALTER TABLE bot_settings ADD COLUMN limits_json TEXT NOT NULL DEFAULT '';`,
	// 26: the late-game rule (owner 2026-12-13, order fed80c78; surebettor-bot src/flows/lateGame.ts) switched on for
	// every user who has rule 1 (totals-over-first) or rule 6 (btts-yes-first) on, the rules it takes over from late in
	// a match: its switch id appended to rules_on (never twice, never past the 20 ids a user may switch on).
	`UPDATE bot_settings SET rules_on = json_insert(rules_on, '$[#]', 'late-likely-first')
	WHERE json_valid(rules_on) AND json_type(rules_on) = 'array' AND json_array_length(rules_on) < 20
		AND EXISTS (SELECT 1 FROM json_each(bot_settings.rules_on) WHERE value IN ('totals-over-first', 'btts-yes-first'))
		AND NOT EXISTS (SELECT 1 FROM json_each(bot_settings.rules_on) WHERE value = 'late-likely-first');`,
	// 27: self sign-up and subscriptions, Phase 1 (spec 2026-12-18-signup-subscriptions-admin-design.md, "Data"). Users
	// gain a staff role (owner/admin/support; users.role and its CHECK stay as they are for today's app), email
	// verification and soft delete. Plans with their prices (whole Kč per period) and entitlement keys; at most one plan
	// is "most popular". Subscriptions: one current row per user (ended_at NULL), state as stored (the effective state is
	// computed: entitlements.go), period/price NULL for Free, current_period_end = paid period end, trial end or the end
	// of free time (NULL = without end), cancel_at = when a cancelled subscription's access ends. subscription_events is
	// the timeline. audit_log is insert-only (triggers). Terms versions and acceptances, key/value settings (JSON values)
	// and staff notes per customer.
	`ALTER TABLE users ADD COLUMN staff_role TEXT CHECK (staff_role IN ('owner', 'admin', 'support'));
	ALTER TABLE users ADD COLUMN email_verified_at INTEGER;
	ALTER TABLE users ADD COLUMN deleted_at INTEGER;
	CREATE TABLE plans (
		id           INTEGER PRIMARY KEY,
		slug         TEXT    NOT NULL UNIQUE,
		name         TEXT    NOT NULL,
		visibility   TEXT    NOT NULL DEFAULT 'public' CHECK (visibility IN ('public', 'hidden', 'invite_only')),
		sort_order   INTEGER NOT NULL DEFAULT 0,
		most_popular INTEGER NOT NULL DEFAULT 0 CHECK (most_popular IN (0, 1)),
		trial_days   INTEGER NOT NULL DEFAULT 0 CHECK (trial_days = 0 OR trial_days >= 8),
		trial_price  INTEGER NOT NULL DEFAULT 0 CHECK (trial_price >= 0),
		archived_at  INTEGER,
		created_at   INTEGER NOT NULL,
		updated_at   INTEGER NOT NULL
	);
	CREATE UNIQUE INDEX plans_most_popular ON plans (most_popular) WHERE most_popular = 1;
	CREATE TABLE plan_prices (
		plan_id          INTEGER NOT NULL REFERENCES plans (id),
		period           TEXT    NOT NULL CHECK (period IN ('monthly', 'quarterly')),
		amount           INTEGER NOT NULL CHECK (amount > 0),
		provider_item_id TEXT    NOT NULL DEFAULT '',
		PRIMARY KEY (plan_id, period)
	);
	CREATE TABLE plan_entitlements (
		plan_id INTEGER NOT NULL REFERENCES plans (id),
		key     TEXT    NOT NULL CHECK (key IN ('arbs_prematch', 'arbs_live', 'value_bets', 'extension', 'telegram_alerts', 'bots', 'statistics')),
		PRIMARY KEY (plan_id, key)
	);
	CREATE TABLE subscriptions (
		id                 INTEGER PRIMARY KEY,
		user_id            INTEGER NOT NULL REFERENCES users (id),
		plan_id            INTEGER NOT NULL REFERENCES plans (id),
		period             TEXT    CHECK (period IN ('monthly', 'quarterly')),
		price              INTEGER,
		state              TEXT    NOT NULL CHECK (state IN ('trialing', 'active', 'past_due', 'free', 'expired', 'cancelled')),
		source             TEXT    NOT NULL CHECK (source IN ('self', 'invite', 'admin_grant')),
		started_at         INTEGER NOT NULL,
		current_period_end INTEGER,
		cancel_at          INTEGER,
		trial_end          INTEGER,
		ended_at           INTEGER,
		provider_ref       TEXT    NOT NULL DEFAULT '',
		updated_at         INTEGER NOT NULL
	);
	CREATE UNIQUE INDEX subscriptions_current ON subscriptions (user_id) WHERE ended_at IS NULL;
	CREATE INDEX subscriptions_user ON subscriptions (user_id, id);
	CREATE TABLE subscription_events (
		id              INTEGER PRIMARY KEY,
		subscription_id INTEGER NOT NULL REFERENCES subscriptions (id),
		user_id         INTEGER NOT NULL REFERENCES users (id),
		at              INTEGER NOT NULL,
		kind            TEXT    NOT NULL,
		actor_id        INTEGER,
		detail_json     TEXT    NOT NULL DEFAULT '{}'
	);
	CREATE INDEX subscription_events_user ON subscription_events (user_id, at);
	CREATE TABLE audit_log (
		id           INTEGER PRIMARY KEY,
		at           INTEGER NOT NULL,
		actor_kind   TEXT    NOT NULL CHECK (actor_kind IN ('staff', 'system', 'webhook')),
		actor_id     INTEGER,
		actor_email  TEXT    NOT NULL DEFAULT '',
		action       TEXT    NOT NULL,
		target_kind  TEXT    NOT NULL DEFAULT '',
		target_id    INTEGER,
		target_label TEXT    NOT NULL DEFAULT '',
		detail       TEXT    NOT NULL DEFAULT '',
		ip           TEXT    NOT NULL DEFAULT ''
	);
	CREATE INDEX audit_log_at ON audit_log (at);
	CREATE INDEX audit_log_target ON audit_log (target_kind, target_id, at);
	CREATE TRIGGER audit_log_no_update BEFORE UPDATE ON audit_log BEGIN SELECT RAISE(ABORT, 'audit_log is insert-only'); END;
	CREATE TRIGGER audit_log_no_delete BEFORE DELETE ON audit_log BEGIN SELECT RAISE(ABORT, 'audit_log is insert-only'); END;
	CREATE TABLE terms_versions (
		id           INTEGER PRIMARY KEY,
		kind         TEXT    NOT NULL CHECK (kind IN ('terms', 'privacy', 'withdrawal')),
		version      TEXT    NOT NULL,
		url          TEXT    NOT NULL DEFAULT '',
		published_at INTEGER NOT NULL,
		UNIQUE (kind, version)
	);
	CREATE TABLE terms_acceptances (
		user_id     INTEGER NOT NULL REFERENCES users (id),
		version_id  INTEGER NOT NULL REFERENCES terms_versions (id),
		accepted_at INTEGER NOT NULL,
		PRIMARY KEY (user_id, version_id)
	);
	CREATE TABLE settings (
		key        TEXT    PRIMARY KEY,
		value      TEXT    NOT NULL,
		updated_at INTEGER NOT NULL,
		updated_by INTEGER
	);
	CREATE TABLE customer_notes (
		id         INTEGER PRIMARY KEY,
		user_id    INTEGER NOT NULL REFERENCES users (id),
		author_id  INTEGER NOT NULL REFERENCES users (id),
		body       TEXT    NOT NULL,
		created_at INTEGER NOT NULL
	);
	CREATE INDEX customer_notes_user ON customer_notes (user_id, created_at);`,
	// 28: the launch plans (owner 2026-12-18: Prematch 990, Live 1 990, Pro 3 990 Kč a month, quarterly -15 %; an 8-day
	// Prematch trial for 99 Kč; Live most popular; entitlements as the mockup's plan cards), the settings' defaults
	// (sign-ups invite only, grace 5 days, no 2FA required), and the cut-over: every existing account gets a Free
	// subscription without end on Pro (source admin_grant, a "created" event, a system audit row), its email counts as
	// verified, and every admin becomes owner (audited). The statements are idempotent on the data at the
	// cut-over (running the SQL again changes nothing, billing_migrate_test.go), but migrate() never re-runs a migration
	// (user_version). The seed inserts are plain INSERT ... WHERE NOT EXISTS, not OR IGNORE, so a row that breaks a
	// CHECK constraint aborts the migration instead of being skipped. Back up accounts.db before deploying it.
	`INSERT INTO plans (slug, name, visibility, sort_order, most_popular, trial_days, trial_price, created_at, updated_at)
		SELECT v.slug, v.name, 'public', v.sort_order, v.most_popular, v.trial_days, v.trial_price,
			CAST(strftime('%s', 'now') AS INTEGER) * 1000, CAST(strftime('%s', 'now') AS INTEGER) * 1000
		FROM (
			SELECT 'prematch' AS slug, 'Prematch' AS name, 1 AS sort_order, 0 AS most_popular, 8 AS trial_days, 99 AS trial_price UNION ALL
			SELECT 'live', 'Live', 2, 1, 0, 0 UNION ALL
			SELECT 'pro', 'Pro', 3, 0, 0, 0) v
		WHERE NOT EXISTS (SELECT 1 FROM plans p WHERE p.slug = v.slug);
	INSERT INTO plan_prices (plan_id, period, amount)
		SELECT p.id, v.period, v.amount FROM plans p JOIN (
			SELECT 'prematch' AS slug, 'monthly' AS period, 990 AS amount UNION ALL
			SELECT 'prematch', 'quarterly', 2520 UNION ALL
			SELECT 'live', 'monthly', 1990 UNION ALL
			SELECT 'live', 'quarterly', 5070 UNION ALL
			SELECT 'pro', 'monthly', 3990 UNION ALL
			SELECT 'pro', 'quarterly', 10170) v ON v.slug = p.slug
		WHERE NOT EXISTS (SELECT 1 FROM plan_prices x WHERE x.plan_id = p.id AND x.period = v.period);
	INSERT INTO plan_entitlements (plan_id, key)
		SELECT p.id, v.key FROM plans p JOIN (
			SELECT 'prematch' AS slug, 'arbs_prematch' AS key UNION ALL
			SELECT 'prematch', 'value_bets' UNION ALL
			SELECT 'prematch', 'extension' UNION ALL
			SELECT 'prematch', 'telegram_alerts' UNION ALL
			SELECT 'live', 'arbs_prematch' UNION ALL
			SELECT 'live', 'arbs_live' UNION ALL
			SELECT 'live', 'value_bets' UNION ALL
			SELECT 'live', 'extension' UNION ALL
			SELECT 'live', 'telegram_alerts' UNION ALL
			SELECT 'pro', 'arbs_prematch' UNION ALL
			SELECT 'pro', 'arbs_live' UNION ALL
			SELECT 'pro', 'value_bets' UNION ALL
			SELECT 'pro', 'extension' UNION ALL
			SELECT 'pro', 'telegram_alerts' UNION ALL
			SELECT 'pro', 'bots' UNION ALL
			SELECT 'pro', 'statistics') v ON v.slug = p.slug
		WHERE NOT EXISTS (SELECT 1 FROM plan_entitlements x WHERE x.plan_id = p.id AND x.key = v.key);
	INSERT INTO settings (key, value, updated_at)
		SELECT v.key, v.value, CAST(strftime('%s', 'now') AS INTEGER) * 1000 FROM (
			SELECT 'signup_mode' AS key, '"invite_only"' AS value UNION ALL
			SELECT 'grace_days', '5' UNION ALL
			SELECT 'require_2fa', '[]') v
		WHERE NOT EXISTS (SELECT 1 FROM settings x WHERE x.key = v.key);
	UPDATE users SET email_verified_at = created_at WHERE email_verified_at IS NULL;
	UPDATE users SET staff_role = 'owner' WHERE role = 'admin' AND staff_role IS NULL;
	INSERT INTO audit_log (at, actor_kind, action, target_kind, target_id, target_label, detail)
		SELECT CAST(strftime('%s', 'now') AS INTEGER) * 1000, 'system', 'team.role_changed', 'user', u.id, u.email, 'Owner · cut-over'
		FROM users u WHERE u.staff_role = 'owner' AND NOT EXISTS (
			SELECT 1 FROM audit_log a WHERE a.actor_kind = 'system' AND a.action = 'team.role_changed' AND a.target_id = u.id);
	INSERT INTO subscriptions (user_id, plan_id, state, source, started_at, updated_at)
		SELECT u.id, (SELECT id FROM plans WHERE slug = 'pro'), 'free', 'admin_grant',
			CAST(strftime('%s', 'now') AS INTEGER) * 1000, CAST(strftime('%s', 'now') AS INTEGER) * 1000
		FROM users u WHERE NOT EXISTS (SELECT 1 FROM subscriptions s WHERE s.user_id = u.id);
	INSERT INTO subscription_events (subscription_id, user_id, at, kind, detail_json)
		SELECT s.id, s.user_id, s.started_at, 'created', json_object('plan_id', s.plan_id, 'until', NULL, 'cutover', 1)
		FROM subscriptions s WHERE s.source = 'admin_grant' AND NOT EXISTS (
			SELECT 1 FROM subscription_events e WHERE e.subscription_id = s.id);
	INSERT INTO audit_log (at, actor_kind, action, target_kind, target_id, target_label, detail)
		SELECT s.started_at, 'system', 'subscription.granted', 'user', s.user_id, u.email, 'Pro · free without end · cut-over'
		FROM subscriptions s JOIN users u ON u.id = s.user_id
		WHERE s.source = 'admin_grant' AND NOT EXISTS (
			SELECT 1 FROM audit_log a WHERE a.actor_kind = 'system' AND a.action = 'subscription.granted' AND a.target_id = s.user_id);`,
	// 29: invites carry a plan, free time and an email (Phase 2a, plan 2026-12-19-phase2-admin-redesign-2a.md). email
	// is lower-cased and registration must use it (NULL = any email); plan_id NULL and free NULL = a Phase 1 invite
	// (Free · Pro without end); free is forever, 7d, 1m or 3m, counted from sign-up.
	`ALTER TABLE invites ADD COLUMN email TEXT;
	ALTER TABLE invites ADD COLUMN plan_id INTEGER REFERENCES plans (id);
	ALTER TABLE invites ADD COLUMN free TEXT CHECK (free IS NULL OR free IN ('forever', '7d', '1m', '3m'));`,
	// 30: email, self sign-up and the customer account (Phase 3a, plan 2026-12-19-phase3-gateway-3a.md). email_log is
	// the outbox and the delivery log: queueMail inserts a rendered mail queued, RunMailer sends it (sending, then sent,
	// queued again after its backoff, or failed), Brevo's webhook moves it on (delivered, bounced, complaint); the bodies
	// hold a code or link and are cleared once it is sent or failed for good; kept 180 days. email_codes are the 6-digit
	// codes (sign-up, email change): salted hash, 5 attempts, superseded by a newer one; reset_links the emailed
	// password-reset links (token hash, single use; the staff-issued reset_codes stay as they are); both kept 30 days.
	// Sessions gain the device's user agent and masked IP (maskIP). Users gain the plan chosen before sign-up
	// ("slug:period", NULL = none) and the email a deleted account had (its email column is freed).
	`CREATE TABLE email_log (
		id              INTEGER PRIMARY KEY,
		user_id         INTEGER REFERENCES users (id),
		to_email        TEXT    NOT NULL,
		kind            TEXT    NOT NULL,
		subject         TEXT    NOT NULL,
		body_text       TEXT    NOT NULL DEFAULT '',
		body_html       TEXT    NOT NULL DEFAULT '',
		status          TEXT    NOT NULL CHECK (status IN ('queued', 'sending', 'sent', 'delivered', 'failed', 'bounced', 'complaint')),
		provider        TEXT    NOT NULL DEFAULT '',
		provider_id     TEXT    NOT NULL DEFAULT '',
		attempts        INTEGER NOT NULL DEFAULT 0,
		next_attempt_at INTEGER NOT NULL,
		last_error      TEXT    NOT NULL DEFAULT '',
		bounce_kind     TEXT    NOT NULL DEFAULT '',
		created_at      INTEGER NOT NULL,
		sent_at         INTEGER,
		delivered_at    INTEGER,
		bounced_at      INTEGER,
		updated_at      INTEGER NOT NULL
	);
	CREATE INDEX email_log_due ON email_log (next_attempt_at) WHERE status = 'queued';
	CREATE INDEX email_log_created ON email_log (created_at);
	CREATE INDEX email_log_provider ON email_log (provider_id) WHERE provider_id <> '';
	CREATE TABLE email_codes (
		id            INTEGER PRIMARY KEY,
		user_id       INTEGER NOT NULL REFERENCES users (id),
		purpose       TEXT    NOT NULL CHECK (purpose IN ('signup', 'email_change')),
		email         TEXT    NOT NULL,
		code_hash     TEXT    NOT NULL,
		salt          TEXT    NOT NULL,
		attempts      INTEGER NOT NULL DEFAULT 0,
		created_at    INTEGER NOT NULL,
		expires_at    INTEGER NOT NULL,
		used_at       INTEGER,
		superseded_at INTEGER
	);
	CREATE INDEX email_codes_user ON email_codes (user_id, purpose, id);
	CREATE TABLE reset_links (
		id         INTEGER PRIMARY KEY,
		user_id    INTEGER NOT NULL REFERENCES users (id),
		token_hash TEXT    NOT NULL UNIQUE,
		ip         TEXT    NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL,
		used_at    INTEGER
	);
	CREATE INDEX reset_links_user ON reset_links (user_id, id);
	ALTER TABLE sessions ADD COLUMN user_agent TEXT NOT NULL DEFAULT '';
	ALTER TABLE sessions ADD COLUMN ip TEXT NOT NULL DEFAULT '';
	ALTER TABLE users ADD COLUMN signup_plan TEXT;
	ALTER TABLE users ADD COLUMN deleted_email TEXT;`,
	// 31: the address an emailed reset link went to (security review 2, C1): a link only works while it is still the
	// account's email, so a link mailed to a former address is dead after an email change. NULL (links made before) =
	// no address: never usable.
	`ALTER TABLE reset_links ADD COLUMN email TEXT;`,
	// 32: email_unproven_at (security review 3, C2): Unix ms an account was made without a mailbox proof (sign-up or
	// email change while EMAIL_PROVIDER=off). NULL = the address was proven, or is a classic unverified sign-up. Any
	// mailbox proof (a verified code, a redeemed reset link) clears it.
	`ALTER TABLE users ADD COLUMN email_unproven_at INTEGER;`,
	// 33: payments, Phase 4a (plan 2026-12-20-phase4-gateway-4a.md). plan_offers maps a plan's offer (monthly,
	// quarterly, trial) to its FAPI sales form (numeric id for discount-code assignment, path for the form script, item
	// code for matching). coupons are ours and mirrored to FAPI discount codes (provider_id); one redemption per account.
	// checkouts are a customer's purchase attempts: new (FAPI form) or upgrade (an invoice we create); token = the FAPI
	// custom field value. payments: one row per FAPI invoice (provider_invoice_id UNIQUE: the idempotency key of every
	// webhook and reconcile), provider_document_id = the tax document (PDF, credit-note parent), flag = odd money for
	// Needs attention (flag_resolved_* = staff settled it; the flag stays for the history), provider_periodic_id = the FAPI periodic invoice of an unmatched payment that carries our item code (stopped, "recurring"). refunds are written before the FAPI call and never retried blindly (status unknown = staff
	// check). provider_events = every webhook delivery and our answer (Settings card, webhook health). provider_tasks =
	// FAPI writes queued by a committed state change, run by RunBilling with backoff (skipped = staff settled a failed one;
	// provider_tasks_open serves the order check over a subscription's unsettled tasks; settled ones pruned after 180 days). billing_mails dedupes reminders;
	// mrr_snapshots = one row a day for the MRR chart and churn. Subscriptions gain the change scheduled for the next
	// renewal (pending_*; pending_from = the period end from which the renewal invoice must charge it), the cancel reason, the first payment (withdrawal window), the coupon, a renewal count
	// and what the issued next invoice charges as far as we know (open_inv_*: what update_open_invoice last wrote to FAPI, open_inv_id =
	// that invoice; or what the invoice FAPI had issued before a change of ours charges; cleared at each renewal);
	// provider_ref (FAPI periodic invoice id) becomes unique when set. Users gain billing details (JSON) and the FAPI
	// client id. Settings: issuer, series and card gateway are placeholders until the owner's company exists (P0-4).
	`CREATE TABLE coupons (
		id          INTEGER PRIMARY KEY,
		code        TEXT    NOT NULL UNIQUE,
		kind        TEXT    NOT NULL CHECK (kind IN ('percent', 'amount')),
		value       INTEGER NOT NULL CHECK (value > 0),
		duration    TEXT    NOT NULL CHECK (duration IN ('first', 'every')),
		plan_ids    TEXT    NOT NULL DEFAULT '[]',
		max_uses    INTEGER CHECK (max_uses IS NULL OR max_uses > 0),
		expires_at  INTEGER,
		active      INTEGER NOT NULL DEFAULT 1 CHECK (active IN (0, 1)),
		provider_id INTEGER,
		created_at  INTEGER NOT NULL,
		updated_at  INTEGER NOT NULL,
		CHECK (kind <> 'percent' OR value <= 100)
	);
	CREATE TABLE coupon_redemptions (
		coupon_id   INTEGER NOT NULL REFERENCES coupons (id),
		user_id     INTEGER NOT NULL REFERENCES users (id),
		checkout_id INTEGER NOT NULL,
		at          INTEGER NOT NULL,
		PRIMARY KEY (coupon_id, user_id)
	);
	CREATE TABLE plan_offers (
		plan_id   INTEGER NOT NULL REFERENCES plans (id),
		kind      TEXT    NOT NULL CHECK (kind IN ('monthly', 'quarterly', 'trial')),
		form_id   INTEGER NOT NULL CHECK (form_id > 0),
		form_path TEXT    NOT NULL,
		item_code TEXT    NOT NULL DEFAULT '',
		PRIMARY KEY (plan_id, kind)
	);
	CREATE TABLE checkouts (
		id                  INTEGER PRIMARY KEY,
		token               TEXT    NOT NULL UNIQUE,
		user_id             INTEGER NOT NULL REFERENCES users (id),
		kind                TEXT    NOT NULL CHECK (kind IN ('new', 'upgrade')),
		plan_id             INTEGER NOT NULL REFERENCES plans (id),
		period              TEXT    NOT NULL CHECK (period IN ('monthly', 'quarterly')),
		trial               INTEGER NOT NULL DEFAULT 0 CHECK (trial IN (0, 1)),
		coupon_id           INTEGER REFERENCES coupons (id),
		amount_due          INTEGER NOT NULL,
		then_amount         INTEGER NOT NULL,
		subscription_id     INTEGER REFERENCES subscriptions (id),
		period_end          INTEGER,
		status              TEXT    NOT NULL CHECK (status IN ('pending', 'paid', 'failed', 'expired')),
		provider_invoice_id INTEGER,
		provider_path       TEXT    NOT NULL DEFAULT '',
		pay_url             TEXT    NOT NULL DEFAULT '',
		failure             TEXT    NOT NULL DEFAULT '',
		created_at          INTEGER NOT NULL,
		updated_at          INTEGER NOT NULL
	);
	CREATE INDEX checkouts_user ON checkouts (user_id, id);
	CREATE INDEX checkouts_pending ON checkouts (created_at) WHERE status = 'pending';
	CREATE UNIQUE INDEX checkouts_invoice ON checkouts (provider_invoice_id) WHERE provider_invoice_id IS NOT NULL;
	CREATE TABLE payments (
		id                   INTEGER PRIMARY KEY,
		user_id              INTEGER NOT NULL REFERENCES users (id),
		subscription_id      INTEGER REFERENCES subscriptions (id),
		checkout_id          INTEGER REFERENCES checkouts (id),
		kind                 TEXT    NOT NULL CHECK (kind IN ('trial', 'first', 'renewal', 'upgrade')),
		plan_id              INTEGER REFERENCES plans (id),
		period               TEXT,
		amount               INTEGER NOT NULL,
		status               TEXT    NOT NULL CHECK (status IN ('pending', 'paid', 'failed', 'cancelled', 'refunded', 'partially_refunded')),
		method               TEXT    NOT NULL DEFAULT '',
		provider_invoice_id  INTEGER NOT NULL UNIQUE,
		provider_document_id INTEGER,
		provider_payment_id  INTEGER,
		provider_periodic_id INTEGER,
		invoice_no           TEXT    NOT NULL DEFAULT '',
		failure              TEXT    NOT NULL DEFAULT '',
		retries              INTEGER NOT NULL DEFAULT 0,
		last_failed_at       INTEGER,
		refunded             INTEGER NOT NULL DEFAULT 0,
		flag_resolved_at     INTEGER,
		flag_resolved_by     INTEGER REFERENCES users (id),
		flag_note            TEXT    NOT NULL DEFAULT '',
		flag                 TEXT    NOT NULL DEFAULT '' CHECK (flag IN ('', 'amount_mismatch', 'offer_mismatch', 'paid_after_end', 'charged_after_cancel', 'double_purchase', 'unmatched', 'change_not_charged', 'account_deleted', 'upgrade_stale', 'coupon_overused')),
		created_at           INTEGER NOT NULL,
		paid_at              INTEGER,
		updated_at           INTEGER NOT NULL
	);
	CREATE INDEX payments_user ON payments (user_id, created_at);
	CREATE INDEX payments_created ON payments (created_at);
	CREATE INDEX payments_subscription ON payments (subscription_id, created_at);
	CREATE TABLE refunds (
		id                      INTEGER PRIMARY KEY,
		payment_id              INTEGER NOT NULL REFERENCES payments (id),
		user_id                 INTEGER NOT NULL REFERENCES users (id),
		kind                    TEXT    NOT NULL CHECK (kind IN ('staff', 'withdrawal', 'cancel', 'fapi')),
		amount                  INTEGER NOT NULL CHECK (amount > 0),
		reason                  TEXT    NOT NULL DEFAULT '',
		status                  TEXT    NOT NULL CHECK (status IN ('requesting', 'done', 'failed', 'unknown')),
		credit_note_no          TEXT    NOT NULL DEFAULT '',
		provider_credit_note_id INTEGER UNIQUE,
		error                   TEXT    NOT NULL DEFAULT '',
		actor_id                INTEGER REFERENCES users (id),
		created_at              INTEGER NOT NULL,
		updated_at              INTEGER NOT NULL
	);
	CREATE TABLE unmatched_payments (
		id                  INTEGER PRIMARY KEY,
		provider_invoice_id INTEGER NOT NULL UNIQUE,
		provider_client_id  INTEGER,
		email               TEXT    NOT NULL DEFAULT '',
		amount              INTEGER NOT NULL,
		invoice_no          TEXT    NOT NULL DEFAULT '',
		provider_periodic_id INTEGER,
		created_at          INTEGER NOT NULL,
		resolved_at         INTEGER,
		resolved_by         INTEGER REFERENCES users (id),
		note                TEXT    NOT NULL DEFAULT ''
	);
	CREATE INDEX refunds_payment ON refunds (payment_id);
	CREATE UNIQUE INDEX refunds_once ON refunds (payment_id) WHERE kind IN ('withdrawal', 'cancel') AND status <> 'failed';
	CREATE INDEX refunds_created ON refunds (created_at);
	CREATE TABLE provider_events (
		id      INTEGER PRIMARY KEY,
		channel TEXT    NOT NULL CHECK (channel IN ('paid', 'cancelled', 'alert', 'form', 'return', 'reconcile', 'test')),
		ext_id  TEXT    NOT NULL DEFAULT '',
		status  INTEGER NOT NULL,
		outcome TEXT    NOT NULL DEFAULT '',
		error   TEXT    NOT NULL DEFAULT '',
		at      INTEGER NOT NULL
	);
	CREATE INDEX provider_events_at ON provider_events (at);
	CREATE INDEX provider_events_ext ON provider_events (channel, ext_id);
	CREATE TABLE provider_alerts (
		alert_id INTEGER PRIMARY KEY,
		at       INTEGER NOT NULL
	);
	CREATE TABLE provider_tasks (
		id              INTEGER PRIMARY KEY,
		kind            TEXT    NOT NULL,
		subscription_id INTEGER REFERENCES subscriptions (id),
		args_json       TEXT    NOT NULL DEFAULT '{}',
		status          TEXT    NOT NULL CHECK (status IN ('queued', 'running', 'done', 'failed', 'skipped')),
		attempts        INTEGER NOT NULL DEFAULT 0,
		next_attempt_at INTEGER NOT NULL,
		last_error      TEXT    NOT NULL DEFAULT '',
		created_at      INTEGER NOT NULL,
		updated_at      INTEGER NOT NULL
	);
	CREATE INDEX provider_tasks_due ON provider_tasks (next_attempt_at) WHERE status = 'queued';
	CREATE INDEX provider_tasks_open ON provider_tasks (subscription_id, id) WHERE status IN ('queued', 'running', 'failed');
	CREATE TABLE billing_mails (
		subscription_id INTEGER NOT NULL REFERENCES subscriptions (id),
		kind            TEXT    NOT NULL,
		ref             INTEGER NOT NULL,
		at              INTEGER NOT NULL,
		PRIMARY KEY (subscription_id, kind, ref)
	);
	CREATE TABLE mrr_snapshots (
		day      TEXT    PRIMARY KEY,
		mrr      INTEGER NOT NULL,
		paying   INTEGER NOT NULL,
		trialing INTEGER NOT NULL,
		at       INTEGER NOT NULL
	);
	ALTER TABLE subscriptions ADD COLUMN pending_plan_id INTEGER REFERENCES plans (id);
	ALTER TABLE subscriptions ADD COLUMN pending_period TEXT CHECK (pending_period IS NULL OR pending_period IN ('monthly', 'quarterly'));
	ALTER TABLE subscriptions ADD COLUMN pending_price INTEGER;
	ALTER TABLE subscriptions ADD COLUMN pending_from INTEGER;
	ALTER TABLE subscriptions ADD COLUMN cancel_reason TEXT NOT NULL DEFAULT '';
	ALTER TABLE subscriptions ADD COLUMN first_paid_at INTEGER;
	ALTER TABLE subscriptions ADD COLUMN coupon_id INTEGER REFERENCES coupons (id);
	ALTER TABLE subscriptions ADD COLUMN renewals INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE subscriptions ADD COLUMN open_inv_plan_id INTEGER REFERENCES plans (id);
	ALTER TABLE subscriptions ADD COLUMN open_inv_period TEXT CHECK (open_inv_period IS NULL OR open_inv_period IN ('monthly', 'quarterly'));
	ALTER TABLE subscriptions ADD COLUMN open_inv_price INTEGER;
	ALTER TABLE subscriptions ADD COLUMN open_inv_id INTEGER;
	CREATE UNIQUE INDEX subscriptions_provider ON subscriptions (provider_ref) WHERE provider_ref <> '';
	ALTER TABLE users ADD COLUMN billing_json TEXT NOT NULL DEFAULT '';
	ALTER TABLE users ADD COLUMN provider_client_id INTEGER;
	INSERT INTO settings (key, value, updated_at)
		SELECT v.key, v.value, CAST(strftime('%s', 'now') AS INTEGER) * 1000 FROM (
			SELECT 'issuer' AS key, '{"name":"SureBetter s.r.o. (doplnit)","ico":"00000000","dic":"CZ00000000","vat_payer":false,"address":"Adresa (doplnit)"}' AS value UNION ALL
			SELECT 'invoice_series', '"SB-RRRR-"' UNION ALL
			SELECT 'credit_note_series', '"SB-D-RRRR-"' UNION ALL
			SELECT 'card_gateway', '"Comgate"' UNION ALL
			SELECT 'payments_paused', 'false') v
		WHERE NOT EXISTS (SELECT 1 FROM settings x WHERE x.key = v.key);`,
}

// OpenDB opens the accounts database at path (creating the file and its directory if needed)
// and applies pending migrations.
func OpenDB(path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection: SQLite has a single writer anyway, and this keeps every statement
	// on a connection that ran the pragmas above.
	db.SetMaxOpenConns(1)
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func migrate(db *sql.DB) error {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	for i := version; i < len(migrations); i++ {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: set version: %w", i+1, err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}
