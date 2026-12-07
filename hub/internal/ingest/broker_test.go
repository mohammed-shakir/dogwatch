package ingest

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
)

// fakeBroker speaks just enough MQTT 3.1.1 for one client: CONNECT with a
// username and password, SUBSCRIBE, PUBLISH at QoS 0 and 1, and PINGREQ.
type fakeBroker struct {
	ln         net.Listener
	user, pass string

	mu        sync.Mutex
	conns     map[net.Conn]*bufio.Writer
	subs      map[net.Conn][]string
	retained  map[string][]byte
	published []string // topics clients published
	payloads  []string // and what they published, in the same order
	connects  int      // successful logins
	refusals  int
	changed   chan struct{}
}

func newFakeBroker(t *testing.T, user, pass string) *fakeBroker {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &fakeBroker{ln: ln, user: user, pass: pass, conns: map[net.Conn]*bufio.Writer{},
		subs: map[net.Conn][]string{}, retained: map[string][]byte{}, changed: make(chan struct{}, 100)}
	go b.accept()
	t.Cleanup(func() { ln.Close(); b.drop() })
	return b
}

func (b *fakeBroker) url() string { return "tcp://" + b.ln.Addr().String() }

func (b *fakeBroker) accept() {
	for {
		c, err := b.ln.Accept()
		if err != nil {
			return
		}
		go b.serve(c)
	}
}

func (b *fakeBroker) notify() {
	select {
	case b.changed <- struct{}{}:
	default:
	}
}

func (b *fakeBroker) serve(c net.Conn) {
	defer func() {
		b.mu.Lock()
		delete(b.conns, c)
		delete(b.subs, c)
		b.mu.Unlock()
		c.Close()
	}()
	r := bufio.NewReader(c)
	for {
		header, body, err := readPacket(r)
		if err != nil {
			return
		}
		switch header >> 4 {
		case 1: // CONNECT
			user, pass := parseConnect(body)
			b.mu.Lock()
			if user != b.user || pass != b.pass {
				b.refusals++
				b.mu.Unlock()
				writePacket(c, 0x20, []byte{0, 5}) // not authorized
				b.notify()
				return
			}
			b.connects++
			b.conns[c] = bufio.NewWriter(c)
			b.mu.Unlock()
			b.write(c, 0x20, []byte{0, 0})
			b.notify()
		case 8: // SUBSCRIBE
			id, filters := body[:2], []string{}
			for rest := body[2:]; len(rest) > 2; {
				var f string
				f, rest = readString(rest)
				filters = append(filters, f)
				rest = rest[1:] // requested QoS
			}
			ack := append([]byte{}, id...)
			for range filters {
				ack = append(ack, 1)
			}
			b.mu.Lock()
			b.subs[c] = append(b.subs[c], filters...)
			b.mu.Unlock()
			b.write(c, 0x90, ack)
			b.mu.Lock()
			for topic, payload := range b.retained {
				if matches(filters, topic) {
					b.writeLocked(c, 0x31, publishBody(topic, payload))
				}
			}
			b.mu.Unlock()
			b.notify()
		case 3: // PUBLISH
			topic, rest := readString(body)
			if qos := header >> 1 & 3; qos > 0 {
				b.write(c, 0x40, rest[:2])
				rest = rest[2:]
			}
			b.mu.Lock()
			b.published = append(b.published, topic)
			b.payloads = append(b.payloads, string(rest))
			b.mu.Unlock()
			b.notify()
		case 12: // PINGREQ
			b.write(c, 0xd0, nil)
		case 14: // DISCONNECT
			return
		}
	}
}

// send publishes to every subscribed client, as Frigate would through the
// broker. A retained message is also kept for later subscribers.
func (b *fakeBroker) send(topic string, payload []byte, retain bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if retain {
		b.retained[topic] = payload
	}
	for c, filters := range b.subs {
		if matches(filters, topic) {
			// Delivered to a current subscriber, so not flagged as retained.
			b.writeLocked(c, 0x30, publishBody(topic, payload))
		}
	}
}

// drop closes every connection, as a broker restart would.
func (b *fakeBroker) drop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for c := range b.conns {
		c.Close()
	}
}

func (b *fakeBroker) snapshot() (connects, refusals int, published []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.connects, b.refusals, append([]string{}, b.published...)
}

func (b *fakeBroker) subscribed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, f := range b.subs {
		if len(f) > 0 {
			return true
		}
	}
	return false
}

func (b *fakeBroker) write(c net.Conn, header byte, body []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.writeLocked(c, header, body)
}

func (b *fakeBroker) writeLocked(c net.Conn, header byte, body []byte) {
	if w := b.conns[c]; w != nil {
		writePacket(w, header, body)
		w.Flush()
	}
}

func matches(filters []string, topic string) bool {
	for _, f := range filters {
		if p, ok := strings.CutSuffix(f, "#"); ok && strings.HasPrefix(topic, p) || f == topic {
			return true
		}
	}
	return false
}

func readPacket(r *bufio.Reader) (byte, []byte, error) {
	header, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	n, err := binary.ReadUvarint(r) // MQTT's remaining length is a base-128 varint
	if err != nil {
		return 0, nil, err
	}
	if n > 1<<20 {
		return 0, nil, errors.New("packet too large")
	}
	body := make([]byte, n)
	_, err = io.ReadFull(r, body)
	return header, body, err
}

func writePacket(w io.Writer, header byte, body []byte) {
	p := binary.AppendUvarint([]byte{header}, uint64(len(body)))
	w.Write(append(p, body...))
}

func readString(b []byte) (string, []byte) {
	n := int(binary.BigEndian.Uint16(b))
	return string(b[2 : 2+n]), b[2+n:]
}

func publishBody(topic string, payload []byte) []byte {
	b := binary.BigEndian.AppendUint16(nil, uint16(len(topic)))
	return append(append(b, topic...), payload...)
}

// parseConnect returns the username and password of a CONNECT packet.
func parseConnect(body []byte) (user, pass string) {
	_, rest := readString(body) // protocol name
	flags := rest[1]
	rest = rest[4:]            // level, flags, keep-alive
	_, rest = readString(rest) // client id
	if flags&0x04 != 0 {
		_, rest = readString(rest) // will topic
		_, rest = readString(rest) // will message
	}
	if flags&0x80 != 0 {
		user, rest = readString(rest)
	}
	if flags&0x40 != 0 {
		pass, _ = readString(rest)
	}
	return user, pass
}
