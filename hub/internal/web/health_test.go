package web

import (
	"context"
	"strings"
	"testing"
)

func TestHealthPage(t *testing.T) {
	h := newHarnessWith(t, Config{Password: cheap, Health: func(context.Context) Health {
		return Health{
			Warnings: []string{"Camera <cam9> is in Frigate but not active in the registry."},
			Services: []HealthRow{{Label: "Broker", Value: "connected since 12:00"}},
			Pi:       []HealthRow{{Label: "Temperature", Value: "81 °C", Bad: true}},
		}
	}})
	h.addUser("alice", "correct horse battery")
	c := h.browser()
	h.mustLogin(c, "alice", "correct horse battery", "iPhone app")
	r := h.do(c, "GET", "/health", nil)
	expect(t, "health page", r, 200,
		`<li>Camera &lt;cam9&gt; is in Frigate but not active in the registry.</li>`,
		"<dt>Broker</dt>\n  <dd>connected since 12:00</dd>",
		`<dt>Temperature</dt>`+"\n  "+`<dd class="bad">81 °C</dd>`,
		"The registry has no cameras.",
		`href="/health" aria-current="page"`)

	// Without health checks the page says so.
	h = newHarness(t, cheap)
	h.addUser("alice", "correct horse battery")
	c = h.browser()
	h.mustLogin(c, "alice", "correct horse battery", "iPhone app")
	r = h.do(c, "GET", "/health", nil)
	expect(t, "health page without checks", r, 200, "Health checks are not running.")
	if strings.Contains(r.body, "<h2>Services</h2>") {
		t.Error("sections without a report")
	}
}
