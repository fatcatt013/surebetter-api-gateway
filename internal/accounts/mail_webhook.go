package accounts

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// SetBrevoWebhookSecret sets the shared secret of POST /api/hooks/brevo ("" = the route answers 404).
func (s *Service) SetBrevoWebhookSecret(secret string) { s.brevoSecret = strings.TrimSpace(secret) }

// HooksHandler serves /api/hooks/*: provider callbacks. They come from the provider, not a browser, so they are outside
// CSRF and sessions and check their own secret. Mount it on /api/hooks/.
func (s *Service) HooksHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/hooks/brevo", s.handleBrevoHook)
	mux.HandleFunc("POST /api/hooks/fapi/{channel}", s.handleFAPIHook)
	return mux
}

// brevoEvent is one Brevo transactional webhook event (only the fields used).
type brevoEvent struct {
	Event     string `json:"event"`
	MessageID string `json:"message-id"`
	Reason    string `json:"reason"`
	TsEvent   int64  `json:"ts_event"` // Unix seconds
}

func (s *Service) handleBrevoHook(w http.ResponseWriter, r *http.Request) {
	if s.brevoSecret == "" {
		writeErr(w, http.StatusNotFound, "not_found")
		return
	}
	got := r.URL.Query().Get("token")
	if h, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		got = h
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(s.brevoSecret)) != 1 {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	if err != nil {
		writeErr(w, http.StatusRequestEntityTooLarge, "too_large")
		return
	}
	raw = bytes.TrimSpace(raw)
	var events []brevoEvent
	if len(raw) > 0 && raw[0] == '[' {
		err = json.Unmarshal(raw, &events)
	} else {
		var ev brevoEvent
		err = json.Unmarshal(raw, &ev)
		events = []brevoEvent{ev}
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json")
		return
	}
	for _, ev := range events {
		if err := s.recordMailEvent(ev); err != nil {
			internalError(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// recordMailEvent applies one delivery event to the email_log row with its provider id. Replays change nothing more; a
// late "delivered" never undoes a bounce; unknown ids and other events are ignored.
func (s *Service) recordMailEvent(ev brevoEvent) error {
	id := strings.Trim(ev.MessageID, "<> ")
	if id == "" {
		return nil
	}
	now := s.nowMs()
	at := now
	if ev.TsEvent > 0 {
		at = ev.TsEvent * 1000
	}
	reason := clip(ev.Reason, 300)
	var q string
	var args []any
	switch ev.Event {
	case "delivered":
		q, args = `UPDATE email_log SET status = 'delivered', bounce_kind = '', last_error = '', delivered_at = COALESCE(delivered_at, ?), updated_at = ?
			WHERE provider_id <> '' AND provider_id = ? AND status = 'sent'`, []any{at, now, id}
	case "hard_bounce", "invalid_email", "blocked":
		q, args = `UPDATE email_log SET status = 'bounced', bounce_kind = ?, bounced_at = COALESCE(bounced_at, ?), last_error = ?,
			updated_at = ? WHERE provider_id <> '' AND provider_id = ? AND status IN ('sent', 'delivered', 'bounced')`, []any{ev.Event, at, reason, now, id}
	case "spam":
		q, args = `UPDATE email_log SET status = 'complaint', bounce_kind = 'spam', updated_at = ?
			WHERE provider_id <> '' AND provider_id = ? AND status IN ('sent', 'delivered')`, []any{now, id}
	case "soft_bounce", "deferred":
		q, args = `UPDATE email_log SET bounce_kind = ?, last_error = ?, updated_at = ?
			WHERE provider_id <> '' AND provider_id = ? AND status IN ('sent', 'delivered')`, []any{ev.Event, reason, now, id}
	case "error":
		q, args = `UPDATE email_log SET status = 'failed', last_error = ?, updated_at = ? WHERE provider_id <> '' AND provider_id = ? AND status = 'sent'`,
			[]any{clip("brevo error: "+ev.Reason, 300), now, id}
	default:
		return nil
	}
	_, err := s.db.Exec(q, args...)
	return err
}
