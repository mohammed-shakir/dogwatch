package app

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"dogwatch/hub/internal/alert"
	"dogwatch/hub/internal/push"
	"dogwatch/hub/internal/store"
)

// alertSendWithin is how long the hub keeps trying an alert's push that
// failed in a way that may pass.
const alertSendWithin = time.Minute

// barkAlerts records the alert rule's decisions and pushes them. raise runs
// on the activity loop and only writes to the database; the pushes go out on
// run's goroutines, to every phone at once.
type barkAlerts struct {
	st    *store.Store
	now   func() time.Time
	send  func(ctx context.Context, a push.Address, m push.Message) push.Result // nil: push is off
	queue chan alertPush
}

type alertPush struct {
	m  push.Message
	to []store.Delivery
}

func newBarkAlerts(st *store.Store, s *push.Sender) *barkAlerts {
	b := &barkAlerts{st: st, now: time.Now, queue: make(chan alertPush, 16)}
	if s != nil {
		b.send = func(ctx context.Context, a push.Address, m push.Message) push.Result {
			return s.SendUntil(ctx, a, m, push.AlertTTL, push.Result.Temporary)
		}
	}
	return b
}

// raise records an alert and queues its pushes. The push names the room
// only inside its encrypted payload; the topic the push service reads is
// the camera's number.
func (b *barkAlerts) raise(ctx context.Context, d alert.Decision, room string) {
	label := "Barking in " + room
	added, err := b.st.AddAlert(ctx, store.NewAlert{Kind: "bark", Camera: d.Camera, Rule: "bark", Label: label,
		TriggeredAt: d.At, RunStart: d.RunStart, DecidedAt: b.now(), Cooldown: d.Cooldown})
	if err != nil {
		slog.Error("recording an alert failed", "err", err)
		return
	}
	if len(added.Queued) == 0 {
		return
	}
	p := alertPush{to: added.Queued, m: push.Message{Title: "dogwatch", Body: label,
		URL: fmt.Sprintf("/alerts/%d", added.ID), Tag: fmt.Sprintf("bark-%d", added.CameraID),
		Topic: fmt.Sprintf("c%d", added.CameraID)}}
	if b.send == nil {
		b.fail(ctx, p.to)
		return
	}
	select {
	case b.queue <- p:
	default:
		slog.Error("an alert was dropped: too many waiting")
		b.fail(ctx, p.to)
	}
}

func (b *barkAlerts) fail(ctx context.Context, ds []store.Delivery) {
	for _, d := range ds {
		if err := b.st.DeliveryResult(ctx, d.ID, b.now(), "failed", 0); err != nil {
			slog.Error("recording a push failed", "err", err)
		}
	}
}

func (b *barkAlerts) run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case p := <-b.queue:
			for _, d := range p.to {
				wg.Go(func() { b.push(ctx, p.m, d) })
			}
		}
	}
}

// push sends one delivery, with the address the phone reports its arrival
// to, and records how it went.
func (b *barkAlerts) push(ctx context.Context, m push.Message, d store.Delivery) {
	sendCtx, cancel := context.WithTimeout(ctx, alertSendWithin)
	defer cancel()
	m.Receipt = fmt.Sprintf("/deliveries/%d/received", d.ID)
	r := b.send(sendCtx, push.Address{Endpoint: d.Address.Endpoint, P256dh: d.Address.P256dh, Auth: d.Address.Auth}, m)
	status := "sent"
	switch {
	case r.Gone():
		status = "gone"
	case !r.OK():
		status = "failed"
	}
	ctx = context.WithoutCancel(ctx)
	now := b.now()
	if err := b.st.DeliveryResult(ctx, d.ID, now, status, r.Status); err != nil {
		slog.Error("recording a push failed", "err", err)
	}
	if err := b.st.PushResult(ctx, now, d.Address.ID, r.OK(), r.Gone()); err != nil {
		slog.Error("recording a push failed", "err", err)
	}
}
