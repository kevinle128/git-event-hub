package route

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"git-event-hub/pkg/prevents"
)

func TestAMachineReceivesEveryEventExceptComments(t *testing.T) {
	r := routerWithConsumers(t, Consumer{Name: "plane:a", Providers: []string{"gitlab"}, Kinds: []string{"opened"}})
	r.AddMachines("m1")
	tests := []struct {
		name   string
		e      prevents.Event
		want   []string
		reason string
	}{
		{"an author who is no subscriber", ev(prevents.GitHub, "vtc/nt/game", "stranger", prevents.KindMerged, prevents.MergedData{}), []string{"machine/m1"}, ""},
		{"an event without an author", ev(prevents.GitLab, "vtc/nt/game", "", prevents.KindMerged, prevents.MergedData{}), []string{"machine/m1"}, ""},
		{"after the subscribers and the consumers", ev(prevents.GitLab, "vtc/nt/game", "kevin.le", prevents.KindOpened, prevents.OpenedData{}), []string{"kevin/omb", "consumer/plane:a", "machine/m1"}, ""},
		{"a comment", ev(prevents.GitLab, "vtc/nt/game", "stranger", prevents.KindComment, prevents.CommentData{}), nil, ReasonNoSubscriber},
		{"the global kind scope still applies", ev(prevents.GitLab, "vtc/nt/game", "stranger", prevents.KindPushed, prevents.PushedData{}), nil, ReasonKind},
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
