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

func (s *Service) handleCreatePlan(w http.ResponseWriter, r *http.Request) {
	var in PlanInput
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	p, err := s.CreatePlan(ActorOf(r), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (s *Service) handleUpdatePlan(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in PlanInput
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	p, err := s.UpdatePlan(ActorOf(r), id, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Service) handleArchivePlan(archive bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		p, err := s.SetPlanArchived(ActorOf(r), id, archive)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, p)
	}
}

func (s *Service) handleReorderPlans(w http.ResponseWriter, r *http.Request) {
	var in struct {
		IDs []int64 `json:"ids"`
	}
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	if err := s.ReorderPlans(ActorOf(r), in.IDs); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
