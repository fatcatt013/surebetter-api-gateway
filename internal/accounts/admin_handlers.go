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

func (s *Service) handleGrant(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in GrantInput
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	sub, err := s.GrantFreeTime(ActorOf(r), id, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sub)
}

func (s *Service) handleRemoveFree(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Note string `json:"note"`
	}
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	if err := s.RemoveFreeTime(ActorOf(r), id, in.Note); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleChangePlan(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		PlanID int64  `json:"plan_id"`
		Note   string `json:"note"`
	}
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	sub, err := s.ChangePlan(ActorOf(r), id, in.PlanID, in.Note)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sub)
}

func (s *Service) handleSignOut(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	n, err := s.SignOutEverywhere(ActorOf(r), id)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"sessions": n})
}

func (s *Service) handleRevokeCustomerCode(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	codeID, ok := pathInt(w, r, "codeId")
	if !ok {
		return
	}
	if err := s.RevokeCustomerCode(ActorOf(r), id, codeID); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleListCustomers(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	list, err := s.ListCustomers(q.Get("q"), q.Get("status"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Service) handleAddNote(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Body string `json:"body"`
	}
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	n, err := s.AddNote(ActorOf(r), id, in.Body)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, n)
}
