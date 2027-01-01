package dispatch

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"git-event-hub/internal/metrics"
	"git-event-hub/internal/route"
	"git-event-hub/internal/sink"
	"git-event-hub/internal/store"
	"git-event-hub/internal/store/storetest"
	"git-event-hub/pkg/prevents"
)

// machine is a sink whose consumer connects to the hub. It acks the ids of
// acks and says nothing about the others.
type machine struct {
	sink.Tracker
	ready bool
	acks  map[string]bool
	sent  []string
}

func (m *machine) Ready() bool { return m.ready }

func (m *machine) Deliver(_ context.Context, batch []prevents.Event) ([]sink.Outcome, error) {
	var out []sink.Outcome
	for _, e := range batch {
		m.sent = append(m.sent, e.ID)
		if m.acks[e.ID] {
			out = append(out, sink.Outcome{ID: e.ID, State: sink.Acked})
		}
	}
	return out, nil
}

func pendingAttempts(t *testing.T, s *store.Store, key string) map[string]int {
	t.Helper()
	items, _, err := s.Claim(ctx, key, 100, time.Now())
	require.NoError(t, err)
	out := map[string]int{}
	for _, it := range items {
		out[it.Event.ID] = it.Attempts
	}
	return out
}

var machineTarget = route.Target{Subscriber: "machine", Sink: "m1"}

func TestNothingIsSentToASinkThatIsNotReadyButOldEventsExpire(t *testing.T) {
	s := storetest.New(t).Store()
	queue(t, s, []string{"e1"}, machineTarget)
	m := &machine{}
	c := &clock{t: time.Now()}
	d := newDispatcher(machineTarget.Key(), s, m, c, metrics.New())

	n, wait := d.Step(ctx)
	assert.Zero(t, n)
	assert.Positive(t, wait)
	assert.Empty(t, m.sent)
	assert.Equal(t, map[string]int{"e1": 0}, pendingAttempts(t, s, machineTarget.Key()))

	c.advance(2 * time.Hour)
	d.Step(ctx)
	assert.Empty(t, pendingAttempts(t, s, machineTarget.Key()), "maxAge still ends the wait")
}

func TestAnEventWithoutAnAckOfAReadySinkCountsNoAttempt(t *testing.T) {
	s := storetest.New(t).Store()
	queue(t, s, []string{"e1", "e2"}, machineTarget)
	m := &machine{ready: true}
	d := newDispatcher(machineTarget.Key(), s, m, &clock{t: time.Now()}, metrics.New())

	// The test policy gives up after three attempts of an ordinary sink.
	for range 5 {
		n, wait := d.Step(ctx)
		assert.Zero(t, n, "no ack: the dispatcher must pause")
		assert.Positive(t, wait)
	}
	assert.Equal(t, map[string]int{"e1": 0, "e2": 0}, pendingAttempts(t, s, machineTarget.Key()))

	m.acks = map[string]bool{"e2": true}
	d.Step(ctx)
	assert.Equal(t, map[string]int{"e1": 0}, pendingAttempts(t, s, machineTarget.Key()))
	rows, err := s.ListDeliveries(ctx, store.DeliveryQuery{})
	require.NoError(t, err)
	require.Len(t, rows, 1, "only the ack is a delivery")
	assert.Equal(t, "e2", rows[0].EventID)
	assert.Equal(t, store.OutcomeAcked, rows[0].Outcome)
}
