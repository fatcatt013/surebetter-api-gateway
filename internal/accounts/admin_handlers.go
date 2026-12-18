package accounts

import "net/http"

// The Phase 1b admin API (spec "Admin"). Routes and permissions: handlers.go.

func (s *Service) handleListPlans(w http.ResponseWriter, r *http.Request) {
	list, err := s.ListPlans()
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}
