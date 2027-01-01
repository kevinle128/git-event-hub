// Package hub is the core of git-event-hub: it takes a webhook, checks and
// normalizes it, routes each event to the sinks of its subscribers, stores
// everything in one transaction, and keeps one dispatcher running per sink.
// It knows no HTTP framework; the HTTP layer calls Receive.
package hub

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"go.uber.org/zap"

	"git-event-hub/internal/config"
	"git-event-hub/internal/dispatch"
	"git-event-hub/internal/metrics"
	"git-event-hub/internal/normalize"
	"git-event-hub/internal/sink"
	"git-event-hub/internal/sink/stream"
	"git-event-hub/internal/source"
	"git-event-hub/internal/store"
)

// Hub accepts webhooks and runs the sink dispatchers.
type Hub struct {
	store   *store.Store
	cfg     *config.Store
	metrics *metrics.Registry
	log     *zap.Logger
	getenv  func(string) string

	rt atomic.Pointer[runtime]

	// consumerMu serializes a change of the consumer subscriptions: the
	// write, the reload from the database and the rebuild form one step, so
	// two changes cannot apply their results out of order.
	consumerMu sync.Mutex

	// machineMu serializes a new connection, the removal of old machines and
	// the stop, so none of them sees a machine half made.
	machineMu sync.Mutex

	mu        sync.Mutex
	consumers []store.Consumer // guarded by mu
	// machines holds the sink of every known machine, by machine id; a sink
	// outlives its dispatcher. Guarded by mu.
	machines    map[string]*stream.Sink
	dispatchers map[string]*running
	baseCtx     context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	// pollInterval is how often the config file is checked; tests shorten it.
	pollInterval time.Duration
	// helloTimeout and pingInterval time the event stream.
	helloTimeout time.Duration
	pingInterval time.Duration
	sockets      sync.WaitGroup // open sockets of machines
	stopped      bool           // no new socket is taken; guarded by mu
}

type running struct {
	d      *dispatch.Dispatcher
	spec   sinkSpec
	cancel context.CancelFunc
	done   chan struct{}
}

// New builds a hub from the current configuration. Call Start to run the
// dispatchers.
func New(st *store.Store, cfg *config.Store, m *metrics.Registry, log *zap.Logger, getenv func(string) string) (*Hub, error) {
	consumers, err := st.LoadConsumers(context.Background())
	if err != nil {
		return nil, fmt.Errorf("hub: load consumer subscriptions: %w", err)
	}
	known, err := st.LoadMachines(context.Background())
	if err != nil {
		return nil, fmt.Errorf("hub: load machines: %w", err)
	}
	rt, err := buildRuntime(cfg.Current(), getenv, routeConsumers(consumers))
	if err != nil {
		return nil, err
	}
	h := &Hub{
		store: st, cfg: cfg, metrics: m, log: log, getenv: getenv, consumers: consumers,
		dispatchers: map[string]*running{}, pollInterval: 2 * time.Second,
		machines:     map[string]*stream.Sink{},
		helloTimeout: 10 * time.Second, pingInterval: 30 * time.Second,
	}
	for _, mc := range known {
		h.machines[mc.MachineID] = stream.New(mc.MachineID, log)
		rt.router.AddMachines(mc.MachineID)
	}
	h.rt.Store(rt)
	return h, nil
}

// SetPollInterval changes how often the config file is checked. Call it
// before Start.
func (h *Hub) SetPollInterval(d time.Duration) { h.pollInterval = d }

// SetStreamTiming changes how long the event stream waits for a hello and how
// often it pings. Call it before Start.
func (h *Hub) SetStreamTiming(hello, ping time.Duration) {
	h.helloTimeout, h.pingInterval = hello, ping
}

// StreamTiming returns the values of SetStreamTiming.
func (h *Hub) StreamTiming() (hello, ping time.Duration) { return h.helloTimeout, h.pingInterval }

// Start runs the dispatchers, the config watcher and the pruning loop. They
// stop with Stop.
func (h *Hub) Start() error {
	ctx, cancel := context.WithCancel(context.Background())
	h.mu.Lock()
	h.baseCtx, h.cancel = ctx, cancel
	h.mu.Unlock()
	if err := h.apply(h.cfg.Current()); err != nil {
		cancel()
		return err
	}
	h.cfg.OnReloadError = func(error) { h.metrics.Inc("hub_config_reload_failed_total") }
	h.wg.Add(2)
	go func() {
		defer h.wg.Done()
		h.cfg.Watch(ctx, h.pollInterval, func(c *config.Config) {
			if err := h.apply(c); err != nil {
				h.log.Error("applying the new configuration failed", zap.Error(err))
				h.metrics.Inc("hub_config_reload_failed_total")
				return
			}
			h.metrics.Inc("hub_config_reloaded_total")
		})
	}()
	go func() { defer h.wg.Done(); h.pruneLoop(ctx) }()
	return nil
}

// Stop ends the dispatchers and loops and waits for them, then closes the
// sockets of the machines. The HTTP server does not close them.
func (h *Hub) Stop() {
	h.mu.Lock()
	cancel := h.cancel
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	h.wg.Wait()
	h.stopAll()
	h.closeSockets()
}

// closeSockets runs after the dispatchers have stopped, so a delivery that
// the stop ends is not taken for a lost socket.
func (h *Hub) closeSockets() {
	h.machineMu.Lock()
	h.mu.Lock()
	h.stopped = true
	for _, s := range h.machines {
		if c := s.Conn(); c != nil {
			c.Close(websocket.StatusGoingAway, "the hub is stopping")
		}
	}
	h.mu.Unlock()
	h.machineMu.Unlock()
	h.sockets.Wait()
}

// Apply swaps in a configuration now, as a reload does. Tests use it.
func (h *Hub) Apply(c *config.Config) error { return h.apply(c) }

// apply swaps in the runtime of c and reconciles the dispatchers. A sink
// whose entry did not change keeps running. Every connected machine gets the
// project list of c.
func (h *Hub) apply(c *config.Config) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.applyLocked(c); err != nil {
		return err
	}
	for _, s := range h.machines {
		if conn := s.Conn(); conn != nil {
			conn.Reload()
		}
	}
	return nil
}

// applyLocked is apply for a caller that holds h.mu. The sinks are the
// configured ones, the consumer subscriptions in h.consumers and the machines
// in h.machines.
func (h *Hub) applyLocked(c *config.Config) error {
	rt, err := buildRuntime(c, h.getenv, routeConsumers(h.consumers))
	if err != nil {
		return err
	}
	ids := slices.Sorted(maps.Keys(h.machines))
	rt.router.AddMachines(ids...)
	want := map[string]sinkSpec{}
	for _, sp := range enabledSinks(c) {
		want[sp.key] = sp
	}
	for _, sp := range consumerSinks(c, h.consumers) {
		want[sp.key] = sp
	}
	for _, sp := range machineSinks(c, ids) {
		want[sp.key] = sp
	}
	// Build every new adapter first, so a bad entry changes nothing.
	built := map[string]*dispatch.Dispatcher{}
	for key, sp := range want {
		if r, ok := h.dispatchers[key]; ok && reflect.DeepEqual(r.spec, sp) {
			continue
		}
		var adapter sink.EventSink
		if sp.machine != "" {
			adapter = h.machines[sp.machine]
		} else if adapter, err = newSink(sp, h.getenv); err != nil {
			return err
		}
		built[key] = dispatch.NewDispatcher(key, h.store, adapter, sp.cfg.Delivery, h.metrics, h.log)
	}
	h.rt.Store(rt)
	for key, r := range h.dispatchers {
		if _, keep := want[key]; keep && built[key] == nil {
			continue
		}
		r.cancel()
		<-r.done
		delete(h.dispatchers, key)
		h.log.Info("sink stopped", zap.String("sink", key))
	}
	for key, d := range built {
		ctx, cancel := context.WithCancel(h.baseCtx)
		r := &running{d: d, spec: want[key], cancel: cancel, done: make(chan struct{})}
		h.dispatchers[key] = r
		go func() { defer close(r.done); d.Run(ctx) }()
		h.log.Info("sink started", zap.String("sink", key), zap.String("type", want[key].cfg.Type))
	}
	return nil
}

// SaveConsumer stores the subscription (creating or replacing it by name) and
// rebuilds the router and the dispatchers, so it takes effect at once. The
// returned value has no secret.
func (h *Hub) SaveConsumer(ctx context.Context, c store.Consumer) (store.Consumer, error) {
	h.consumerMu.Lock()
	defer h.consumerMu.Unlock()
	saved, err := h.store.UpsertConsumer(ctx, c)
	if err != nil {
		return store.Consumer{}, err
	}
	if err := h.reloadConsumers(ctx); err != nil {
		return store.Consumer{}, err
	}
	return saved, nil
}

// DeleteConsumer removes the subscription and its pending deliveries and
// stops its dispatcher. A missing subscription is not an error.
func (h *Hub) DeleteConsumer(ctx context.Context, name string) error {
	h.consumerMu.Lock()
	defer h.consumerMu.Unlock()
	if err := h.store.DeleteConsumer(ctx, name); err != nil {
		return err
	}
	return h.reloadConsumers(ctx)
}

// reloadConsumers reads the subscriptions from the database and rebuilds the
// runtime with them. The caller holds consumerMu. The write is already
// committed, so a cancelled request must not leave the runtime stale.
func (h *Hub) reloadConsumers(ctx context.Context) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	consumers, err := h.store.LoadConsumers(rctx)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	prev := h.consumers
	h.consumers = consumers
	if h.baseCtx == nil {
		return nil // not started: Start builds the dispatchers
	}
	if err := h.applyLocked(h.rt.Load().cfg); err != nil {
		h.consumers = prev
		return err
	}
	return nil
}

func (h *Hub) stopAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for key, r := range h.dispatchers {
		r.cancel()
		<-r.done
		delete(h.dispatchers, key)
	}
}

func (h *Hub) wake(keys []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, k := range keys {
		if r, ok := h.dispatchers[k]; ok {
			r.d.Wake()
		}
	}
}

// Prune removes the machines that were not seen for the retention time, then
// the old data.
func (h *Hub) Prune(ctx context.Context) error {
	// A failed removal must not stop the pruning of old data.
	err := h.removeOldMachines(ctx)
	rt := h.rt.Load()
	return errors.Join(err, h.store.Prune(ctx, rt.cfg.Retention, pruneKeys(rt)))
}

func (h *Hub) removeOldMachines(ctx context.Context) error {
	h.machineMu.Lock()
	defer h.machineMu.Unlock()
	var connected []string
	h.mu.Lock()
	for id, s := range h.machines {
		if s.Ready() {
			connected = append(connected, id)
		}
	}
	h.mu.Unlock()
	// A connected machine is seen now. Without this, a restart would remove
	// one that has been connected for longer than the retention time.
	if err := h.store.TouchMachines(ctx, connected); err != nil {
		return err
	}
	gone, err := h.store.DeleteMachinesNotSeenSince(ctx, time.Now().Add(-machineRetention))
	if err != nil || len(gone) == 0 {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, id := range gone {
		delete(h.machines, id)
		h.log.Info("machine removed", zap.String("machine", id))
	}
	if h.baseCtx == nil {
		return nil
	}
	return h.applyLocked(h.rt.Load().cfg)
}

// Projects returns the project list of the configuration in force.
func (h *Hub) Projects() []stream.Project { return h.rt.Load().projects() }

// ErrStopping is the answer of Connect while the hub stops.
var ErrStopping = errors.New("the hub is stopping")

// Connect makes c the socket of a machine, and makes the queue of the machine
// on its first connection. From then on, events are queued for it. The older
// socket of the same machine is closed. The caller runs disconnect when c has
// ended.
func (h *Hub) Connect(ctx context.Context, machineID, name string, c *stream.Conn) (disconnect func(), err error) {
	h.machineMu.Lock()
	defer h.machineMu.Unlock()
	h.mu.Lock()
	stopped := h.stopped
	h.mu.Unlock()
	if stopped {
		return nil, ErrStopping
	}
	if err := h.store.SaveMachine(ctx, machineID, name); err != nil {
		return nil, err
	}
	h.mu.Lock()
	s, known := h.machines[machineID]
	if !known {
		s = stream.New(machineID, h.log)
		h.machines[machineID] = s
		if err := h.applyLocked(h.rt.Load().cfg); err != nil {
			delete(h.machines, machineID)
			h.mu.Unlock()
			return nil, err
		}
	}
	older := s.Attach(c)
	h.sockets.Add(1)
	h.mu.Unlock()
	if older != nil {
		older.Close(closeReplaced, "a newer connection of this machine")
	}
	h.wake([]string{config.MachineKey(machineID)})
	return func() {
		defer h.sockets.Done()
		s.Detach(c)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		// The retention time of an offline machine counts from now.
		if err := h.store.TouchMachines(ctx, []string{machineID}); err != nil {
			h.log.Error("saving the last seen time of a machine failed", zap.String("machine", machineID), zap.Error(err))
		}
	}, nil
}

// closeReplaced is the close code of a socket that a newer one replaced. Its
// client must not reconnect at once.
const closeReplaced websocket.StatusCode = 4409

func (h *Hub) pruneLoop(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if err := h.Prune(ctx); err != nil && ctx.Err() == nil {
			h.log.Error("prune failed", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// dropOutOfSourceScope is the drop reason for an event of a repository that
// the source's repos globs do not cover.
const dropOutOfSourceScope = "repo_out_of_source_scope"

// Result is the answer to a webhook.
type Result struct {
	// Status is the HTTP status for the forge.
	Status    int
	Accepted  int    `json:"accepted"`
	Dropped   int    `json:"dropped"`
	Duplicate bool   `json:"duplicate,omitempty"`
	Ignored   string `json:"ignored,omitempty"`
	Error     string `json:"error,omitempty"`
}

// MaxBodyBytes returns the body limit in force.
func (h *Hub) MaxBodyBytes() int64 { return h.rt.Load().cfg.Server.MaxBodyBytes }

// CheckSource answers for a source that is not active, before the body is
// read. ok is true when the source with the given name is active.
func (h *Hub) CheckSource(name string) (res Result, ok bool) {
	return h.checkSource(h.rt.Load(), name)
}

func (h *Hub) checkSource(rt *runtime, name string) (Result, bool) {
	if _, ok := rt.sources[name]; ok {
		return Result{}, true
	}
	if rt.disabled[name] {
		// 202, so that the forge does not mark the webhook as failing.
		h.metrics.Inc("hub_dropped_total", "source", name, "reason", "source_disabled")
		return Result{Status: http.StatusAccepted, Ignored: "source is disabled"}, false
	}
	return Result{Status: http.StatusNotFound, Error: "unknown source"}, false
}

// Receive handles one webhook delivery for the source with the given name.
// The body must be the raw bytes; the signature covers them.
func (h *Hub) Receive(ctx context.Context, name string, header http.Header, body []byte) Result {
	rt := h.rt.Load()
	if res, ok := h.checkSource(rt, name); !ok {
		return res
	}
	src := rt.sources[name]
	req := &source.Request{Method: http.MethodPost, Header: header, Body: body}
	if err := src.Verify(req); err != nil {
		reason := "signature"
		if errors.Is(err, source.ErrNoSignature) {
			reason = "no_signature"
		}
		h.metrics.Inc("hub_refused_total", "source", name, "reason", reason)
		h.log.Warn("webhook refused", zap.String("source", name), zap.String("reason", reason))
		return Result{Status: http.StatusUnauthorized, Error: "unauthorized"}
	}
	h.metrics.Inc("hub_received_total", "source", name)
	deliveryID, err := src.DeliveryID(req)
	if err != nil {
		h.metrics.Inc("hub_refused_total", "source", name, "reason", "no_delivery_id")
		return Result{Status: http.StatusBadRequest, Error: err.Error()}
	}
	log := h.log.With(zap.String("source", name), zap.String("delivery", deliveryID))
	seen, err := h.store.Seen(ctx, name, deliveryID)
	if err != nil {
		log.Error("store failed", zap.Error(err))
		return Result{Status: http.StatusInternalServerError, Error: "storage error"}
	}
	if seen {
		h.metrics.Inc("hub_deduped_total", "source", name)
		return Result{Status: http.StatusOK, Duplicate: true}
	}

	var drops []string
	idx := h.store.Index(ctx)
	events, err := src.Parse(req, normalize.Context{
		DeliveryID: deliveryID, ReceivedAt: time.Now().UTC(), Index: idx,
		Drop: func(reason string) { drops = append(drops, reason) },
	})
	if ierr := idx.Err(); ierr != nil {
		// Without the memory the events may lose their owner; the forge
		// must send the delivery again rather than have it dropped.
		log.Error("store failed", zap.Error(ierr))
		return Result{Status: http.StatusInternalServerError, Error: "storage error"}
	}
	if err != nil {
		h.metrics.Inc("hub_refused_total", "source", name, "reason", "payload")
		log.Warn("payload refused", zap.Error(err))
		return Result{Status: http.StatusBadRequest, Error: "payload does not match the forge format"}
	}
	// A source answers only for its own repositories. Events of other
	// repositories are dropped before routing and before the pull request
	// memory, so a forged payload cannot plant an owner either.
	if scope := rt.scopes[name]; len(scope) > 0 {
		kept := events[:0]
		for _, e := range events {
			if scope.Any(e.Repo) {
				kept = append(kept, e)
				continue
			}
			drops = append(drops, dropOutOfSourceScope)
		}
		events = kept
	}
	if len(events) == 0 && len(drops) == 0 {
		drops = append(drops, "no_events")
	}

	acc := store.Acceptance{Source: name, DeliveryID: deliveryID, EventType: eventType(header), Remember: events}
	var wake []string
	for _, e := range events {
		targets, reason := rt.router.Route(e)
		if reason != "" {
			log.Debug("event dropped", zap.String("event", e.ID), zap.String("kind", string(e.Kind)), zap.String("reason", reason))
			drops = append(drops, reason)
			continue
		}
		acc.Queue = append(acc.Queue, store.Queued{Event: e, Targets: targets})
		for _, t := range targets {
			wake = append(wake, t.Key())
		}
	}
	dropped := len(drops)
	acc.Dropped = dropped
	duplicate, err := h.store.Accept(ctx, acc)
	if err != nil {
		log.Error("store failed", zap.Error(err))
		return Result{Status: http.StatusInternalServerError, Error: "storage error"}
	}
	if duplicate {
		h.metrics.Inc("hub_deduped_total", "source", name)
		return Result{Status: http.StatusOK, Duplicate: true}
	}
	// Count only once the delivery is stored: a failed or duplicate one
	// comes again and must not be counted twice.
	for _, reason := range drops {
		h.metrics.Inc("hub_dropped_total", "source", name, "reason", reason)
	}
	for _, q := range acc.Queue {
		for _, t := range q.Targets {
			h.metrics.Inc("hub_queued_total", "subscriber", t.Subscriber, "sink", t.Key())
		}
	}
	h.wake(wake)
	log.Info("webhook accepted", zap.Int("events", len(events)), zap.Int("queued", len(acc.Queue)), zap.Int("dropped", dropped))
	return Result{Status: http.StatusAccepted, Accepted: len(acc.Queue), Dropped: dropped}
}

func eventType(h http.Header) string {
	for _, k := range []string{"X-GitHub-Event", "X-Gitlab-Event"} {
		if v := h.Get(k); v != "" {
			return v
		}
	}
	return ""
}

// Statuses returns the state of every running sink, sorted by queue name.
func (h *Hub) Statuses(ctx context.Context) []dispatch.Status {
	h.mu.Lock()
	ds := make([]*dispatch.Dispatcher, 0, len(h.dispatchers))
	for _, r := range h.dispatchers {
		ds = append(ds, r.d)
	}
	h.mu.Unlock()
	out := make([]dispatch.Status, 0, len(ds))
	for _, d := range ds {
		out = append(out, d.Status(ctx))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// Ping checks the database.
func (h *Hub) Ping(ctx context.Context) error { return h.store.Ping(ctx) }

// Store returns the store, for the read API.
func (h *Hub) Store() *store.Store { return h.store }

// Metrics returns the counter registry.
func (h *Hub) Metrics() *metrics.Registry { return h.metrics }
