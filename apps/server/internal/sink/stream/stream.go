// Package stream is the sink of one machine on the event stream. The machine
// opens a WebSocket to the hub; the hub sends it events and it acks each one.
// The hub never calls the machine.
package stream

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"

	"github.com/coder/websocket"
	"go.uber.org/zap"

	"git-event-hub/internal/sink"
	"git-event-hub/pkg/prevents"
)

var errNoAck = errors.New("the machine did not ack in time")

// Sink is the sink of one machine. It lives as long as the hub knows the
// machine, so a configuration reload keeps the attached socket.
type Sink struct {
	sink.Tracker
	machineID string
	log       *zap.Logger

	mu   sync.Mutex
	conn *Conn // guarded by mu
}

// New returns the sink of a machine with no socket.
func New(machineID string, log *zap.Logger) *Sink { return &Sink{machineID: machineID, log: log} }

// Attach makes c the socket of the machine and returns the one that it
// replaces, or nil.
func (s *Sink) Attach(c *Conn) *Conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.conn
	s.conn = c
	return old
}

// Detach removes c. It does nothing when a newer socket has replaced c.
func (s *Sink) Detach(c *Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == c {
		s.conn = nil
	}
}

// Conn returns the socket of the machine, or nil when none is usable.
func (s *Sink) Conn() *Conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil || s.conn.isClosed() {
		return nil
	}
	return s.conn
}

// Ready reports whether the machine is connected. The dispatcher claims no
// event while it is not, so an offline machine uses no delivery attempt.
func (s *Sink) Ready() bool { return s.Conn() != nil }

// Deliver sends the batch and waits for one ack per event. It answers only for
// the acked events and never fails the batch, so every other event stays
// pending with no attempt counted.
//
// A delivery that runs out of time has a lost socket: a sleeping computer
// leaves it half open. The socket is then closed, and the machine gets the
// other events again after it reconnects. A context that is cancelled instead
// (reload, shutdown) leaves the socket as it is.
func (s *Sink) Deliver(ctx context.Context, events []prevents.Event) ([]sink.Outcome, error) {
	c := s.Conn()
	if c == nil {
		return nil, nil
	}
	b := c.expect(events)
	send(ctx, c, events)
	select {
	case <-b.done:
	case <-ctx.Done():
	case <-c.closed:
	}
	acked := c.take(b)
	switch {
	case len(acked) == len(events):
		s.Record(nil)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		first := slices.IndexFunc(events, func(e prevents.Event) bool { return !slices.Contains(acked, e.ID) })
		s.log.Warn("closing a machine that did not ack in time",
			zap.String("machine", s.machineID), zap.String("event", events[first].ID))
		s.Detach(c)
		c.Close(websocket.StatusPolicyViolation, "no ack in time")
		s.Record(errNoAck)
	}
	out := make([]sink.Outcome, len(acked))
	for i, id := range acked {
		out[i] = sink.Outcome{ID: id, State: sink.Acked}
	}
	return out, nil
}

// send hands the events to the writer of the socket, until the delivery or the
// socket ends.
func send(ctx context.Context, c *Conn, events []prevents.Event) {
	for _, e := range events {
		// The event was read from its stored JSON, so it encodes again.
		data, _ := json.Marshal(struct {
			Type  string         `json:"type"`
			Event prevents.Event `json:"event"`
		}{"event", e})
		select {
		case c.events <- data:
		case <-ctx.Done():
			return
		case <-c.closed:
			return
		}
	}
}
