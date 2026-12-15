package httpapi_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"git-event-hub/internal/sink"
	"git-event-hub/internal/testutil"
	"git-event-hub/pkg/prevents"
)

const consumerName = "plane:vtc.example.ts.net:studio"

func subscription(url string) map[string]any {
	return map[string]any{
		"url": url, "secret": "consumer-secret",
		"kinds": []string{"opened", "pushed", "merged"}, "providers": []string{"gitlab"},
	}
}

func subPath(name string) string { return "/api/subscriptions/" + name }

func TestSubscriptionRoutesNeedTheAdminToken(t *testing.T) {
	h := newHub(t, scopedGitLab)
	body := subscription("http://plane.test/hook")
	for _, tt := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPut, subPath(consumerName), body},
		{http.MethodGet, subPath(consumerName), nil},
		{http.MethodDelete, subPath(consumerName), nil},
		{http.MethodGet, "/api/admin/check", nil},
	} {
		name := tt.method + " " + tt.path
		status, _ := h.call(tt.method, tt.path, "", tt.body)
		assert.Equal(t, http.StatusUnauthorized, status, name+" without a token")
		status, _ = h.call(tt.method, tt.path, "wrong", tt.body)
		assert.Equal(t, http.StatusUnauthorized, status, name+" with a wrong token")
		status, _ = h.call(tt.method, tt.path, apiToken, tt.body)
		assert.Equal(t, http.StatusForbidden, status, name+" with the read token")
	}
	status, _ := h.call(http.MethodGet, "/api/admin/check", adminToken, nil)
	assert.Equal(t, http.StatusOK, status)
}

func TestAdminTokenDoesNotOpenTheReadEndpoints(t *testing.T) {
	h := newHub(t, scopedGitLab)
	status, _ := h.call(http.MethodGet, "/api/events", adminToken, nil)
	assert.Equal(t, http.StatusUnauthorized, status)
	status, _ = h.call(http.MethodGet, "/api/events", apiToken, nil)
	assert.Equal(t, http.StatusOK, status)
}

func TestAdminRoutesFailClosedWhenTheAdminTokenIsEmpty(t *testing.T) {
	h := newHub(t, scopedGitLab)
	h.env.unset("HUB_ADMIN_TOKEN")
	for _, token := range []string{"", adminToken, apiToken, "Bearer "} {
		status, _ := h.call(http.MethodPut, subPath(consumerName), token, subscription("http://plane.test/hook"))
		assert.Equal(t, http.StatusServiceUnavailable, status, "token %q", token)
	}
	status, _ := h.call(http.MethodGet, "/api/admin/check", "", nil)
	assert.Equal(t, http.StatusServiceUnavailable, status)
	status, _ = h.call(http.MethodGet, "/api/events", apiToken, nil)
	assert.Equal(t, http.StatusOK, status, "the read endpoints keep working")
}

func TestSubscriptionValidation(t *testing.T) {
	h := newHub(t, scopedGitLab)
	with := func(k string, v any) map[string]any {
		m := subscription("http://plane.test/hook")
		m[k] = v
		return m
	}
	tests := []struct {
		name string
		path string
		body any
	}{
		{"relative url", subPath(consumerName), with("url", "/hook")},
		{"non-http url", subPath(consumerName), with("url", "ftp://plane.test/hook")},
		{"empty url", subPath(consumerName), with("url", "")},
		{"empty secret", subPath(consumerName), with("secret", "")},
		{"unknown kind", subPath(consumerName), with("kinds", []string{"opened", "exploded"})},
		{"empty kinds", subPath(consumerName), with("kinds", []string{})},
		{"missing kinds", subPath(consumerName), with("kinds", nil)},
		{"unknown provider", subPath(consumerName), with("providers", []string{"bitbucket"})},
		{"empty providers", subPath(consumerName), with("providers", []string{})},
		{"not json", subPath(consumerName), "{"},
		{"id with a space", subPath("bad%20id"), subscription("http://plane.test/hook")},
		{"id with a bracket", subPath("bad%5Bid"), subscription("http://plane.test/hook")},
		{"id over 128 characters", subPath(strings.Repeat("a", 129)), subscription("http://plane.test/hook")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, out := h.call(http.MethodPut, tt.path, adminToken, tt.body)
			assert.Equal(t, http.StatusBadRequest, status, out)
		})
	}
	status, _ := h.call(http.MethodGet, subPath("bad%20id"), adminToken, nil)
	assert.Equal(t, http.StatusBadRequest, status)
	status, _ = h.call(http.MethodPut, subPath(strings.Repeat("a", 128)), adminToken, subscription("http://plane.test/hook"))
	assert.Equal(t, http.StatusOK, status, "128 characters is the longest id")
}

func TestSubscriptionRoundTripHidesTheSecret(t *testing.T) {
	h := newHub(t, scopedGitLab)
	status, out := h.call(http.MethodPut, subPath(consumerName), adminToken, subscription("http://plane.test/hook"))
	require.Equal(t, http.StatusOK, status, out)
	var created struct {
		ID       int64    `json:"id"`
		Consumer string   `json:"consumer"`
		URL      string   `json:"url"`
		Kinds    []string `json:"kinds"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &created))
	assert.NotZero(t, created.ID)
	assert.Equal(t, consumerName, created.Consumer)
	assert.NotContains(t, out, "consumer-secret")

	status, out = h.call(http.MethodGet, subPath(consumerName), adminToken, nil)
	require.Equal(t, http.StatusOK, status)
	assert.NotContains(t, out, "consumer-secret")
	assert.NotContains(t, out, "secret")
	var got struct {
		ID        int64    `json:"id"`
		URL       string   `json:"url"`
		Kinds     []string `json:"kinds"`
		Providers []string `json:"providers"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, created.ID, got.ID)
	assert.Equal(t, "http://plane.test/hook", got.URL)
	assert.Equal(t, []string{"opened", "pushed", "merged"}, got.Kinds)
	assert.Equal(t, []string{"gitlab"}, got.Providers)

	// A second save is an update of the same subscription.
	again := subscription("http://plane.test/other")
	again["kinds"] = []string{"closed"}
	status, out = h.call(http.MethodPut, subPath(consumerName), adminToken, again)
	require.Equal(t, http.StatusOK, status, out)
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, created.ID, got.ID)
	assert.Equal(t, "http://plane.test/other", got.URL)
	assert.Equal(t, []string{"closed"}, got.Kinds)

	status, _ = h.call(http.MethodDelete, subPath(consumerName), adminToken, nil)
	assert.Equal(t, http.StatusNoContent, status)
	status, _ = h.call(http.MethodGet, subPath(consumerName), adminToken, nil)
	assert.Equal(t, http.StatusNotFound, status)
	status, _ = h.call(http.MethodDelete, subPath(consumerName), adminToken, nil)
	assert.Equal(t, http.StatusNoContent, status, "deleting a missing subscription is not an error")
}

// receiver is a consumer endpoint that records each request.
type receiver struct {
	mu     sync.Mutex
	bodies [][]byte
	sigs   []string
}

func (r *receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.bodies = append(r.bodies, body)
	r.sigs = append(r.sigs, req.Header.Get("X-Signature-256"))
	r.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (r *receiver) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.bodies)
}

func (r *receiver) kinds() []prevents.Kind {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []prevents.Kind
	for _, b := range r.bodies {
		var e prevents.Event
		_ = json.Unmarshal(b, &e)
		out = append(out, e.Kind)
	}
	return out
}

// scopedGitLab is a hub whose only person is kevin.le, so a merge request of
// anybody else reaches nobody unless a consumer follows it.
var scopedGitLab = strings.Replace(scopedConfig, "%REPOS%", `"vtc/**"`, 1)

func TestConsumerGetsASignedEventForAnUnknownAuthor(t *testing.T) {
	h := newHub(t, scopedGitLab)
	rcv := &receiver{}
	srv := httptest.NewServer(rcv)
	defer srv.Close()
	status, out := h.call(http.MethodPut, subPath(consumerName), adminToken, subscription(srv.URL))
	require.Equal(t, http.StatusOK, status, out)

	res := send(h, "gitlab/merge_request.open-by-other-author.json")
	require.Equal(t, http.StatusAccepted, res.Status)
	assert.Equal(t, 1, res.Accepted, "the author is no member, the consumer still gets the event")
	require.Eventually(t, func() bool { return rcv.count() == 1 }, 5*time.Second, 10*time.Millisecond)

	rcv.mu.Lock()
	defer rcv.mu.Unlock()
	assert.Equal(t, "sha256="+sink.HMACHex([]byte("consumer-secret"), rcv.bodies[0]), rcv.sigs[0])
	var e prevents.Event
	require.NoError(t, json.Unmarshal(rcv.bodies[0], &e))
	assert.Equal(t, prevents.KindOpened, e.Kind)
	assert.Equal(t, prevents.GitLab, e.Provider)
}

func TestChangingASubscriptionNeedsNoRestart(t *testing.T) {
	h := newHub(t, scopedGitLab)
	rcv := &receiver{}
	srv := httptest.NewServer(rcv)
	defer srv.Close()
	// The same merge request of an unknown author, sent again with a new
	// delivery id each time.
	body := testutil.Fixture(t, "gitlab/merge_request.open-by-other-author.json")
	opened := func(delivery string) int { return h.gitlab(delivery, body).Accepted }

	assert.Equal(t, 0, opened("d1"), "before the subscription exists nobody receives the event")

	in := subscription(srv.URL)
	in["kinds"] = []string{"merged"}
	status, out := h.call(http.MethodPut, subPath(consumerName), adminToken, in)
	require.Equal(t, http.StatusOK, status, out)
	assert.Equal(t, 0, opened("d2"), "opened is not a chosen kind")

	in["kinds"] = []string{"opened", "merged"}
	status, out = h.call(http.MethodPut, subPath(consumerName), adminToken, in)
	require.Equal(t, http.StatusOK, status, out)
	assert.Equal(t, 1, opened("d3"))
	require.Eventually(t, func() bool { return rcv.count() == 1 }, 5*time.Second, 10*time.Millisecond)

	status, _ = h.call(http.MethodDelete, subPath(consumerName), adminToken, nil)
	require.Equal(t, http.StatusNoContent, status)
	assert.Equal(t, 0, opened("d4"), "a deleted subscription gets nothing")
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, []prevents.Kind{prevents.KindOpened}, rcv.kinds())
}

func TestConsumerDoesNotReceiveOtherProviders(t *testing.T) {
	h := newHub(t, teamConfig)
	rcv := &receiver{}
	srv := httptest.NewServer(rcv)
	defer srv.Close()
	status, out := h.call(http.MethodPut, subPath(consumerName), adminToken, subscription(srv.URL))
	require.Equal(t, http.StatusOK, status, out)

	// A GitHub event of kevin goes to kevin's sinks only; the consumer chose gitlab.
	require.Equal(t, http.StatusAccepted, send(h, "github/pull_request.opened.json").Status)
	// The consumer chose no comment kind, so a comment goes to kevin's sinks
	// only, whoever wrote it.
	send(h, "gitlab/note.mr-human.json")
	time.Sleep(100 * time.Millisecond)
	assert.Zero(t, rcv.count())
}
