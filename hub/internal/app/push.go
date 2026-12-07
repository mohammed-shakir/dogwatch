package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"time"

	"dogwatch/hub/internal/push"
	"dogwatch/hub/internal/store"
)

// Push is the hub's push setup. A nil Sender means push is off.
type Push struct {
	Sender *push.Sender
	Dir    string
}

// addressFile keeps the push address file in step with the database, which
// is the master copy. The hub is the file's only writer: it rewrites the file
// after its own changes, and a check every minute catches changes made by a
// command such as hub user passwd.
type addressFile struct {
	st      *store.Store
	dir     string
	kick    chan struct{}
	last    []byte
	failing bool
}

func newAddressFile(st *store.Store, dir string) *addressFile {
	return &addressFile{st: st, dir: dir, kick: make(chan struct{}, 1)}
}

// changed asks for a rewrite without waiting for it.
func (f *addressFile) changed() {
	select {
	case f.kick <- struct{}{}:
	default:
	}
}

func (f *addressFile) run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		f.sync(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-f.kick:
		}
	}
}

func (f *addressFile) sync(ctx context.Context) error {
	list, err := f.st.PushAddresses(ctx, 0)
	if err == nil {
		out := make([]push.Address, len(list))
		for i, a := range list {
			out[i] = push.Address{Endpoint: a.Endpoint, P256dh: a.P256dh, Auth: a.Auth}
		}
		b, _ := json.Marshal(out)
		if f.last != nil && bytes.Equal(b, f.last) {
			return nil
		}
		if err = push.WriteAddresses(f.dir, out); err == nil {
			f.last = b
		}
	}
	if err != nil && !f.failing {
		slog.Error("writing the push address file failed", "err", err)
	} else if err == nil && f.failing {
		slog.Info("writing the push address file works again")
	}
	f.failing = err != nil
	return err
}

// The notices go to both phones whatever their settings, and replace each
// other at the push service if a phone is off.
func bootMessage() push.Message {
	return push.Message{Title: "dogwatch", Body: "Pi restarted. Unlock to resume monitoring.", URL: "/", Topic: "status"}
}

// The unlock notice says what the hub does next with monitoring, from the
// latest session; if it was on, the hub turns it back on.
func unlockMessage(on bool) push.Message {
	body := "Unlocked. Monitoring is off."
	if on {
		body = "Unlocked. Monitoring is turning back on."
	}
	return push.Message{Title: "dogwatch", Body: body, URL: "/", Topic: "status"}
}

// BootNotice tells every phone in the address file that the Pi restarted. It
// runs before unlock, so it has only the push directory, read-only. Anything
// but a dead address is tried again until ctx ends, since the Pi's own DNS
// may still be starting. It reports to out and fails if a phone was missed.
func BootNotice(ctx context.Context, dir string, sender func(push.Keys) *push.Sender, out io.Writer) error {
	keys, err := push.LoadKeys(dir)
	if err != nil {
		return err
	}
	list, err := push.ReadAddresses(dir)
	if err != nil {
		return err
	}
	results := sender(keys).SendAll(ctx, list, bootMessage(), push.NoticeTTL,
		func(r push.Result) bool { return !r.Gone() })
	return report(out, "restart notice", results)
}

// UnlockNotice tells every phone that the container is unlocked.
// dogwatch-unlock runs it once the stack is up. Failures that may pass are
// tried again for up to a minute.
func UnlockNotice(ctx context.Context, st *store.Store, s *push.Sender, out io.Writer) error {
	last, ok, err := st.LatestMonitoring(ctx)
	if err != nil {
		return err
	}
	results, err := deliver(ctx, st, s, unlockMessage(ok && last.ResumesOn()), "unlock_notice")
	if err != nil {
		return err
	}
	return report(out, "unlock notice", results)
}

// deliver sends a notice to every phone with notifications on, trying again
// for up to a minute where that may help, and records how it went.
func deliver(ctx context.Context, st *store.Store, s *push.Sender, m push.Message, kind string) ([]push.Result, error) {
	list, err := st.PushAddresses(ctx, 0)
	if err != nil {
		return nil, err
	}
	addrs := make([]push.Address, len(list))
	for i, a := range list {
		addrs[i] = push.Address{Endpoint: a.Endpoint, P256dh: a.P256dh, Auth: a.Auth}
	}
	sendCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	results := s.SendAll(sendCtx, addrs, m, push.NoticeTTL, push.Result.Temporary)
	now := time.Now()
	sent := 0
	for i, r := range results {
		if r.OK() {
			sent++
		}
		if err := st.PushResult(ctx, now, list[i].ID, r.OK(), r.Gone()); err != nil {
			return nil, err
		}
	}
	return results, st.AddSystemEvent(ctx, now, kind, fmt.Sprintf("sent to %d of %d", sent, len(list)))
}

// notices sends the hub's own notices to both phones, one at a time, off the
// loops that make them.
type notices struct {
	st     *store.Store
	sender *push.Sender // nil: push is off, and notices go nowhere
	queue  chan push.Message
}

func newNotices(st *store.Store, sender *push.Sender) *notices {
	return &notices{st: st, sender: sender, queue: make(chan push.Message, 16)}
}

// send queues a notice without waiting.
func (n *notices) send(m push.Message) {
	if n.sender == nil {
		return
	}
	select {
	case n.queue <- m:
	default:
		slog.Error("a notice was dropped: too many waiting")
	}
}

func (n *notices) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case m := <-n.queue:
			if _, err := deliver(ctx, n.st, n.sender, m, "notice"); err != nil {
				slog.Error("sending a notice failed", "err", err)
			}
		}
	}
}

// report prints how a notice went, without the addresses themselves.
func report(out io.Writer, what string, results []push.Result) error {
	if len(results) == 0 {
		fmt.Fprintf(out, "%s: no phone has notifications on\n", what)
		return nil
	}
	sent := 0
	for i, r := range results {
		if r.OK() {
			sent++
			continue
		}
		fmt.Fprintf(out, "%s: phone %d of %d: %v\n", what, i+1, len(results), r.Err)
	}
	fmt.Fprintf(out, "%s: sent to %d of %d phones\n", what, sent, len(results))
	if sent < len(results) {
		return fmt.Errorf("%s: %d phones missed", what, len(results)-sent)
	}
	return nil
}
