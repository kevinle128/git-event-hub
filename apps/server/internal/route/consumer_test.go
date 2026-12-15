package route

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"git-event-hub/internal/config"
	"git-event-hub/pkg/prevents"
)

func routerWithConsumers(t *testing.T, consumers ...Consumer) *Router {
	t.Helper()
	c, err := config.Parse([]byte(team))
	require.NoError(t, err)
	r, err := New(c, consumers...)
	require.NoError(t, err)
	return r
}

func TestConsumerReceivesEveryEventOfItsProvidersAndKinds(t *testing.T) {
	r := routerWithConsumers(t, Consumer{
		Name: "plane:vtc:studio", Providers: []string{"gitlab"}, Kinds: []string{"opened", "merged", "comment"},
	})
	opened := prevents.OpenedData{}
	bot := prevents.CommentData{Commenter: "ocr-review[bot]"}
	tests := []struct {
		name   string
		e      prevents.Event
		want   []string
		reason string
	}{
		{"gitlab MR of an unknown author", ev(prevents.GitLab, "vtc/nt/game", "someone.else", prevents.KindOpened, opened), []string{"consumer/plane:vtc:studio"}, ""},
		{"event without an author", ev(prevents.GitLab, "vtc/nt/game", "", prevents.KindMerged, prevents.MergedData{}), []string{"consumer/plane:vtc:studio"}, ""},
		{"person routing still applies beside the consumer", ev(prevents.GitLab, "vtc/nt/game", "kevin.le", prevents.KindOpened, opened), []string{"kevin/omb", "consumer/plane:vtc:studio"}, ""},
		{"a kind the consumer did not choose", ev(prevents.GitLab, "vtc/nt/game", "someone.else", prevents.KindCIFinished, prevents.CIFinishedData{}), nil, ReasonNoSubscriber},
		{"a provider the consumer did not choose", ev(prevents.GitHub, "vtc/nt/game", "stranger", prevents.KindOpened, opened), nil, ReasonNoSubscriber},
		{"a bot comment is delivered", ev(prevents.GitLab, "vtc/nt/game", "someone.else", prevents.KindComment, bot), []string{"consumer/plane:vtc:studio"}, ""},
		{"a human comment is delivered", ev(prevents.GitLab, "vtc/nt/game", "someone.else", prevents.KindComment, prevents.CommentData{Commenter: "mallory"}), []string{"consumer/plane:vtc:studio"}, ""},
		{"the global kind scope still applies", ev(prevents.GitLab, "vtc/nt/game", "someone.else", prevents.KindPushed, prevents.PushedData{}), nil, ReasonKind},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, reason := r.Route(tt.e)
			assert.Equal(t, tt.reason, reason)
			if tt.want == nil {
				assert.Empty(t, got)
				return
			}
			assert.Equal(t, tt.want, keys(got))
		})
	}
}

func TestConsumerWithEmptyListsReceivesNothing(t *testing.T) {
	r := routerWithConsumers(t,
		Consumer{Name: "no-kinds", Providers: []string{"gitlab"}},
		Consumer{Name: "no-providers", Kinds: []string{"opened"}},
	)
	got, reason := r.Route(ev(prevents.GitLab, "vtc/nt/game", "someone.else", prevents.KindOpened, prevents.OpenedData{}))
	assert.Empty(t, got)
	assert.Equal(t, ReasonNoSubscriber, reason)
}

func TestKeysListConsumerQueues(t *testing.T) {
	r := routerWithConsumers(t, Consumer{Name: "plane:a", Providers: []string{"gitlab"}, Kinds: []string{"opened"}})
	assert.Contains(t, r.Keys(), "consumer/plane:a")
	assert.Equal(t, []string{"consumer/plane:a"}, r.ConsumerKeys())
}
