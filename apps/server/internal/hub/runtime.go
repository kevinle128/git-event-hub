package hub

import (
	"fmt"
	"time"

	"git-event-hub/internal/config"
	"git-event-hub/internal/glob"
	"git-event-hub/internal/route"
	"git-event-hub/internal/sink"
	"git-event-hub/internal/sink/stream"
	"git-event-hub/internal/sink/webhook"
	"git-event-hub/internal/source"
	"git-event-hub/internal/store"
)

// runtime is everything that is built from one configuration: the sources
// that accept webhooks and the router. A reload builds a new runtime and
// swaps it in whole.
type runtime struct {
	cfg      *config.Config
	sources  map[string]source.WebhookSource
	disabled map[string]bool
	// scopes holds the repository globs of each source that sets repos. A
	// source without an entry answers for every repository.
	scopes map[string]glob.Set
	router *route.Router
}

func buildRuntime(cfg *config.Config, getenv func(string) string, consumers []route.Consumer) (*runtime, error) {
	rt := &runtime{cfg: cfg, sources: map[string]source.WebhookSource{}, disabled: map[string]bool{}, scopes: map[string]glob.Set{}}
	for _, sc := range cfg.Sources {
		if !sc.On() {
			rt.disabled[sc.Name] = true
			continue
		}
		src, err := source.New(sc.AdapterType(), source.Settings{ID: sc.Name, Secret: getenv(sc.SecretEnv)})
		if err != nil {
			return nil, fmt.Errorf("config: source %s: %w (variable %s)", sc.Name, err, sc.SecretEnv)
		}
		rt.sources[sc.Name] = src
		if len(sc.Repos) > 0 {
			scope, err := glob.CompileSet(sc.Repos)
			if err != nil {
				return nil, fmt.Errorf("config: source %s: %w", sc.Name, err)
			}
			rt.scopes[sc.Name] = scope
		}
	}
	r, err := route.New(cfg, consumers...)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	rt.router = r
	return rt, nil
}

// sinkSpec is an enabled sink with its queue name. consumer is set for a
// consumer subscription, whose url and secret come from the API. machine is
// set for a machine of the event stream.
type sinkSpec struct {
	key      string
	cfg      config.Sink
	consumer *consumerSpec
	machine  string
}

// consumerSpec is what a running consumer sink was built from. Comparing two
// of them says whether the sink must be rebuilt.
type consumerSpec struct {
	URL    string
	Secret string
}

func enabledSinks(cfg *config.Config) []sinkSpec {
	var out []sinkSpec
	for _, s := range cfg.Subscribers {
		if !s.On() {
			continue
		}
		for _, k := range s.Sinks {
			if k.On() {
				out = append(out, sinkSpec{key: config.Key(s.ID, k.Name), cfg: k})
			}
		}
	}
	return out
}

// consumerSinks returns one sink spec for each consumer subscription. A
// consumer follows the default delivery policy.
func consumerSinks(cfg *config.Config, consumers []store.Consumer) []sinkSpec {
	out := make([]sinkSpec, 0, len(consumers))
	for _, c := range consumers {
		out = append(out, sinkSpec{
			key:      config.ConsumerKey(c.Name),
			cfg:      config.Sink{Name: c.Name, Type: webhook.Type, Delivery: cfg.Defaults.Delivery},
			consumer: &consumerSpec{URL: c.URL, Secret: c.Secret},
		})
	}
	return out
}

// machineRetention is how long the hub keeps an event for an offline machine,
// and a machine that it does not see.
const machineRetention = 7 * 24 * time.Hour

// machineSinks returns one sink spec for each machine. A machine follows the
// default batch size and timeout; only its age limit differs.
func machineSinks(cfg *config.Config, ids []string) []sinkSpec {
	delivery := cfg.Defaults.Delivery
	delivery.MaxAge = machineRetention
	out := make([]sinkSpec, 0, len(ids))
	for _, id := range ids {
		out = append(out, sinkSpec{
			key:     config.MachineKey(id),
			cfg:     config.Sink{Name: id, Type: "stream", Delivery: delivery},
			machine: id,
		})
	}
	return out
}

// projects is the project list of the event stream: one entry for each source
// that is on. A source without repos accepts every repository, which "**"
// says in the glob rules of the hub.
func (rt *runtime) projects() []stream.Project {
	out := []stream.Project{}
	for _, sc := range rt.cfg.Sources {
		src, on := rt.sources[sc.Name]
		if !on {
			continue
		}
		repos := sc.Repos
		if len(repos) == 0 {
			repos = []string{"**"}
		}
		out = append(out, stream.Project{Provider: src.Provider(), Repos: repos})
	}
	return out
}

// routeConsumers is what the router needs of each consumer subscription.
func routeConsumers(consumers []store.Consumer) []route.Consumer {
	out := make([]route.Consumer, 0, len(consumers))
	for _, c := range consumers {
		out = append(out, route.Consumer{Name: c.Name, Kinds: c.Kinds, Providers: c.Providers})
	}
	return out
}

func newSink(sp sinkSpec, getenv func(string) string) (sink.EventSink, error) {
	if sp.consumer != nil {
		s, err := webhook.NewHMAC(sp.consumer.URL, sp.consumer.Secret)
		if err != nil {
			return nil, fmt.Errorf("consumer %s: %w", sp.cfg.Name, err)
		}
		return s, nil
	}
	s, err := sink.New(sp.cfg.Type, sink.Spec{
		Name: sp.key, Settings: sp.cfg.Settings, Env: getenv,
		Providers: sp.cfg.Filter.Providers, BatchSize: sp.cfg.Delivery.BatchSize,
	})
	if err != nil {
		return nil, fmt.Errorf("config: sink %s: %w", sp.key, err)
	}
	return s, nil
}

// Check returns the function that config.NewStore runs on each
// configuration. It builds every source, the router and every enabled sink
// once, so a missing secret, an unknown adapter type or a typo in a sink
// setting stops the load; on a reload the old configuration stays in force.
func Check(getenv func(string) string) func(*config.Config) error {
	return func(cfg *config.Config) error {
		if _, err := buildRuntime(cfg, getenv, nil); err != nil {
			return err
		}
		for _, sp := range enabledSinks(cfg) {
			if _, err := newSink(sp, getenv); err != nil {
				return err
			}
		}
		return nil
	}
}

// configuredKeys lists the queue of every sink in the configuration, enabled
// or not. Prune deletes only the rows of sinks that are gone from the file.
func configuredKeys(cfg *config.Config) []string {
	var out []string
	for _, s := range cfg.Subscribers {
		for _, k := range s.Sinks {
			out = append(out, config.Key(s.ID, k.Name))
		}
	}
	return out
}

// pruneKeys lists the queues that Prune must keep: every configured sink,
// every consumer subscription and every machine.
func pruneKeys(rt *runtime) []string {
	return append(append(configuredKeys(rt.cfg), rt.router.ConsumerKeys()...), rt.router.MachineKeys()...)
}
