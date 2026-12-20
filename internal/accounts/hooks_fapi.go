package accounts

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/rs/zerolog/log"
)

var errUnknownChannel = errors.New("unknown channel")

// handleFAPIHook is POST /api/hooks/fapi/{channel}?token=… (outside CSRF, Decision 7). FAPI's global webhooks and
// form actions post form-encoded id (time, security ignored: we fetch back); alerts post JSON.
func (s *Service) handleFAPIHook(w http.ResponseWriter, r *http.Request) {
	if s.pay == nil || s.pay.cfg.WebhookSecret == "" ||
		subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("token")), []byte(s.pay.cfg.WebhookSecret)) != 1 {
		http.NotFound(w, r)
		return
	}
	channel := r.PathValue("channel")
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var outcome, ext string
	var err error
	switch channel {
	case "paid", "cancelled":
		id, ok := formID(r)
		if !ok {
			writeErr(w, http.StatusBadRequest, "bad_id")
			return
		}
		ext = strconv.FormatInt(id, 10)
		outcome, err = s.processInvoice(id)
	case "alert":
		var a fapiAlert
		if err := json.NewDecoder(r.Body).Decode(&a); err != nil || a.ID <= 0 {
			writeErr(w, http.StatusBadRequest, "bad_alert")
			return
		}
		ext = strconv.FormatInt(a.ID, 10)
		outcome, err = s.processAlert(a)
	case "form":
		id, ok := formID(r)
		if !ok {
			writeErr(w, http.StatusBadRequest, "bad_id")
			return
		}
		event := r.URL.Query().Get("event")
		ext = event + ":" + strconv.FormatInt(id, 10)
		outcome, err = s.processFormAction(event, id)
	case "test": // Settings › Send test webhook (SendTestWebhook): proves the route and the token, changes nothing
		ext, outcome = "test", "test"
	default:
		http.NotFound(w, r)
		return
	}
	status := http.StatusOK
	if err != nil {
		status = http.StatusInternalServerError
		log.Error().Err(err).Str("channel", channel).Str("id", ext).Msg("billing: webhook not applied; FAPI will retry")
	}
	s.recordProviderEvent(channel, ext, status, outcome, err)
	writeJSON(w, status, map[string]string{"outcome": outcome})
}

// formID reads the form-encoded id of a FAPI webhook.
func formID(r *http.Request) (int64, bool) {
	if err := r.ParseForm(); err != nil {
		return 0, false
	}
	id, err := strconv.ParseInt(r.PostForm.Get("id"), 10, 64)
	return id, err == nil && id > 0
}

// recordProviderEvent stores one delivery (the Settings card, webhook health); a failure is logged.
func (s *Service) recordProviderEvent(channel, ext string, status int, outcome string, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
		if len(msg) > 300 {
			msg = msg[:300]
		}
	}
	if _, e := s.db.Exec(`INSERT INTO provider_events (channel, ext_id, status, outcome, error, at) VALUES (?, ?, ?, ?, ?, ?)`,
		channel, ext, status, outcome, msg, s.nowMs()); e != nil {
		log.Error().Err(e).Msg("billing: record provider event")
	}
}

// WebhookHealth is the Settings card's "Last webhook" and Needs attention's provider_webhook_failing.
type WebhookHealth struct {
	LastAt      *int64 `json:"last_at"`
	LastChannel string `json:"last_channel"`
	LastStatus  int    `json:"last_status"`
	LastOutcome string `json:"last_outcome"`
	Failing     bool   `json:"failing"`       // the newest delivery failed, or ≥ 3 failures in the last hour with no success after
	Failures    int    `json:"failures"`      // failures since the last success
	FailingFrom *int64 `json:"failing_since"` // the first of them
	LastTestAt  *int64 `json:"last_test_at"`  // the last test delivery received (Send test webhook); not counted above
}

// webhookChannels are FAPI's own webhook deliveries: the only events webhook health counts (review 2, minor 5: a
// return page, a test delivery or a reconcile pass proves nothing about FAPI reaching us, nor resets the failures).
const webhookChannels = `('paid', 'cancelled', 'alert', 'form')`

// webhookHealth reads FAPI's webhook deliveries.
func (s *Service) webhookHealth(q querier) (WebhookHealth, error) {
	var h WebhookHealth
	var at int64
	var test sql.NullInt64
	if err := q.QueryRow(`SELECT MAX(at) FROM provider_events WHERE channel = 'test' AND status < 300`).Scan(&test); err != nil {
		return h, err
	}
	h.LastTestAt = nullable(test)
	err := q.QueryRow(`SELECT at, channel, status, outcome FROM provider_events WHERE channel IN ` + webhookChannels + ` ORDER BY id DESC LIMIT 1`).
		Scan(&at, &h.LastChannel, &h.LastStatus, &h.LastOutcome)
	if errors.Is(err, sql.ErrNoRows) {
		return h, nil
	}
	if err != nil {
		return h, err
	}
	h.LastAt = &at
	var since sql.NullInt64
	if err := q.QueryRow(`SELECT COUNT(*), MIN(at) FROM provider_events WHERE status >= 300 AND channel IN `+webhookChannels+`
		AND id > COALESCE((SELECT MAX(id) FROM provider_events WHERE status < 300 AND channel IN `+webhookChannels+`), 0)`).Scan(&h.Failures, &since); err != nil {
		return h, err
	}
	h.FailingFrom = nullable(since)
	h.Failing = h.LastStatus >= 300 || (h.Failures >= 3 && since.Int64 >= s.nowMs()-3_600_000)
	return h, nil
}
