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
	res, err := s.Signup(clientIP(r), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}
