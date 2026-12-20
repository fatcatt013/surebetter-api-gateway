package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

// CookieName is the session cookie. Its Max-Age is long; the server-side expiry (30 days,
// extended on use) is what ends a session.
const CookieName = "sb_session"

const cookieMaxAge = 400 * 24 * time.Hour

type principalKey struct{}

// PrincipalFrom returns the principal RequireAuth stored on the request context.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

func principal(r *http.Request) Principal {
	p, _ := PrincipalFrom(r.Context())
	return p
}

// Authenticate resolves a request's credential. When an Authorization header is present only
// the Bearer extension code counts and the cookie is ignored, so CSRF may trust such requests.
func (s *Service) Authenticate(r *http.Request) (Principal, bool, error) {
	if h := r.Header.Get("Authorization"); h != "" {
		code, ok := strings.CutPrefix(h, "Bearer ")
		if !ok {
			return Principal{}, false, nil
		}
		return s.AuthenticateCode(code)
	}
	c, err := r.Cookie(CookieName)
	if err != nil || c.Value == "" {
		return Principal{}, false, nil
	}
	return s.authenticateSession(c.Value, clientIP(r))
}

// RequireAuth admits a session cookie or an extension code. A principal an outer middleware of this package already
// resolved (RequireEntitlement) is used as it is, so a request authenticates once.
func (s *Service) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := PrincipalFrom(r.Context()); ok {
			next.ServeHTTP(w, r)
			return
		}
		p, ok, err := s.Authenticate(r)
		if err != nil {
			authError(w, err)
			return
		}
		if !ok {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}

// RequireEntitlement lets a request through when its credential's account has every entitlement in need; a signed-in
// account without them gets 403 plan_required. A request without a valid credential passes on untouched, so the
// routes behind keep their own answers and their order (401, session_required, bot_code_required, the bot logins'
// gates). The principal it resolved stays on the request for RequireAuth.
func (s *Service) RequireEntitlement(need Entitlements, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok, err := s.Authenticate(r)
		if err != nil {
			authError(w, err)
			return
		}
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		if !p.Ent.Has(need) {
			writeErr(w, http.StatusForbidden, ErrPlanRequired.Error())
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}

// RequireEntitlementExceptBotCode is RequireEntitlement, except that a bot code passes without the entitlement: the
// agent reports what it placed and must never be refused for its owner's plan (the pause is the gate).
func (s *Service) RequireEntitlementExceptBotCode(need Entitlements, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok, err := s.Authenticate(r)
		if err != nil {
			authError(w, err)
			return
		}
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		if !p.Ent.Has(need) && !(p.CodeID != 0 && p.CodeKind == KindBot) {
			writeErr(w, http.StatusForbidden, ErrPlanRequired.Error())
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}

// RequireSession admits only a signed-in browser session (extension codes are read-only).
func (s *Service) RequireSession(next http.Handler) http.Handler {
	return s.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if principal(r).SessionID == 0 {
			writeErr(w, http.StatusForbidden, "session_required")
			return
		}
		next.ServeHTTP(w, r)
	}))
}

// RequireAdmin admits only an admin's browser session.
func (s *Service) RequireAdmin(next http.Handler) http.Handler {
	return s.RequireSession(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !principal(r).IsAdmin() {
			writeErr(w, http.StatusForbidden, "forbidden")
			return
		}
		next.ServeHTTP(w, r)
	}))
}

// RequireBotCode admits only a bot code (Authorization: Bearer SBX-… of kind "bot"). Sessions and
// extension codes get 403 bot_code_required.
func (s *Service) RequireBotCode(next http.Handler) http.Handler {
	return s.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p := principal(r); p.CodeID == 0 || p.CodeKind != KindBot {
			writeErr(w, http.StatusForbidden, "bot_code_required")
			return
		}
		next.ServeHTTP(w, r)
	}))
}

// SameHost reports whether origin (an Origin header value) names the request's host. Ports are
// ignored: nginx forwards Host without the port, and another port on the same host is the same site.
func SameHost(origin string, r *http.Request) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" {
		return false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.EqualFold(u.Hostname(), host)
}

// CSRF rejects state-changing browser requests from other sites: they need an Origin naming
// this host and, for POST/PUT, a JSON content type (which a plain HTML form cannot send).
// Requests with a Bearer Authorization header are exempt: Authenticate then ignores the cookie
// (a browser cannot attach one cross-site without a CORS preflight, which gets no CORS answer).
func CSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			if !SameHost(r.Header.Get("Origin"), r) {
				writeErr(w, http.StatusForbidden, "bad_origin")
				return
			}
			if (r.Method == http.MethodPost || r.Method == http.MethodPut) &&
				!isJSON(r.Header.Get("Content-Type")) {
				writeErr(w, http.StatusUnsupportedMediaType, "json_required")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   int(cookieMaxAge.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.Header.Get("X-Forwarded-Proto") == "https",
	})
}

func clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: CookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: r.Header.Get("X-Forwarded-Proto") == "https"})
}

// clientIP: nginx's X-Real-IP, else the TCP peer.
func clientIP(r *http.Request) string {
	if ip := strings.TrimSpace(r.Header.Get("X-Real-IP")); ip != "" {
		return ip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ClientIP is clientIP for routes outside this package: nginx's X-Real-IP, else the TCP peer.
func ClientIP(r *http.Request) string { return clientIP(r) }

// decodeJSON reads a JSON body of at most max bytes; an empty body leaves v unchanged.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any, max int64) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, max)).Decode(v)
	if err == nil || errors.Is(err, io.EOF) {
		return true
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		writeErr(w, http.StatusRequestEntityTooLarge, "too_large")
		return false
	}
	writeErr(w, http.StatusBadRequest, "invalid_json")
	return false
}

// SecureRequest: the request came over TLS (r.TLS, or nginx's X-Forwarded-Proto: exactly one value, exactly "https"),
// or allowHTTP (BOT_LOGINS_ALLOW_HTTP=1, development).
func SecureRequest(r *http.Request, allowHTTP bool) bool {
	if allowHTTP || r.TLS != nil {
		return true
	}
	v := r.Header.Values("X-Forwarded-Proto")
	return len(v) == 1 && v[0] == "https"
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusNotFound, "not_found")
		return 0, false
	}
	return id, true
}

// pathInt reads path value name as a positive id; 404 not_found otherwise.
func pathInt(w http.ResponseWriter, r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusNotFound, "not_found")
		return 0, false
	}
	return id, true
}

// queryInt reads query value name as an integer (0 when absent); false (400 bad_query answered) when malformed.
func queryInt(w http.ResponseWriter, r *http.Request, name string) (int64, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		writeErr(w, http.StatusBadRequest, "bad_query")
		return 0, false
	}
	return n, true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// WriteJSON, WriteError and DecodeJSON let routes outside this package (cmd/gateway's bot API)
// answer exactly like the accounts API.
func WriteJSON(w http.ResponseWriter, code int, v any) { writeJSON(w, code, v) }

func WriteError(w http.ResponseWriter, code int, msg string) { writeErr(w, code, msg) }

func DecodeJSON(w http.ResponseWriter, r *http.Request, v any, max int64) bool {
	return decodeJSON(w, r, v, max)
}

func internalError(w http.ResponseWriter, err error) {
	log.Error().Err(err).Msg("accounts: internal error")
	writeErr(w, http.StatusInternalServerError, "internal")
}

// writeServiceError maps service errors to HTTP answers ({"error": <code>} bodies).
func writeServiceError(w http.ResponseWriter, err error) {
	var locked *LockedError
	var inv *InviteError
	var field *FieldError
	var wrong *CodeWrongError
	var soon *TooSoonError
	var unverified *UnverifiedError
	var coupon *CouponError
	switch {
	case errors.As(err, &locked):
		secs := int(math.Ceil(locked.RetryAfter.Seconds()))
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "locked", "retry_after": secs})
	case errors.As(err, &inv):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invite_invalid", "reason": inv.Status})
	case errors.As(err, &coupon):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "coupon_invalid", "reason": coupon.Reason})
	case errors.As(err, &field):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_value", "field": field.Field})
	case errors.As(err, &wrong):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "code_wrong", "attempts_left": wrong.AttemptsLeft})
	case errors.As(err, &soon):
		n := secs(soon.RetryAfter)
		w.Header().Set("Retry-After", strconv.Itoa(n))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too_soon", "retry_after": n, "resend_after": n})
	case errors.As(err, &unverified):
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "email_unverified", "email": unverified.Email,
			"resend_after": secs(unverified.ResendAfter)})
	case errors.Is(err, ErrSignupsClosed):
		writeErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, ErrEmailOff):
		writeErr(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, ErrTermsUnpublished):
		writeErr(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, ErrCodeExpired), errors.Is(err, ErrCodeLocked), errors.Is(err, ErrCodeInvalid):
		writeErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrForbidden):
		writeErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, ErrPaidSubscription), errors.Is(err, ErrNothingToGrant), errors.Is(err, ErrPlanDiffers),
		errors.Is(err, ErrPlanArchived), errors.Is(err, ErrNotFree), errors.Is(err, ErrNoSubscription),
		errors.Is(err, ErrSamePlan), errors.Is(err, ErrLastOwner), errors.Is(err, ErrAlreadyStaff),
		errors.Is(err, ErrVersionExists), errors.Is(err, ErrUserDisabled), errors.Is(err, ErrBotOrdersOpen):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrEmailTaken), errors.Is(err, ErrUserUnverified), errors.Is(err, ErrAlreadyVerified):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrInvalidCredentials):
		writeErr(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, ErrDisabled):
		writeErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, ErrPlanRequired):
		writeErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, ErrNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrCodeRevoked), errors.Is(err, ErrNotViewable):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrTooLarge):
		writeErr(w, http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, ErrInvalidEmail), errors.Is(err, ErrWeakPassword), errors.Is(err, ErrWrongPassword), errors.Is(err, ErrResetInvalid),
		errors.Is(err, ErrResetExpired), errors.Is(err, ErrResetUsed),
		errors.Is(err, ErrUnknownKey), errors.Is(err, ErrBadValue), errors.Is(err, ErrBadName),
		errors.Is(err, ErrBadRole), errors.Is(err, ErrSelf), errors.Is(err, ErrBadKind), errors.Is(err, ErrInviteEmail),
		errors.Is(err, ErrCurrentSession):
		writeErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrPaymentsOff), errors.Is(err, ErrPaymentsPaused):
		writeErr(w, http.StatusServiceUnavailable, errCode(err))
	case errors.Is(err, ErrProvider):
		writeErr(w, http.StatusBadGateway, "provider_error")
	case errors.Is(err, ErrNotSellable), errors.Is(err, ErrTrialNotAvailable), errors.Is(err, ErrAlreadySubscribed),
		errors.Is(err, ErrCheckoutClosed), errors.Is(err, ErrNoTaxDocument), errors.Is(err, ErrPayLinkUnavailable),
		errors.Is(err, ErrNotWithdrawable), errors.Is(err, ErrNothingPending), errors.Is(err, ErrNotPaid),
		errors.Is(err, ErrPastDue), errors.Is(err, ErrAlreadyCancelled), errors.Is(err, ErrCouponLocked), errors.Is(err, ErrRefundInFlight),
		errors.Is(err, ErrAlreadyRefunded), errors.Is(err, ErrWithdrawAfterUpgrade), errors.Is(err, ErrRenewalPending),
		errors.Is(err, ErrStopStillNeeded):
		writeErr(w, http.StatusConflict, errCode(err))
	case errors.Is(err, ErrRefundTooLarge), errors.Is(err, ErrConsentRequired):
		writeErr(w, http.StatusBadRequest, errCode(err))
	default:
		internalError(w, err)
	}
}

func isJSON(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && mt == "application/json"
}

// authError answers a failed Authenticate: 403 plan_required for an extension code whose account lacks extension
// (the extension keeps its code), else 500.
func authError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrPlanRequired) {
		writeErr(w, http.StatusForbidden, ErrPlanRequired.Error())
		return
	}
	internalError(w, err)
}

// errCode is the API code of a (possibly wrapped) sentinel error: the text before the first ':'.
func errCode(err error) string {
	code, _, _ := strings.Cut(err.Error(), ":")
	return code
}
