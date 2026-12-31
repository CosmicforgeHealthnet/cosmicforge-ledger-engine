package api

import (
	"errors"
	"net/http"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

// staffAnswer writes what a request of CosmicForge's own staff gives. The database decides who may do what.
func (s Service) staffAnswer(w http.ResponseWriter, r *http.Request, status int, out any, e error) {
	switch {
	case e == nil:
		write(w, status, out)
	case errors.Is(e, store.ErrNeedsAuthenticator):
		fail(w, r, 403, "authenticator_required")
	case errors.Is(e, store.ErrNotFresh):
		fail(w, r, 403, "second_step_required")
	case errors.Is(e, store.ErrSomebodyElse):
		fail(w, r, 409, "somebody_else_must")
	case errors.Is(e, store.ErrNotRecommended):
		fail(w, r, 409, "not_recommended")
	default:
		s.respondErr(w, r, e)
	}
}

// staff gives the session of a signed-in person. Whether they are staff is checked with the work itself, in the database.
func (s Service) staff(h func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// With an address of its own for staff, no other page can ask for anything here, not even to read.
		if s.StaffOrigin != "" && r.Header.Get("Origin") != s.StaffOrigin {
			fail(w, r, 403, "origin_not_allowed")
			return
		}
		if _, session, ok := s.mine(w, r); ok {
			h(w, r, session)
		}
	}
}
func (s Service) staffMe(w http.ResponseWriter, r *http.Request, session string) {
	out, e := s.Accounts.StaffMe(r.Context(), session)
	s.staffAnswer(w, r, 200, out, e)
}
func (s Service) staffCases(w http.ResponseWriter, r *http.Request, session string) {
	limit, offset, ok := page(w, r)
	if !ok {
		return
	}
	out, total, e := s.Accounts.StaffCases(r.Context(), session, limit, offset)
	s.staffAnswer(w, r, 200, map[string]any{"items": out, "total": total, "limit": limit, "offset": offset}, e)
}

// casePath reads which request of which shop is meant.
func casePath(w http.ResponseWriter, r *http.Request) (shop, id string, ok bool) {
	shop = r.PathValue("shop")
	if !financial.ValidID(shop) {
		fail(w, r, 404, "not_found")
		return
	}
	id, ok = pathID(w, r)
	return
}
func (s Service) staffCase(w http.ResponseWriter, r *http.Request, session string) {
	if shop, id, ok := casePath(w, r); ok {
		out, history, e := s.Accounts.StaffCase(r.Context(), session, shop, id)
		var basis []store.CaseBasis
		if e == nil {
			basis, e = s.Accounts.StaffCaseBasis(r.Context(), session, shop, id)
		}
		s.staffAnswer(w, r, 200, map[string]any{"case": out, "history": history, "checks": basis}, e)
	}
}
func (s Service) staffCaseAct(w http.ResponseWriter, r *http.Request, session string) {
	shop, id, ok := casePath(w, r)
	var in struct {
		Note string `json:"note"`
	}
	if ok && decode(w, r, &in) {
		s.staffAnswer(w, r, 200, map[string]string{"status": "done"}, s.Accounts.StaffCaseAct(r.Context(), session, shop, id, r.PathValue("action"), in.Note))
	}
}
func (s Service) staffPeople(w http.ResponseWriter, r *http.Request, session string) {
	out, e := s.Accounts.Staff(r.Context(), session)
	s.staffAnswer(w, r, 200, map[string]any{"items": out, "roles": store.StaffRoles}, e)
}
func (s Service) putStaff(w http.ResponseWriter, r *http.Request, session string) {
	var in store.NewStaff
	if decode(w, r, &in) {
		id, e := s.Accounts.PutStaff(r.Context(), session, in)
		s.staffAnswer(w, r, 200, map[string]string{"id": id}, e)
	}
}

// staffReason reads why something is done.
func staffReason(w http.ResponseWriter, r *http.Request) (id, reason string, ok bool) {
	var in struct {
		Reason string `json:"reason"`
	}
	if id, ok = pathID(w, r); ok {
		ok = decode(w, r, &in)
	}
	return id, in.Reason, ok
}
func (s Service) stopStaff(w http.ResponseWriter, r *http.Request, session string) {
	if id, reason, ok := staffReason(w, r); ok {
		s.staffAnswer(w, r, 200, map[string]string{"status": "stopped"}, s.Accounts.StopStaff(r.Context(), session, id, reason))
	}
}
func (s Service) emergencies(w http.ResponseWriter, r *http.Request, session string) {
	out, e := s.Accounts.Emergencies(r.Context(), session)
	s.staffAnswer(w, r, 200, map[string]any{"items": out, "roles": store.LentRoles}, e)
}
func (s Service) giveEmergency(w http.ResponseWriter, r *http.Request, session string) {
	var in store.NewEmergency
	if decode(w, r, &in) {
		id, e := s.Accounts.GiveEmergency(r.Context(), session, in)
		s.staffAnswer(w, r, 201, map[string]string{"id": id}, e)
	}
}
func (s Service) endEmergency(w http.ResponseWriter, r *http.Request, session string) {
	if id, ok := pathID(w, r); ok && decode(w, r, &struct{}{}) {
		s.staffAnswer(w, r, 200, map[string]string{"status": "ended"}, s.Accounts.EndEmergency(r.Context(), session, id))
	}
}
func (s Service) reviewEmergency(w http.ResponseWriter, r *http.Request, session string) {
	if id, reason, ok := staffReason(w, r); ok {
		s.staffAnswer(w, r, 200, map[string]string{"status": "reviewed"}, s.Accounts.ReviewEmergency(r.Context(), session, id, reason))
	}
}
func (s Service) staffLog(w http.ResponseWriter, r *http.Request, session string) {
	f, ok := filters(w, r, "limit", "offset", "staff", "about", "merchant", "from", "to")
	if !ok {
		return
	}
	q := r.URL.Query()
	out, total, e := s.Accounts.StaffLog(r.Context(), session, store.StaffLogFilter{Staff: q.Get("staff"), About: q.Get("about"), Shop: q.Get("merchant"), From: f.From, To: f.To, Limit: f.Limit, Offset: f.Offset})
	s.staffAnswer(w, r, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset}, e)
}

// staffProviders shows who carries out what, how they are doing and how much money is with them. Changing it is an operator command.
func (s Service) staffProviders(w http.ResponseWriter, r *http.Request, session string) {
	out, e := s.Accounts.StaffProviders(r.Context(), session)
	s.staffAnswer(w, r, 200, map[string]any{"items": out}, e)
}
