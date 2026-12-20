package accounts

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/rs/zerolog/log"
)

const smallBody = 16 << 10

// Handler serves /api/auth/*, /api/me/* and /api/admin/*, behind CSRF. Mount it on those three
// prefixes.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	open := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, h) }
	auth := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, s.RequireAuth(h)) }
	session := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, s.RequireSession(h)) }
	staff := func(perm Permission, pattern string, h http.HandlerFunc) {
		mux.Handle(pattern, s.RequireStaff(perm, h))
	}

	open("POST /api/auth/invite/check", s.handleInviteCheck)
	open("POST /api/auth/register", s.handleRegister)
	open("POST /api/auth/signup", s.handleSignup)
	open("POST /api/auth/verify", s.handleVerify)
	open("POST /api/auth/verify/resend", s.handleResendCode)
	open("POST /api/auth/login", s.handleLogin)
	open("POST /api/auth/reset/check", s.handleResetCheck)
	open("POST /api/auth/reset", s.handleReset)
	open("POST /api/auth/forgot", s.handleForgot)
	session("POST /api/auth/logout", s.handleLogout)
	auth("GET /api/auth/me", s.handleMe)
	auth("POST /api/auth/ws-ticket", s.handleTicket)

	session("POST /api/me/onboarded", s.handleOnboarded)
	session("POST /api/me/checkout/quote", s.handleQuote)
	session("POST /api/me/checkout", s.handleCreateCheckout)
	session("GET /api/me/checkout/{token}", s.handleCheckoutStatus)
	session("POST /api/me/checkout/{token}/return", s.handleCheckoutReturn)
	session("GET /api/me/billing", s.handleMyBilling)
	session("GET /api/me/invoices/{kind}/{id}/pdf", s.handleInvoicePDF)
	session("PUT /api/me/billing-details", s.handleSaveBillingDetails)
	session("GET /api/me/billing/pay-link", s.handlePayLink)
	session("POST /api/me/billing/retry", s.handleRetryCharge)
	session("POST /api/me/subscription/change/quote", s.handleChangeQuote)
	session("POST /api/me/subscription/change", s.handleChange)
	session("DELETE /api/me/subscription/change", s.handleCancelChange)
	session("POST /api/me/subscription/cancel", s.handleCancel)
	session("POST /api/me/subscription/resume", s.handleResume)
	session("GET /api/me/subscription/withdrawal", s.handleWithdrawalQuote)
	session("POST /api/me/subscription/withdraw", s.handleWithdraw)
	auth("GET /api/me/state", s.handleGetState)
	session("PUT /api/me/state/{key}", s.handlePutState)
	session("GET /api/me/extension-codes", s.handleListCodes)
	session("POST /api/me/extension-codes", s.handleCreateCode)
	session("DELETE /api/me/extension-codes/{id}", s.handleRevokeCode)
	mux.Handle("GET /api/me/extension-codes/{id}/code", s.requireSecure(s.RequireSession(http.HandlerFunc(s.handleRevealCode))))
	session("GET /api/me/sessions", s.handleMySessions)
	session("DELETE /api/me/sessions/{id}", s.handleSignOutSession)
	session("POST /api/me/sessions/signout-others", s.handleSignOutOthers)
	session("PUT /api/me/password", s.handleChangePassword)
	session("POST /api/me/email", s.handleChangeEmail)
	session("POST /api/me/email/verify", s.handleChangeEmailVerify)
	session("POST /api/me/verify/send", s.handleVerifySend)
	session("POST /api/me/verify", s.handleVerifyMe)
	session("POST /api/me/account/delete", s.handleDeleteAccount)

	staff(PermInvites, "GET /api/admin/invites", s.handleListInvites)
	staff(PermInvites, "POST /api/admin/invites", s.handleCreateInvite)
	staff(PermInvites, "DELETE /api/admin/invites/{id}", s.handleRevokeInvite)
	staff(PermCustomersView, "GET /api/admin/users", s.handleListUsers)
	staff(PermDisable, "POST /api/admin/users/{id}/disable", s.handleSetDisabled(true))
	staff(PermDisable, "POST /api/admin/users/{id}/enable", s.handleSetDisabled(false))
	staff(PermResets, "POST /api/admin/users/{id}/reset", s.handleCreateReset)
	// Phase 1b admin API (admin_handlers.go); later tasks add their routes below this line.
	staff(PermCustomersView, "GET /api/admin/plans", s.handleListPlans)
	staff(PermPlans, "POST /api/admin/plans", s.handleCreatePlan)
	staff(PermPlans, "PUT /api/admin/plans/{id}/offers", s.handleSetPlanOffers)
	staff(PermCustomersView, "GET /api/admin/coupons", s.handleListCoupons)
	staff(PermPlans, "POST /api/admin/coupons", s.handleCreateCoupon)
	staff(PermPlans, "PUT /api/admin/coupons/{id}", s.handleUpdateCoupon)
	staff(PermPlans, "PUT /api/admin/plans/{id}", s.handleUpdatePlan)
	staff(PermPlans, "PUT /api/admin/plans/order", s.handleReorderPlans) // more specific than plans/{id}
	staff(PermPlans, "POST /api/admin/plans/{id}/archive", s.handleArchivePlan(true))
	staff(PermPlans, "POST /api/admin/plans/{id}/restore", s.handleArchivePlan(false))
	staff(PermCustomersView, "GET /api/admin/payments", s.handleListPayments)
	staff(PermPayments, "GET /api/admin/payments/{id}/link", s.handlePaymentLink)
	staff(PermPayments, "POST /api/admin/payments/{id}/send-link", s.handleSendPaymentLink)
	staff(PermPayments, "POST /api/admin/payments/{id}/refund", s.handleRefund)
	staff(PermPayments, "POST /api/admin/payments/{id}/flag/resolve", s.handleResolvePaymentFlag)
	staff(PermPayments, "POST /api/admin/refunds/{id}/resolve", s.handleResolveRefund)
	staff(PermPayments, "POST /api/admin/provider-tasks/{id}/retry", s.handleRetryProviderTask)
	staff(PermPayments, "POST /api/admin/provider-tasks/{id}/skip", s.handleSkipProviderTask)
	staff(PermPayments, "POST /api/admin/unmatched-payments/{id}/resolve", s.handleResolveUnmatched)
	staff(PermSubscriptions, "POST /api/admin/customers/{id}/grant", s.handleGrant)
	staff(PermSubscriptions, "POST /api/admin/customers/{id}/remove-free", s.handleRemoveFree)
	staff(PermSubscriptions, "POST /api/admin/customers/{id}/change-plan", s.handleChangePlan)
	staff(PermSubscriptions, "POST /api/admin/customers/{id}/cancel", s.handleAdminCancel)
	staff(PermSubscriptions, "GET /api/admin/customers/{id}/cancel/quote", s.handleAdminCancelQuote)
	staff(PermResets, "POST /api/admin/customers/{id}/reset", s.handleCreateReset)
	staff(PermResets, "POST /api/admin/customers/{id}/signout", s.handleSignOut)
	staff(PermDisable, "POST /api/admin/customers/{id}/disable", s.handleSetDisabled(true))
	staff(PermDisable, "POST /api/admin/customers/{id}/enable", s.handleSetDisabled(false))
	staff(PermDisable, "DELETE /api/admin/customers/{id}/codes/{codeId}", s.handleRevokeCustomerCode)
	staff(PermCustomersView, "GET /api/admin/customers", s.handleListCustomers)
	staff(PermCustomersView, "GET /api/admin/customers/{id}", s.handleCustomer)
	staff(PermCustomersView, "GET /api/admin/overview", s.handleOverview)
	staff(PermCustomersView, "GET /api/admin/attention", s.handleAttention)
	staff(PermNotes, "POST /api/admin/customers/{id}/notes", s.handleAddNote)
	staff(PermCustomersView, "GET /api/admin/audit", s.handleAudit)
	staff(PermTeam, "GET /api/admin/team", s.handleListTeam)
	staff(PermTeam, "POST /api/admin/team", s.handleAddTeamMember)
	staff(PermTeam, "PUT /api/admin/team/{id}", s.handleSetStaffRole)
	staff(PermTeam, "DELETE /api/admin/team/{id}", s.handleRemoveTeamMember)
	staff(PermTeam, "GET /api/admin/settings", s.handleGetSettings)
	staff(PermTeam, "PUT /api/admin/settings", s.handlePutSettings)
	staff(PermTeam, "PUT /api/admin/settings/billing", s.handleUpdateBillingSettings)
	staff(PermTeam, "POST /api/admin/payments/test-webhook", s.handleTestWebhook)
	staff(PermTeam, "POST /api/admin/terms-versions", s.handlePublishTerms)
	staff(PermTeam, "GET /api/admin/email", s.handleEmailStatus)
	staff(PermTeam, "POST /api/admin/email/test", s.handleEmailTest)
	staff(PermTeam, "GET /api/admin/email/log", s.handleEmailLog)
	return CSRF(mux)
}

type credentials struct {
	Code     string `json:"code"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

func (s *Service) handleInviteCheck(w http.ResponseWriter, r *http.Request) {
	var in credentials
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	st, email, err := s.CheckInviteEmail(clientIP(r), in.Code)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	out := map[string]any{"valid": st == InviteValid}
	if st != InviteValid {
		out["reason"] = st
	}
	if email != "" {
		out["email"] = email
	}
	if st == InviteValid {
		plan, free, until, err := s.InviteGift(in.Code)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		out["plan"], out["free"], out["free_until"] = plan, free, until
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Service) handleRegister(w http.ResponseWriter, r *http.Request) {
	var in RegisterInput
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	p, token, err := s.RegisterFrom(clientInfo(r), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	setSessionCookie(w, r, token)
	s.writeMe(w, http.StatusOK, p)
}

func (s *Service) handleLogin(w http.ResponseWriter, r *http.Request) {
	var in credentials
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	p, token, err := s.LoginFrom(clientInfo(r), in.Email, in.Password)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	setSessionCookie(w, r, token)
	s.writeMe(w, http.StatusOK, p)
}

func (s *Service) handleResetCheck(w http.ResponseWriter, r *http.Request) {
	var in credentials
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	if tok, ok := linkToken(in.Code); ok {
		chk, err := s.CheckResetLink(clientIP(r), tok)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, chk)
		return
	}
	email, ok, err := s.CheckReset(clientIP(r), in.Code)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	out := map[string]any{"valid": ok}
	if ok {
		out["email"] = email
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Service) handleReset(w http.ResponseWriter, r *http.Request) {
	var in credentials
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	var p Principal
	var token string
	var err error
	if tok, ok := linkToken(in.Code); ok {
		p, token, err = s.ResetWithLink(clientInfo(r), tok, in.Password)
	} else {
		p, token, err = s.ResetPasswordFrom(clientInfo(r), in.Code, in.Password)
	}
	if err != nil {
		writeServiceError(w, err)
		return
	}
	setSessionCookie(w, r, token)
	s.writeMe(w, http.StatusOK, p)
}

func (s *Service) handleLogout(w http.ResponseWriter, r *http.Request) {
	if err := s.Logout(principal(r).SessionID); err != nil {
		writeServiceError(w, err)
		return
	}
	clearSessionCookie(w, r)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleMe(w http.ResponseWriter, r *http.Request) {
	s.writeMe(w, http.StatusOK, principal(r))
}

func (s *Service) handleTicket(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"ticket": s.IssueTicket(principal(r))})
}

func (s *Service) handleOnboarded(w http.ResponseWriter, r *http.Request) {
	if err := s.SetOnboarded(principal(r).UserID); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleGetState(w http.ResponseWriter, r *http.Request) {
	m, err := s.GetState(principal(r).UserID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Service) handlePutState(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Value json.RawMessage `json:"value"`
	}
	if !decodeJSON(w, r, &in, MaxStateBytes+4096) {
		return
	}
	if err := s.PutState(principal(r), r.PathValue("key"), in.Value, clientID(r)); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleListCodes(w http.ResponseWriter, r *http.Request) {
	list, err := s.ListExtensionCodesViewable(principal(r).UserID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Service) handleCreateCode(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
	}
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	need := EntExtension
	if in.Kind == KindBot {
		need = EntBots
	}
	if !principal(r).Ent.Has(need) {
		writeServiceError(w, ErrPlanRequired)
		return
	}
	c, err := s.CreateCode(principal(r).UserID, in.Name, in.Kind)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (s *Service) handleRevokeCode(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var err error
	switch r.URL.Query().Get("permanent") {
	case "":
		err = s.RevokeExtensionCode(principal(r).UserID, id)
	case "1":
		err = s.DeleteExtensionCode(principal(r).UserID, id)
	default:
		writeErr(w, http.StatusBadRequest, "bad_query")
		return
	}
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// requireSecure answers 403 https_required, before any auth, to a request that did not come over HTTPS (the bot
// logins' rule, BOT_LOGINS_ALLOW_HTTP included).
func (s *Service) requireSecure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !SecureRequest(r, s.codesHTTP) {
			writeErr(w, http.StatusForbidden, "https_required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleRevealCode is GET /api/me/extension-codes/{id}/code: the code in clear (never logged; no-store).
func (s *Service) handleRevealCode(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	userID := principal(r).UserID
	code, err := s.RevealExtensionCode(userID, id)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	log.Info().Int64("user", userID).Int64("code", id).Msg("extension code shown") // ids only, never the code
	writeJSON(w, http.StatusOK, map[string]string{"code": code})
}

func (s *Service) handleListInvites(w http.ResponseWriter, r *http.Request) {
	list, err := s.ListInvites()
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Service) handleCreateInvite(w http.ResponseWriter, r *http.Request) {
	var in InviteInput
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	inv, err := s.CreateInviteAs(ActorOf(r), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, inv)
}

func (s *Service) handleRevokeInvite(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := s.RevokeInviteAs(ActorOf(r), id); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleListUsers(w http.ResponseWriter, r *http.Request) {
	list, err := s.ListUsers()
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Service) handleSetDisabled(disabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		var in struct {
			Reason string `json:"reason"`
		}
		if !decodeJSON(w, r, &in, smallBody) {
			return
		}
		if err := s.DisableUser(ActorOf(r), id, disabled, in.Reason); err != nil {
			writeServiceError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Service) handleCreateReset(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	reset, err := s.CreateResetAs(ActorOf(r), id)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, reset)
}

// clientID reads the optional X-Client-Id header; invalid values are ignored.
func clientID(r *http.Request) string {
	return ValidClientID(strings.TrimSpace(r.Header.Get("X-Client-Id")))
}

// ValidClientID returns id if it is at most 64 chars of [A-Za-z0-9_-], else "".
func ValidClientID(id string) string {
	if len(id) > 64 {
		return ""
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return ""
		}
	}
	return id
}
