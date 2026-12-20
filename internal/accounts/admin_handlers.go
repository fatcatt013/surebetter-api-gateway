package accounts

import (
	"net/http"
	"strconv"
)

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
		When   string `json:"when"` // paid subscriptions only: now (no charge) or renewal
	}
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	var sub *SubscriptionView
	var err error
	if _, perr := currentPaid(s.db, id); perr == nil {
		sub, err = s.ChangePlanPaid(ActorOf(r), id, in.PlanID, in.When, in.Note)
	} else {
		sub, err = s.ChangePlan(ActorOf(r), id, in.PlanID, in.Note)
	}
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

// handleListCustomers is GET /api/admin/customers?q=&status=&plan_id=&period=&limit=&offset= →
// {"rows", "total", "counts", "truncated"}.
func (s *Service) handleListCustomers(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := CustomerFilter{Q: q.Get("q"), Status: q.Get("status"), Period: q.Get("period"), Sort: q.Get("sort")}
	var planID, offset int64
	for _, p := range []struct {
		name string
		dst  *int64
	}{{"plan_id", &planID}, {"offset", &offset}} {
		v, ok := queryInt(w, r, p.name)
		if !ok {
			return
		}
		*p.dst = v
	}
	limit, ok := queryLimit(w, r)
	if !ok {
		return
	}
	f.PlanID, f.Offset, f.Limit = planID, int(offset), limit
	page, err := s.ListCustomers(f)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// queryLimit reads ?limit= (0 when absent): 1 or more, anything below is 400 bad_query; the service clamps above 200.
func queryLimit(w http.ResponseWriter, r *http.Request) (int, bool) {
	if !r.URL.Query().Has("limit") {
		return 0, true
	}
	n, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || n < 1 {
		writeErr(w, http.StatusBadRequest, "bad_query")
		return 0, false
	}
	return n, true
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

// handleAudit is GET /api/admin/audit?actor=&group=&from=&to=&q=&target=&before=&limit= →
// {"rows": [...], "next_before": id, "total": n} (next_before 0 on the last page; total = every matching row, before ignored; limit 1–200, default 50, above 200 clamped).
func (s *Service) handleAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := AuditQuery{Actor: q.Get("actor"), Group: q.Get("group"), Q: q.Get("q")}
	for _, p := range []struct {
		name string
		dst  *int64
	}{{"from", &f.From}, {"to", &f.To}, {"target", &f.Target}, {"before", &f.Before}} {
		v, ok := queryInt(w, r, p.name)
		if !ok {
			return
		}
		*p.dst = v
	}
	if f.From > 0 && f.To > 0 && f.From > f.To {
		writeErr(w, http.StatusBadRequest, "bad_query")
		return
	}
	limit, ok := queryLimit(w, r)
	if !ok {
		return
	}
	f.Limit = limit
	rows, next, err := s.QueryAuditPage(f)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	total, err := s.CountAudit(f)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows, "next_before": next, "total": total})
}

func (s *Service) handleCustomer(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	d, err := s.Customer(id)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Service) handleListTeam(w http.ResponseWriter, r *http.Request) {
	team, err := s.ListTeam()
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, team)
}

func (s *Service) handleAddTeamMember(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	m, err := s.AddTeamMember(ActorOf(r), in.Email, in.Role)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, m)
}

func (s *Service) handleSetStaffRole(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Role *string `json:"role"`
	}
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	// A missing or empty role is a mistake, never a removal: removal is DELETE.
	if in.Role == nil || *in.Role == "" {
		writeServiceError(w, ErrBadRole)
		return
	}
	if err := s.SetStaffRole(ActorOf(r), id, *in.Role); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleRemoveTeamMember(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := s.SetStaffRole(ActorOf(r), id, ""); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	st, err := s.Settings()
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Service) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	var in SettingsInput
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	st, err := s.UpdateSettings(ActorOf(r), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Service) handlePublishTerms(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Kind    string `json:"kind"`
		Version string `json:"version"`
		URL     string `json:"url"`
	}
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	v, err := s.PublishTerms(ActorOf(r), in.Kind, in.Version, in.URL)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

func (s *Service) handleOverview(w http.ResponseWriter, r *http.Request) {
	o, err := s.Overview(r.URL.Query().Get("range"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

func (s *Service) handleAttention(w http.ResponseWriter, r *http.Request) {
	n, err := s.Attention()
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"count": n})
}
func (s *Service) handleEmailStatus(w http.ResponseWriter, r *http.Request) {
	st, err := s.EmailStatus()
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Service) handleEmailTest(w http.ResponseWriter, r *http.Request) {
	id, err := s.SendTestMail(ActorOf(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]int64{"id": id})
}

func (s *Service) handleEmailLog(w http.ResponseWriter, r *http.Request) {
	before, ok := queryInt(w, r, "before")
	if !ok {
		return
	}
	limit, ok := queryInt(w, r, "limit")
	if !ok {
		return
	}
	rows, next, err := s.EmailLog(before, int(limit))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows, "next_before": next})
}
