package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"time"

	"dogwatch/hub/internal/push"
	"dogwatch/hub/internal/store"
)

type pushView struct {
	Key     string // what a browser subscribes with
	On      bool   // this session's device has notifications on
	Devices []pushRow
}

type pushRow struct {
	store.PushAddress
	Current bool
}

func (s *server) pushView(r *http.Request, a auth) (*pushView, error) {
	list, err := s.st.PushAddresses(r.Context(), a.user.ID)
	if err != nil {
		return nil, err
	}
	v := &pushView{Key: s.push.PublicKey()}
	for _, p := range list {
		current := p.SessionID == a.session.ID
		v.On = v.On || current
		v.Devices = append(v.Devices, pushRow{p, current})
	}
	return v, nil
}

// pushOn stores this device's push address. app.js sends it as JSON after
// the phone has allowed notifications.
func (s *server) pushOn(w http.ResponseWriter, r *http.Request, a auth) {
	if s.push == nil {
		http.NotFound(w, r)
		return
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "Send JSON.", http.StatusUnsupportedMediaType)
		return
	}
	var in struct {
		Endpoint string `json:"endpoint"`
		Keys     struct {
			P256dh string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
		http.Error(w, "Bad request.", http.StatusBadRequest)
		return
	}
	addr, err := push.CheckAddress(push.Address{Endpoint: in.Endpoint, P256dh: in.Keys.P256dh, Auth: in.Keys.Auth})
	if err != nil {
		http.Error(w, "That is not a push address the hub accepts.", http.StatusBadRequest)
		return
	}
	if _, err := s.st.SavePush(r.Context(), s.now(), a.user.ID, a.session.ID, addr.Endpoint, addr.P256dh, addr.Auth); err != nil {
		s.fail(w, err)
		return
	}
	s.changed()
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) pushOff(w http.ResponseWriter, r *http.Request, a auth) {
	if _, err := s.st.DisablePush(r.Context(), s.now(), a.user.ID, a.session.ID); err != nil {
		s.fail(w, err)
		return
	}
	s.changed()
	http.Redirect(w, r, "/settings?done=pushoff", http.StatusSeeOther)
}

// pushTest sends a test to one of the account's devices, such as a locked
// phone from the laptop. It makes one attempt, so the page answers within
// seconds, and reports how long the push service took to accept it.
func (s *server) pushTest(w http.ResponseWriter, r *http.Request, a auth) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || s.push == nil {
		http.NotFound(w, r)
		return
	}
	p, err := s.st.PushAddressOf(r.Context(), a.user.ID, id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	now := s.now()
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	res := s.push.Send(ctx, push.Address{Endpoint: p.Endpoint, P256dh: p.P256dh, Auth: p.Auth}, push.Message{
		Title: "dogwatch",
		Body:  "Test notification, sent at " + now.Local().Format("15:04:05") + ".",
		URL:   "/settings",
		Topic: "test",
	}, push.AlertTTL)
	if err := s.st.PushResult(r.Context(), now, p.ID, res.OK(), res.Gone()); err != nil {
		s.fail(w, err)
		return
	}
	s.event(r, now, a.user.ID, "push_test", fmt.Sprintf("%s: status %d in %d ms", p.Device, res.Status, res.Took.Milliseconds()))
	if res.Gone() {
		s.changed()
	}
	if !res.OK() {
		http.Redirect(w, r, fmt.Sprintf("/settings?done=testfailed&status=%d", res.Status), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/settings?done=test&ms=%d", res.Took.Milliseconds()), http.StatusSeeOther)
}
