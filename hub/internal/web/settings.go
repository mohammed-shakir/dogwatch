package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"dogwatch/hub/internal/password"
	"dogwatch/hub/internal/store"
)

// Messages after a redirect; the query names one, so no input is echoed.
var notices = map[string]string{
	"revoked":  "The session was logged out.",
	"password": "Your password was changed, and your other sessions were logged out.",
	"pushoff":  "Notifications are off on this device.",
}

// doneMessage turns the query after a redirect into a notice or an error.
// Test pushes add numbers; everything else is a fixed text.
func doneMessage(q url.Values, errMsg string) (notice, err string) {
	switch q.Get("done") {
	case "test":
		ms, _ := strconv.Atoi(q.Get("ms"))
		return fmt.Sprintf("Test sent. The push service accepted it in %d ms.", ms), errMsg
	case "testfailed":
		if errMsg != "" {
			return "", errMsg
		}
		switch status, _ := strconv.Atoi(q.Get("status")); status {
		case 0:
			return "", "The test push failed: the push service couldn't be reached."
		case http.StatusNotFound, http.StatusGone:
			return "", "The test push failed: that device no longer accepts notifications, so they are off for it."
		default:
			return "", fmt.Sprintf("The test push failed: the push service answered %d.", status)
		}
	}
	return notices[q.Get("done")], errMsg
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
	p := page{Title: "Settings", Nav: "settings", User: &a.user, Error: errMsg, MinLength: password.MinLength}
	p.Notice, p.Error = doneMessage(r.URL.Query(), errMsg)
	if p.Mute, err = s.muteView(r.Context(), a.user.ID); err != nil {
		s.fail(w, err)
		return
	}
	for _, se := range sessions {
		p.Sessions = append(p.Sessions, sessionRow{se, se.ID == a.session.ID})
	}
	if s.push != nil {
		if p.Push, err = s.pushView(r, a); err != nil {
			s.fail(w, err)
			return
		}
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
	s.changed()
	s.closeStreams(id)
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
	s.changed()
	if s.streams != nil {
		s.streams.CloseUser(a.user.ID, a.session.ID)
	}
	http.Redirect(w, r, "/settings?done=password", http.StatusSeeOther)
}

func (s *server) tooManySettings(w http.ResponseWriter, r *http.Request, a auth) {
	s.renderSettings(w, r, a, http.StatusTooManyRequests, tryAgain(s.accounts.blocked(a.user.Username, s.now())))
}
