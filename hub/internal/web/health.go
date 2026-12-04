package web

import (
	"context"
	"net/http"
)

// Health is the health page's content, prepared by the app.
type Health struct {
	Warnings []string
	Services []HealthRow
	Cameras  []HealthRow
	Pi       []HealthRow
}

type HealthRow struct {
	Label, Value string
	Bad          bool
}

func (s *server) health(w http.ResponseWriter, r *http.Request, a auth) {
	p := page{Title: "Health", Nav: "health", User: &a.user}
	if s.healthReport != nil {
		h := s.healthReport(r.Context())
		p.Health = &h
	}
	s.render(w, http.StatusOK, "health", p)
}

// HealthFunc returns the current health report.
type HealthFunc func(context.Context) Health
