// Package ingest receives Frigate's MQTT messages. It stamps each with the
// time it arrived, records it in the raw day files, and keeps the latest state
// that the health page and samples need. It never blocks the MQTT client: if
// recording stalls, messages are counted and dropped.
package ingest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"dogwatch/hub/internal/engine"
	"dogwatch/hub/internal/frigate"
	"dogwatch/hub/internal/store"
)

// Broker is how the hub reaches Mosquitto.
type Broker struct {
	URL      string // tcp://host:port
	User     string
	Password string
}

type Options struct {
	Store  *store.Store
	Broker Broker
	Now    func() time.Time // nil: time.Now
	// How often the raw files are written. Fewer, larger writes spare the card.
	FlushEvery time.Duration // zero: 10 s
	// How many messages may wait for recording before new ones are dropped.
	Buffer int // zero: 4096
	// Between connection attempts.
	Retry time.Duration // zero: 5 s
	// Called when Frigate reports it is online, so its config can be read again.
	OnFrigateOnline func()
	// Where decoded messages go, for the engine; nil: they aren't decoded.
	// Inputs that find it full are counted and dropped.
	Inputs chan<- engine.Input
}

// State is what the hub knows of the broker and Frigate.
type State struct {
	Broker       bool
	BrokerSince  time.Time
	BrokerError  string // why the last attempt or connection failed
	Frigate      string // online, offline, or stopped; empty until Frigate is heard from
	FrigateSince time.Time
	Profile      string // the active profile as Frigate reports it: off, none, or empty
	Stats        *frigate.Stats
	StatsAt      time.Time
	Cameras      map[string]map[string]string // camera → role → online, offline, or disabled
	Dropped      int64                        // messages dropped since the hub started
	WriteError   string                       // empty while recording works
	// Engine inputs dropped since the hub started, because the engine fell behind.
	InputsDropped int64
}

type Ingest struct {
	o          Options
	in         chan received
	dropped    atomic.Int64
	sorter     atomic.Pointer[frigate.Sorter]
	dec        Decoder // used only by loop
	inputsLost atomic.Int64

	mu      sync.Mutex
	state   State
	pending []event // system events to record at the next flush
	everUp  bool
	failing bool
	client  mqtt.Client // nil until Run starts
}

type received struct {
	at       time.Time
	topic    string
	retained bool
	payload  []byte
}

type event struct {
	at           time.Time
	kind, detail string
}

func New(o Options) *Ingest {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.FlushEvery == 0 {
		o.FlushEvery = 10 * time.Second
	}
	if o.Buffer == 0 {
		o.Buffer = 4096
	}
	if o.Retry == 0 {
		o.Retry = 5 * time.Second
	}
	if o.OnFrigateOnline == nil {
		o.OnFrigateOnline = func() {}
	}
	in := &Ingest{o: o, in: make(chan received, o.Buffer)}
	in.sorter.Store(frigate.NewSorter(nil, nil))
	in.state.BrokerSince = o.Now()
	in.state.Cameras = map[string]map[string]string{}
	return in
}

// SetSorter replaces the topic sorter, when the registry or Frigate's config
// changes.
func (in *Ingest) SetSorter(s *frigate.Sorter) { in.sorter.Store(s) }

// State returns a copy of the current state.
func (in *Ingest) State() State {
	in.mu.Lock()
	defer in.mu.Unlock()
	s := in.state
	s.Cameras = map[string]map[string]string{}
	for c, roles := range in.state.Cameras {
		s.Cameras[c] = maps.Clone(roles)
	}
	s.Dropped = in.dropped.Load()
	s.InputsDropped = in.inputsLost.Load()
	return s
}

// Run connects to the broker, retrying as needed, and records messages until
// ctx ends.
func (in *Ingest) Run(ctx context.Context) {
	opts := mqtt.NewClientOptions().
		AddBroker(in.o.Broker.URL).
		SetClientID("hub").
		SetUsername(in.o.Broker.User).
		SetPassword(in.o.Broker.Password).
		SetCleanSession(true).
		SetKeepAlive(30 * time.Second).
		SetConnectTimeout(10 * time.Second).
		SetConnectRetry(true).
		SetConnectRetryInterval(in.o.Retry).
		SetAutoReconnect(true).
		SetMaxReconnectInterval(time.Minute).
		SetOnConnectHandler(in.connected).
		SetConnectionLostHandler(in.lost).
		SetConnectionNotificationHandler(in.notified)
	client := mqtt.NewClient(opts)
	in.mu.Lock()
	in.client = client
	in.mu.Unlock()
	client.Connect() // keeps trying in the background

	loopCtx, stopLoop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); in.loop(loopCtx) }()
	<-ctx.Done()
	client.Disconnect(250)
	stopLoop()
	<-done
}

// connected subscribes to everything Frigate publishes, then asks Frigate to
// republish its state. A clean session forgets subscriptions, so this runs
// after every reconnect.
func (in *Ingest) connected(c mqtt.Client) {
	in.mu.Lock()
	in.state.Broker, in.state.BrokerSince, in.state.BrokerError = true, in.o.Now(), ""
	if in.everUp {
		in.pending = append(in.pending, event{in.o.Now(), "mqtt_connected", ""})
	}
	in.everUp = true
	in.mu.Unlock()
	go func() {
		topic := frigate.Prefix + "/#"
		t := c.Subscribe(topic, 1, in.receive)
		err := errors.New("no answer to the subscription")
		if t.WaitTimeout(10 * time.Second) {
			err = t.Error()
		}
		if st, ok := t.(*mqtt.SubscribeToken); ok && err == nil && st.Result()[topic] == 0x80 {
			err = errors.New("the broker refused the subscription")
		}
		if err != nil {
			in.mu.Lock()
			in.state.BrokerError = err.Error()
			in.mu.Unlock()
			return
		}
		c.Publish(frigate.Prefix+"/onConnect", 0, false, "")
	}()
}

// SetProfile asks Frigate to switch to a profile: off, or none for no
// profile. Frigate answers on its profile state topic, and only if the
// switch worked. Nothing is queued while the broker is unreachable, so a
// command can't reach Frigate after the hub has moved on; the caller sends it
// again.
func (in *Ingest) SetProfile(profile string) error {
	in.mu.Lock()
	c := in.client
	in.mu.Unlock()
	if c == nil || !c.IsConnectionOpen() {
		return errors.New("not connected to the broker")
	}
	t := c.Publish(frigate.Prefix+"/profile/set", 0, false, profile)
	if !t.WaitTimeout(5 * time.Second) {
		return errors.New("the broker didn't take the command")
	}
	return t.Error()
}

// lost also tells the engine that no camera can be heard until the
// connection is back and each camera reports in again.
func (in *Ingest) lost(_ mqtt.Client, err error) {
	now := in.o.Now()
	in.mu.Lock()
	in.state.Broker, in.state.BrokerSince = false, now
	in.state.BrokerError = errorText(err)
	in.pending = append(in.pending, event{now, "mqtt_lost", errorText(err)})
	in.mu.Unlock()
	in.send(engine.Input{Kind: engine.Coverage, At: now, Cause: engine.BrokerDown})
}

// send passes an input to the engine without waiting, counting it if the
// engine has fallen behind.
func (in *Ingest) send(x engine.Input) {
	if in.o.Inputs == nil {
		return
	}
	select {
	case in.o.Inputs <- x:
	default:
		in.inputsLost.Add(1)
	}
}

// notified keeps the reason a connection attempt failed, such as a wrong
// password, for the health page.
func (in *Ingest) notified(_ mqtt.Client, n mqtt.ConnectionNotification) {
	var reason error
	switch f := n.(type) {
	case mqtt.ConnectionNotificationBrokerFailed:
		reason = f.Reason
	case mqtt.ConnectionNotificationFailed:
		reason = f.Reason
	default:
		return
	}
	in.mu.Lock()
	in.state.BrokerError = errorText(reason)
	in.mu.Unlock()
}

func errorText(err error) string {
	if err == nil {
		return "connection closed"
	}
	return err.Error()
}

// receive runs on the MQTT client's goroutine, so it only queues.
func (in *Ingest) receive(_ mqtt.Client, m mqtt.Message) {
	r := received{at: in.o.Now(), topic: m.Topic(), retained: m.Retained(), payload: bytes.Clone(m.Payload())}
	select {
	case in.in <- r:
	default:
		in.dropped.Add(1)
	}
}

type batch struct {
	msgs   []store.RawMessage
	levels []store.AudioLevel
}

const maxBatch = 2000

func (in *Ingest) loop(ctx context.Context) {
	t := time.NewTicker(in.o.FlushEvery)
	defer t.Stop()
	var b batch
	for {
		select {
		case r := <-in.in:
			in.handle(r, &b)
			if len(b.msgs)+len(b.levels) >= maxBatch {
				in.flush(ctx, &b)
			}
		case <-t.C:
			in.flush(ctx, &b)
		case <-ctx.Done():
		drain:
			for {
				select {
				case r := <-in.in:
					in.handle(r, &b)
				default:
					break drain
				}
			}
			final, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			in.flush(final, &b)
			cancel()
			return
		}
	}
}

func (in *Ingest) handle(r received, b *batch) {
	t := in.sorter.Load().Sort(r.topic, r.payload)
	if in.o.Inputs != nil {
		for _, x := range in.dec.Decode(r.at, t, r.retained, r.payload) {
			in.send(x)
		}
	}
	switch t.Kind {
	case frigate.Snapshot, frigate.RMS:
		return
	case frigate.DBFS:
		if v, err := strconv.ParseFloat(strings.TrimSpace(string(r.payload)), 64); err == nil {
			b.levels = append(b.levels, store.AudioLevel{At: r.at, Camera: t.Camera, DBFS: v})
		}
		return
	case frigate.StatsUpdate:
		if s, err := frigate.ParseStats(r.payload); err == nil {
			in.mu.Lock()
			in.state.Stats, in.state.StatsAt = s, r.at
			in.mu.Unlock()
		}
		return
	case frigate.Available:
		in.available(r)
	case frigate.Profile:
		in.mu.Lock()
		in.state.Profile = string(r.payload)
		in.mu.Unlock()
	case frigate.Status:
		in.mu.Lock()
		if in.state.Cameras[t.Camera] == nil {
			in.state.Cameras[t.Camera] = map[string]string{}
		}
		in.state.Cameras[t.Camera][t.Role] = string(r.payload)
		in.mu.Unlock()
	}
	b.msgs = append(b.msgs, store.RawMessage{ReceivedAt: r.at, Camera: t.Camera, Topic: r.topic, Retained: r.retained, Payload: r.payload})
}

// available follows Frigate's availability. A retained message only tells
// the hub the current value, so it isn't recorded as a change. The cameras'
// statuses end with Frigate: one that starts with a camera off never says so.
func (in *Ingest) available(r received) {
	v := string(r.payload)
	in.mu.Lock()
	changed := v != in.state.Frigate
	if changed {
		in.state.Frigate, in.state.FrigateSince = v, r.at
		if v != "online" {
			clear(in.state.Cameras)
		}
		if !r.retained {
			in.pending = append(in.pending, event{r.at, "frigate", v})
		}
	}
	in.mu.Unlock()
	if changed && v == "online" {
		in.o.OnFrigateOnline()
	}
}

// flush records the batch and any pending system events. A batch that can't
// be written is dropped and counted, so memory stays bounded.
func (in *Ingest) flush(ctx context.Context, b *batch) {
	in.mu.Lock()
	events := in.pending
	in.pending = nil
	in.mu.Unlock()
	for _, e := range events {
		if err := in.o.Store.AddSystemEvent(ctx, e.at, e.kind, e.detail); err != nil {
			slog.Error("recording a system event failed", "err", err)
		}
	}
	if len(b.msgs)+len(b.levels) == 0 {
		return
	}
	err := in.o.Store.Raw.Write(ctx, b.msgs, b.levels)
	if err != nil {
		in.dropped.Add(int64(len(b.msgs) + len(b.levels)))
	}
	in.mu.Lock()
	switch {
	case err != nil && !in.failing:
		slog.Error("recording Frigate's messages failed", "err", err)
	case err == nil && in.failing:
		slog.Info("recording Frigate's messages works again")
	}
	in.failing = err != nil
	in.state.WriteError = ""
	if err != nil {
		in.state.WriteError = err.Error()
	}
	in.mu.Unlock()
	*b = batch{}
}
