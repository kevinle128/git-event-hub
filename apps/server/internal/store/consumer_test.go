package store_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"git-event-hub/internal/config"
	"git-event-hub/internal/route"
	"git-event-hub/internal/sink/sinktest"
	"git-event-hub/internal/store"
	"git-event-hub/internal/store/storetest"
)

func consumer(name string) store.Consumer {
	return store.Consumer{
		Name: name, URL: "http://plane.test/hook", Secret: "s3cret",
		Kinds: []string{"opened", "merged"}, Providers: []string{"gitlab"},
	}
}

func TestUpsertConsumerCreatesThenUpdatesTheSameRow(t *testing.T) {
	s := storetest.New(t).Store()
	first, err := s.UpsertConsumer(ctx, consumer("plane:a"))
	require.NoError(t, err)
	assert.NotZero(t, first.ID)

	c := consumer("plane:a")
	c.URL, c.Kinds, c.Providers, c.Secret = "http://plane.test/other", []string{"closed"}, []string{"github", "gitlab"}, "new"
	second, err := s.UpsertConsumer(ctx, c)
	require.NoError(t, err)
	assert.Equal(t, first.ID, second.ID, "a second save keeps the row")

	all, err := s.LoadConsumers(ctx)
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.Equal(t, "http://plane.test/other", all[0].URL)
	assert.Equal(t, []string{"closed"}, all[0].Kinds)
	assert.Equal(t, []string{"github", "gitlab"}, all[0].Providers)
	assert.Equal(t, "new", all[0].Secret)
}

func TestGetConsumerNeverReturnsTheSecret(t *testing.T) {
	s := storetest.New(t).Store()
	_, err := s.UpsertConsumer(ctx, consumer("plane:a"))
	require.NoError(t, err)
	got, ok, err := s.GetConsumer(ctx, "plane:a")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "http://plane.test/hook", got.URL)
	assert.Empty(t, got.Secret)
	_, ok, err = s.GetConsumer(ctx, "plane:missing")
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestDeleteConsumerDropsItsQueueAndNoOtherQueue(t *testing.T) {
	s := storetest.New(t).Store()
	_, err := s.UpsertConsumer(ctx, consumer("plane:a"))
	require.NoError(t, err)
	target := route.Target{Subscriber: config.ConsumerSubscriber, Sink: "plane:a"}
	accept(t, s, "d1", store.Queued{Event: sinktest.Event("e1"), Targets: []route.Target{target, kevin("omb")}})

	require.NoError(t, s.DeleteConsumer(ctx, "plane:a"))
	_, ok, err := s.GetConsumer(ctx, "plane:a")
	require.NoError(t, err)
	assert.False(t, ok)
	st, err := s.Stats(ctx, "consumer/plane:a")
	require.NoError(t, err)
	assert.Zero(t, st.Pending, "pending deliveries of a deleted consumer are dropped")
	st, err = s.Stats(ctx, "kevin/omb")
	require.NoError(t, err)
	assert.Equal(t, 1, st.Pending)
	require.NoError(t, s.DeleteConsumer(ctx, "plane:a"), "a second delete is not an error")
}

func TestConsumersSurviveARestart(t *testing.T) {
	db := storetest.New(t)
	_, err := db.Store().UpsertConsumer(ctx, consumer("plane:a"))
	require.NoError(t, err)
	all, err := db.Reopen().LoadConsumers(ctx)
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.Equal(t, "plane:a", all[0].Name)
}

func TestPruneKeepsPendingRowsOfConsumerQueues(t *testing.T) {
	s := storetest.New(t).Store()
	start := time.Now()
	s.SetClock(func() time.Time { return start })
	target := route.Target{Subscriber: config.ConsumerSubscriber, Sink: "plane:a"}
	accept(t, s, "d1", store.Queued{Event: sinktest.Event("waiting"), Targets: []route.Target{target}})

	s.SetClock(func() time.Time { return start.Add(40 * 24 * time.Hour) })
	ret := config.Retention{ReceiptsDays: 14, EventsDays: 30, IndexDays: 60}
	require.NoError(t, s.Prune(ctx, ret, []string{"kevin/omb", "consumer/plane:a"}))
	st, err := s.Stats(ctx, "consumer/plane:a")
	require.NoError(t, err)
	assert.Equal(t, 1, st.Pending, "a listed consumer queue is kept")

	require.NoError(t, s.Prune(ctx, ret, []string{"kevin/omb"}))
	st, err = s.Stats(ctx, "consumer/plane:a")
	require.NoError(t, err)
	assert.Zero(t, st.Pending, "an unlisted queue is pruned")
}
