package web

import (
	"errors"
	"net/http"
	"strconv"

	"dogwatch/hub/internal/password"
	"dogwatch/hub/internal/store"
)

// Messages after a redirect; the query names one, so no input is echoed.
var notices = map[string]string{
	"revoked":  "The session was logged out.",
	"password": "Your password was changed, and your other sessions were logged out.",
}

func (s *server) settings(w http.ResponseWriter, r *http.Request, a auth) {
	s.renderSettings(w, r, a, http.StatusOK, "")
}

func (s *server) renderSettings(w http.ResponseWriter, r *http.Request, a auth, status int, errMsg string) {
	sessions, err := s.st.Sessions(r.Context(), a.user.ID, s.now())
	if err != nil {
		s.fail(w, err)
		return
	}
	p := page{Title: "Settings", Nav: "settings", User: &a.user, Error: errMsg,
		Notice: notices[r.URL.Query().Get("done")], MinLength: password.MinLength}
	for _, se := range sessions {
		p.Sessions = append(p.Sessions, sessionRow{se, se.ID == a.session.ID})
	}
	s.render(w, status, "settings", p)
}

func (s *server) revoke(w http.ResponseWriter, r *http.Request, a auth) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	err = s.st.RevokeSession(r.Context(), s.now(), a.user.ID, id, "session_revoked")
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	if id == a.session.ID {
		setCookie(w, "", -1)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/settings?done=revoked", http.StatusSeeOther)
}

func (s *server) changePassword(w http.ResponseWriter, r *http.Request, a auth) {
	r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request.", http.StatusBadRequest)
		return
	}
	current, next := r.PostFormValue("current"), r.PostFormValue("new")
	if next != r.PostFormValue("repeat") {
		s.renderSettings(w, r, a, http.StatusBadRequest, "The new passwords don't match.")
		return
	}
	if err := password.Check(next); err != nil {
		s.renderSettings(w, r, a, http.StatusBadRequest, "The new password is too short or too long: "+err.Error()+".")
		return
	}
	now := s.now()
	if wait := s.accounts.blocked(a.user.Username, now); wait > 0 {
		s.tooManySettings(w, r, a)
		return
	}
	_, hash, err := s.st.UserByID(r.Context(), a.user.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	ok, err := s.check(r.Context(), current, hash, a.user.ID)
	if err != nil {
		s.busy(w, err)
		return
	}
	if !ok {
		s.event(r, now, a.user.ID, "password_change_failed", "from "+clientAddr(r))
		if s.accounts.fail(a.user.Username, now) {
			s.event(r, now, a.user.ID, "login_locked", "account, from "+clientAddr(r))
			s.tooManySettings(w, r, a)
			return
		}
		s.renderSettings(w, r, a, http.StatusUnauthorized, "The current password is wrong.")
		return
	}
	h, err := s.hash(r.Context(), next)
	if err != nil {
		s.busy(w, err)
		return
	}
	if _, err := s.st.SetPassword(r.Context(), now, a.user.ID, h, a.session.ID, "password_changed"); err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/settings?done=password", http.StatusSeeOther)
}

func (s *server) tooManySettings(w http.ResponseWriter, r *http.Request, a auth) {
	s.renderSettings(w, r, a, http.StatusTooManyRequests, tryAgain(s.accounts.blocked(a.user.Username, s.now())))
}
