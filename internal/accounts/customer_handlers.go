package accounts

import (
	"net/http"
)

// Customer self-service routes (Phase 3a): sessions, password, email, account deletion.

func (s *Service) handleMySessions(w http.ResponseWriter, r *http.Request) {
	list, err := s.MySessions(principal(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Service) handleSignOutSession(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := s.SignOutSession(principal(r), id); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleSignOutOthers(w http.ResponseWriter, r *http.Request) {
	n, err := s.SignOutOtherSessions(principal(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"sessions": n})
}

func (s *Service) handleSignup(w http.ResponseWriter, r *http.Request) {
	var in SignupInput
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	res, token, err := s.SignupFrom(clientInfo(r), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if res.SignedIn { // email off: no code, signed in like a login
		setSessionCookie(w, r, token)
		writeJSON(w, http.StatusCreated, map[string]any{"email": res.Email, "plan": res.Plan, "signed_in": true, "user": res.User})
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

type codeInput struct {
	Email string `json:"email"`
	Code  string `json:"code"`
}

func (s *Service) handleVerify(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email    string `json:"email"`
		Code     string `json:"code"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	p, token, err := s.VerifyEmail(clientInfo(r), in.Email, in.Code, in.Password)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	setSessionCookie(w, r, token)
	s.writeMe(w, http.StatusOK, p)
}

func (s *Service) handleResendCode(w http.ResponseWriter, r *http.Request) {
	var in codeInput
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	d, err := s.ResendCode(clientIP(r), in.Email)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"resend_after": secs(d)})
}

func (s *Service) handleForgot(w http.ResponseWriter, r *http.Request) {
	var in codeInput
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	d, err := s.Forgot(clientIP(r), in.Email)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sent": true, "resend_after": secs(d)})
}

func (s *Service) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Current  string `json:"current"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	if err := s.ChangePassword(principal(r), clientIP(r), in.Current, in.Password); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleChangeEmail(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	if !s.EmailEnabled() { // off: the address changes at once (unverified)
		p, err := s.ChangeEmailNow(principal(r), clientIP(r), in.Email, in.Password)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		out := map[string]any{"email": p.Email, "changed": true, "user": nil}
		if v, err := s.Me(p); err == nil {
			out["user"] = v
		} else {
			out["user"] = p
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	sent, err := s.ChangeEmailStart(principal(r), clientIP(r), in.Email, in.Password)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"email": sent.Email, "resend_after": secs(sent.ResendAfter), "expires_in": secs(sent.ExpiresIn)})
}

func (s *Service) handleChangeEmailVerify(w http.ResponseWriter, r *http.Request) {
	var in codeInput
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	p, err := s.ChangeEmailVerify(principal(r), clientIP(r), in.Code)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	s.writeMe(w, http.StatusOK, p)
}

func (s *Service) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	if err := s.DeleteAccount(principal(r), clientIP(r), in.Password); err != nil {
		writeServiceError(w, err)
		return
	}
	clearSessionCookie(w, r)
	w.WriteHeader(http.StatusNoContent)
}
