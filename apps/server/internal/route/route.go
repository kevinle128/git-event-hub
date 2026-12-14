// Package route decides which sinks receive an event.
//
// An event belongs to the subscriber whose identity opened the pull request
// or merge request (Event.Author). The author of a check, pipeline or comment
// event comes from the hub's memory of the pull request, so every later event
// follows the owner. Subscribers may also follow GitHub repositories by glob;
// GitLab merge requests go only to their author. No other subscriber ever
// receives an event.
//
// A consumer subscription is a system that registered through the API. It
// receives every event of its providers and kinds, whoever opened the pull
// request, on top of the person routing.
package route

import (
	"strings"

	"git-event-hub/internal/config"
	"git-event-hub/internal/glob"
	"git-event-hub/pkg/prevents"
)

// Reasons for a drop. They are metric labels, so the set stays small.
const (
	ReasonKind          = "kind_out_of_scope"
	ReasonCommentAuthor = "comment_author_out_of_scope"
	ReasonReviewAuthor  = "review_author_out_of_scope"
	ReasonNoOwner       = "no_owner"
	ReasonNoSubscriber  = "no_subscriber"
	ReasonFiltered      = "filtered"
)

// Target is one sink that must receive an event.
type Target struct {
	Subscriber string
	Sink       string
}

// Key is the queue name of the target.
func (t Target) Key() string { return config.Key(t.Subscriber, t.Sink) }

// Router is built from one configuration and is safe for concurrent use.
type Router struct {
	consumers      []consumer
	kinds          map[prevents.Kind]bool
	commentAuthors glob.Set
	reviewAuthors  glob.Set
	owners         map[prevents.Provider]map[string]int // login (lower case) -> index in subs
	subs           []subscriber
}

// Consumer is a subscription that a system made through the API. A consumer
// with no kinds or no providers receives nothing; the API refuses to store
// one, because an empty list reads as "all" elsewhere.
type Consumer struct {
	Name      string
	Kinds     []string
	Providers []string
}

type consumer struct {
	name      string
	kinds     map[prevents.Kind]bool
	providers map[prevents.Provider]bool
}

func (c consumer) match(e prevents.Event) bool {
	return c.providers[e.Provider] && c.kinds[e.Kind]
}

type subscriber struct {
	id            string
	filter        matcher
	subscriptions []subscription
	sinks         []sinkRoute
}

type subscription struct {
	repos glob.Set
	kinds map[prevents.Kind]bool
}

type sinkRoute struct {
	name   string
	filter matcher
}

// New compiles the routing of a configuration and the consumer subscriptions.
// Disabled subscribers and sinks are left out.
func New(c *config.Config, consumers ...Consumer) (*Router, error) {
	ca, err := glob.CompileSet(c.Defaults.CommentAuthors)
	if err != nil {
		return nil, err
	}
	ra, err := glob.CompileSet(c.Defaults.ReviewAuthors)
	if err != nil {
		return nil, err
	}
	r := &Router{
		kinds:          kindSet(c.Defaults.Kinds),
		commentAuthors: ca,
		reviewAuthors:  ra,
		owners:         map[prevents.Provider]map[string]int{},
	}
	for _, p := range prevents.Providers {
		r.owners[p] = map[string]int{}
	}
	for _, sc := range consumers {
		cs := consumer{name: sc.Name, kinds: kindSet(sc.Kinds), providers: map[prevents.Provider]bool{}}
		for _, p := range sc.Providers {
			cs.providers[prevents.Provider(p)] = true
		}
		r.consumers = append(r.consumers, cs)
	}
	for _, sc := range c.Subscribers {
		if !sc.On() {
			continue
		}
		f, err := newMatcher(sc.Filter)
		if err != nil {
			return nil, err
		}
		s := subscriber{id: sc.ID, filter: f}
		for _, sub := range sc.Subscriptions {
			repos, err := glob.CompileSet(sub.Repos)
			if err != nil {
				return nil, err
			}
			s.subscriptions = append(s.subscriptions, subscription{repos: repos, kinds: kindSet(sub.Kinds)})
		}
		for _, k := range sc.Sinks {
			if !k.On() {
				continue
			}
			kf, err := newMatcher(k.Filter)
			if err != nil {
				return nil, err
			}
			s.sinks = append(s.sinks, sinkRoute{name: k.Name, filter: kf})
		}
		idx := len(r.subs)
		r.subs = append(r.subs, s)
		for _, p := range prevents.Providers {
			for _, login := range sc.Identities.For(p) {
				r.owners[p][strings.ToLower(login)] = idx
			}
		}
	}
	return r, nil
}

// Route returns the sinks that must receive e, or none and the reason.
func (r *Router) Route(e prevents.Event) ([]Target, string) {
	if r.kinds != nil && !r.kinds[e.Kind] {
		return nil, ReasonKind
	}
	// A comment counts only when a bot account wrote it. Otherwise any
	// person could post a fake review block on a public repository. A review
	// block needs a review account, because other bots can quote user text.
	// A comment with no author never counts.
	switch e.Kind {
	case prevents.KindComment:
		if c := e.Commenter(); c == "" || !r.commentAuthors.Any(c) {
			return nil, ReasonCommentAuthor
		}
	case prevents.KindReviewFinished:
		c := e.Commenter()
		if c == "" || !r.reviewAuthors.Any(c) {
			return nil, ReasonReviewAuthor
		}
		if !r.commentAuthors.Any(c) {
			return nil, ReasonCommentAuthor
		}
	}
	picked := map[int]bool{}
	if e.Author != nil && *e.Author != "" {
		if idx, ok := r.owners[e.Provider][strings.ToLower(*e.Author)]; ok {
			picked[idx] = true
		}
	}
	if e.Provider == prevents.GitHub {
		for i, s := range r.subs {
			for _, sub := range s.subscriptions {
				if sub.repos.Any(e.Repo) && (sub.kinds == nil || sub.kinds[e.Kind]) {
					picked[i] = true
				}
			}
		}
	}
	var out []Target
	// Walk in configuration order so the result is stable.
	for i, s := range r.subs {
		if !picked[i] || !s.filter.match(e) {
			continue
		}
		for _, k := range s.sinks {
			if k.filter.match(e) {
				out = append(out, Target{Subscriber: s.id, Sink: k.name})
			}
		}
	}
	for _, c := range r.consumers {
		if c.match(e) {
			out = append(out, Target{Subscriber: config.ConsumerSubscriber, Sink: c.name})
		}
	}
	if len(out) > 0 {
		return out, ""
	}
	switch {
	case len(picked) > 0:
		return nil, ReasonFiltered
	case e.Author == nil || *e.Author == "":
		return nil, ReasonNoOwner
	}
	return nil, ReasonNoSubscriber
}

// Keys returns the queue names of every enabled sink and consumer.
func (r *Router) Keys() []string {
	var out []string
	for _, s := range r.subs {
		for _, k := range s.sinks {
			out = append(out, config.Key(s.id, k.name))
		}
	}
	return append(out, r.ConsumerKeys()...)
}

// ConsumerKeys returns the queue name of every consumer subscription.
func (r *Router) ConsumerKeys() []string {
	out := make([]string, 0, len(r.consumers))
	for _, c := range r.consumers {
		out = append(out, config.ConsumerKey(c.name))
	}
	return out
}

type matcher struct {
	providers        map[prevents.Provider]bool
	include, exclude glob.Set
	kinds            map[prevents.Kind]bool
}

func newMatcher(f config.Filter) (matcher, error) {
	inc, err := glob.CompileSet(f.Repos.Include)
	if err != nil {
		return matcher{}, err
	}
	exc, err := glob.CompileSet(f.Repos.Exclude)
	if err != nil {
		return matcher{}, err
	}
	m := matcher{include: inc, exclude: exc, kinds: kindSet(f.Kinds)}
	if len(f.Providers) > 0 {
		m.providers = map[prevents.Provider]bool{}
		for _, p := range f.Providers {
			m.providers[prevents.Provider(p)] = true
		}
	}
	return m, nil
}

func (m matcher) match(e prevents.Event) bool {
	if m.providers != nil && !m.providers[e.Provider] {
		return false
	}
	if m.kinds != nil && !m.kinds[e.Kind] {
		return false
	}
	if len(m.include) > 0 && !m.include.Any(e.Repo) {
		return false
	}
	return !m.exclude.Any(e.Repo)
}

func kindSet(kinds []string) map[prevents.Kind]bool {
	if len(kinds) == 0 {
		return nil
	}
	m := make(map[prevents.Kind]bool, len(kinds))
	for _, k := range kinds {
		m[prevents.Kind(k)] = true
	}
	return m
}
