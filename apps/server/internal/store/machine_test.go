package store_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"git-event-hub/internal/route"
	"git-event-hub/internal/sink/sinktest"
	"git-event-hub/internal/store"
	"git-event-hub/internal/store/storetest"
)

const (
	laptop  = "0b8f6a3e-6c1d-4f6e-9d0a-2f7c9f1e5a11"
	desktop = "7c2d9e40-1a5b-4c8f-b3e2-9a1d6f4c8b22"
)

func machineIDs(t *testing.T, s *store.Store) []string {
	t.Helper()
	all, err := s.LoadMachines(ctx)
	require.NoError(t, err)
	var ids []string
	for _, m := range all {
		ids = append(ids, m.MachineID)
	}
	return ids
}

func TestSavingAMachineAgainKeepsOneRowWithTheNewName(t *testing.T) {
	db := storetest.New(t)
	s := db.Store()
	require.NoError(t, s.SaveMachine(ctx, laptop, "old-host"))
	require.NoError(t, s.SaveMachine(ctx, desktop, "desk"))
	require.NoError(t, s.SaveMachine(ctx, laptop, "new-host"))

	all, err := db.Reopen().LoadMachines(ctx)
	require.NoError(t, err)
	require.Len(t, all, 2, "the machines survive a restart")
	assert.Equal(t, laptop, all[0].MachineID)
	assert.Equal(t, "new-host", all[0].Name)
}

func TestMachinesNotSeenSinceTheCutoffGoWithTheirQueues(t *testing.T) {
	s := storetest.New(t).Store()
	now := time.Now()
	s.SetClock(func() time.Time { return now.Add(-48 * time.Hour) })
	require.NoError(t, s.SaveMachine(ctx, laptop, "laptop"))
	require.NoError(t, s.SaveMachine(ctx, desktop, "desktop"))
	s.SetClock(func() time.Time { return now })
	require.NoError(t, s.TouchMachines(ctx, []string{desktop}))
	accept(t, s, "d1", store.Queued{Event: sinktest.Event("e1"), Targets: []route.Target{
		{Subscriber: "machine", Sink: laptop}, {Subscriber: "machine", Sink: desktop}, kevin("omb"),
	}})

	gone, err := s.DeleteMachinesNotSeenSince(ctx, now.Add(-24*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, []string{laptop}, gone)
	assert.Equal(t, []string{desktop}, machineIDs(t, s))
	for key, pending := range map[string]int{"machine/" + laptop: 0, "machine/" + desktop: 1, "kevin/omb": 1} {
		st, err := s.Stats(ctx, key)
		require.NoError(t, err)
		assert.Equal(t, pending, st.Pending, key)
	}
}

func TestOnlyTheFirstSaveOfAMachineEmptiesItsQueue(t *testing.T) {
	s := storetest.New(t).Store()
	pending := func(key string) int {
		t.Helper()
		st, err := s.Stats(ctx, key)
		require.NoError(t, err)
		return st.Pending
	}
	queued := func(delivery string, targets ...route.Target) {
		t.Helper()
		accept(t, s, delivery, store.Queued{Event: sinktest.Event(delivery), Targets: targets})
	}
	queued("left-over", route.Target{Subscriber: "machine", Sink: laptop}, route.Target{Subscriber: "machine", Sink: desktop}, kevin("omb"))

	require.NoError(t, s.SaveMachine(ctx, laptop, "laptop"))
	assert.Zero(t, pending("machine/"+laptop))
	assert.Equal(t, 1, pending("machine/"+desktop), "other queues keep their rows")
	assert.Equal(t, 1, pending("kevin/omb"))

	queued("later", route.Target{Subscriber: "machine", Sink: laptop})
	require.NoError(t, s.SaveMachine(ctx, laptop, "laptop"))
	assert.Equal(t, 1, pending("machine/"+laptop), "a known machine keeps its queue")
}
