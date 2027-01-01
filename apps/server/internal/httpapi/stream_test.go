package httpapi_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"git-event-hub/internal/hub"
	"git-event-hub/internal/route"
	"git-event-hub/internal/sink/sinktest"
	"git-event-hub/internal/store"
	"git-event-hub/internal/store/storetest"
	"git-event-hub/internal/testutil"

	_ "git-event-hub/internal/sink/omb"
)

const (
	laptop  = "0b8f6a3e-6c1d-4f6e-9d0a-2f7c9f1e5a11"
	desktop = "7c2d9e40-1a5b-4c8f-b3e2-9a1d6f4c8b22"
)

// streamYAML has no subscriber that matches the fixtures, so only a machine
// receives their events.
func streamYAML(timeout, sources string) string {
	return `
sources:
` + sources + `
api: {tokenEnv: T_API}
defaults:
  delivery: {timeout: ` + timeout + `, maxAttempts: 2, backoff: {initial: 1h, max: 1h}}
subscribers:
  - id: nobody
    identities: {github: [nobody]}
    sinks:
      - {name: idle, type: test}
`
}

const allSources = `  - {name: github, secretEnv: T_GH}
  - {name: gitlab, secretEnv: T_GL}`

type streamFrame struct {
	Type     string `json:"type"`
	Projects []struct {
		Provider string   `json:"provider"`
		Repos    []string `json:"repos"`
	} `json:"projects"`
	Event struct {
		ID   string         `json:"id"`
		Kind string         `json:"kind"`
		Data map[string]any `json:"data"`
	} `json:"event"`
}

// testMachine is the client side of one stream connection. It reads all the
// time, so it answers pings.
type testMachine struct {
	t      *testing.T
	ws     *websocket.Conn
	frames chan streamFrame
	// end is the read error that closed frames.
	end   error
	ready streamFrame
}

func (h *testHub) dial() *websocket.Conn {
	h.t.Helper()
	ws, _, err := websocket.Dial(context.Background(), h.srv.URL+"/api/stream", nil)
	require.NoError(h.t, err)
	h.t.Cleanup(func() { _ = ws.CloseNow() })
	return ws
}

func write(t *testing.T, ws *websocket.Conn, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	require.NoError(t, ws.Write(context.Background(), websocket.MessageText, data))
}

func hello(key, machineID string) map[string]any {
	return map[string]any{"type": "hello", "v": 1, "key": key, "machineId": machineID, "name": "host"}
}

// listen starts the reader of an open socket.
func listen(t *testing.T, ws *websocket.Conn) *testMachine {
	m := &testMachine{t: t, ws: ws, frames: make(chan streamFrame, 100)}
	go func() {
		defer close(m.frames)
		for {
			_, data, err := ws.Read(context.Background())
			if err != nil {
				m.end = err
				return
			}
			var f streamFrame
			if err := json.Unmarshal(data, &f); err != nil {
				m.end = err
				return
			}
			m.frames <- f
		}
	}()
	return m
}

// connect says hello with the admin key and waits for ready.
func (h *testHub) connect(machineID string) *testMachine {
	h.t.Helper()
	ws := h.dial()
	write(h.t, ws, hello(adminToken, machineID))
	m := listen(h.t, ws)
	m.ready = m.next()
	require.Equal(h.t, "ready", m.ready.Type)
	return m
}

func (m *testMachine) next() streamFrame {
	m.t.Helper()
	select {
	case f, ok := <-m.frames:
		if !ok {
			require.FailNow(m.t, "the hub closed the socket", "%v", m.end)
		}
		return f
	case <-time.After(5 * time.Second):
		require.FailNow(m.t, "no frame")
		return streamFrame{}
	}
}

// event returns the next event frame.
func (m *testMachine) event() streamFrame {
	m.t.Helper()
	f := m.next()
	require.Equal(m.t, "event", f.Type)
	return f
}

func (m *testMachine) ack(id string) {
	m.t.Helper()
	write(m.t, m.ws, map[string]any{"type": "ack", "id": id})
}

func (m *testMachine) quiet() {
	m.t.Helper()
	select {
	case f, ok := <-m.frames:
		if ok {
			assert.Fail(m.t, "unexpected frame", "%s %s", f.Type, f.Event.ID)
		} else {
			assert.Fail(m.t, "the hub closed the socket", "%v", m.end)
		}
	case <-time.After(300 * time.Millisecond):
	}
}

// closeCode waits for the hub to close the socket. No frame may come before.
func (m *testMachine) closeCode() websocket.StatusCode {
	m.t.Helper()
	select {
	case f, ok := <-m.frames:
		require.False(m.t, ok, "unexpected frame %s %s", f.Type, f.Event.ID)
		return websocket.CloseStatus(m.end)
	case <-time.After(15 * time.Second):
		require.FailNow(m.t, "the hub did not close the socket")
		return 0
	}
}

func (m *testMachine) leave() {
	m.t.Helper()
	_ = m.ws.Close(websocket.StatusNormalClosure, "")
}

// rewrite replaces the configuration file in one step. A plain write can be
// read half done, and then one edit reloads twice.
func (h *testHub) rewrite(content string) {
	h.t.Helper()
	require.NoError(h.t, os.WriteFile(h.path+".new", []byte(content), 0o600))
	require.NoError(h.t, os.Rename(h.path+".new", h.path))
}

// deliver sends a GitHub fixture as one delivery and returns the id of its first
// event.
func (h *testHub) deliver(event, delivery, name string) string {
	h.t.Helper()
	res := h.github(event, delivery, testutil.Fixture(h.t, name))
	require.Equal(h.t, http.StatusAccepted, res.Status)
	return "github:" + delivery + ":0"
}

func (h *testHub) opened(delivery string) string {
	h.t.Helper()
	return h.deliver("pull_request", delivery, "github/pull_request.opened.json")
}

type target struct {
	State    string `json:"state"`
	Attempts int    `json:"attempts"`
}

// machineRows returns the state of the event in the queue of each machine.
func (h *testHub) machineRows(eventID string) map[string]target {
	h.t.Helper()
	var page struct {
		Items []struct {
			Event   struct{ ID string }
			Targets []struct {
				Subscriber, Sink string
				target
			}
		}
	}
	require.Equal(h.t, http.StatusOK, h.get("/api/events?limit=200", apiToken, &page))
	out := map[string]target{}
	for _, it := range page.Items {
		for _, tg := range it.Targets {
			if it.Event.ID == eventID && tg.Subscriber == "machine" {
				out[tg.Sink] = tg.target
			}
		}
	}
	return out
}

func (h *testHub) waitRow(eventID, machineID, state string, attempts int) {
	h.t.Helper()
	require.EventuallyWithT(h.t, func(c *assert.CollectT) {
		assert.Equal(c, target{State: state, Attempts: attempts}, h.machineRows(eventID)[machineID])
	}, 5*time.Second, 10*time.Millisecond)
}

// shiftedStore is a store whose clock a test can move, to make old data.
func shiftedStore(t *testing.T) (*store.Store, *atomic.Int64) {
	st := storetest.New(t).Store()
	shift := &atomic.Int64{}
	st.SetClock(func() time.Time { return time.Now().Add(time.Duration(shift.Load())) })
	return st, shift
}

const day = 24 * time.Hour

func machines(t *testing.T, st *store.Store) []store.Machine {
	t.Helper()
	all, err := st.LoadMachines(context.Background())
	require.NoError(t, err)
	return all
}

func TestStreamRefusesAConnectionThatDoesNotProveTheAdminKey(t *testing.T) {
	st := storetest.New(t).Store()
	h := newHubOn(t, streamYAML("10s", allSources), st, zap.NewNop(), func(h *hub.Hub) {
		h.SetStreamTiming(500*time.Millisecond, time.Minute)
	})
	h.connect(laptop).leave()
	id := h.opened("d1")

	refused := func(name string, first any, want websocket.StatusCode) {
		t.Run(name, func(t *testing.T) {
			ws := h.dial()
			switch v := first.(type) {
			case nil:
			case string:
				require.NoError(t, ws.Write(context.Background(), websocket.MessageText, []byte(v)))
			default:
				write(t, ws, v)
			}
			assert.Equal(t, want, listen(t, ws).closeCode())
		})
	}
	refused("wrong key", hello("nope", laptop), 4401)
	refused("no key", hello("", laptop), 4401)
	refused("the read token", hello(apiToken, laptop), 4401)
	refused("no hello in time", nil, websocket.StatusPolicyViolation)
	refused("not JSON", "hello", websocket.StatusProtocolError)
	refused("another first frame", map[string]any{"type": "ack", "id": id}, websocket.StatusProtocolError)
	other := hello(adminToken, laptop)
	other["v"] = 2
	refused("another version", other, websocket.StatusProtocolError)
	refused("a machine id that is not a UUID", hello(adminToken, "laptop/omb"), websocket.StatusProtocolError)

	h.env.unset("HUB_ADMIN_TOKEN")
	refused("no admin key configured, empty key", hello("", laptop), 4401)
	refused("no admin key configured, old key", hello(adminToken, laptop), 4401)
	assert.Len(t, machines(t, st), 1, "a refused connection makes no queue")
	assert.Equal(t, target{State: "pending"}, h.machineRows(id)[laptop])
}

func TestStreamReadyListsTheProjectsAndAReloadSendsThemAgain(t *testing.T) {
	sources := `  - {name: github, secretEnv: T_GH, repos: ["kevinle128/*"]}
  - {name: gitlab, secretEnv: T_GL}
  - {name: old, type: gitlab, secretEnv: T_GL, enabled: false, repos: ["old/**"]}`
	h := newHub(t, streamYAML("10s", sources))
	m := h.connect(laptop)
	list := func(f streamFrame) []string {
		var out []string
		for _, p := range f.Projects {
			out = append(out, p.Provider+" "+strings.Join(p.Repos, ","))
		}
		return out
	}
	assert.Equal(t, []string{"github kevinle128/*", "gitlab **"}, list(m.ready))

	h.rewrite(streamYAML("10s", `  - {name: github, secretEnv: T_GH, repos: ["kevinle128/*", "vtc/**"]}`))
	f := m.next()
	assert.Equal(t, "projects", f.Type)
	assert.Equal(t, []string{"github kevinle128/*,vtc/**"}, list(f))

	id := h.opened("d1")
	assert.Equal(t, id, m.event().Event.ID, "the socket survives the reload")
}

func TestStreamKeepsOnlyWhatArrivesAfterTheFirstConnection(t *testing.T) {
	h := newHub(t, streamYAML("10s", allSources))
	before := h.opened("d1")
	m := h.connect(laptop)
	m.quiet()
	assert.Empty(t, h.machineRows(before))

	after := h.opened("d2")
	assert.Equal(t, after, m.event().Event.ID)
}

func TestStreamStartsTheQueueOfANewMachineEmpty(t *testing.T) {
	st := storetest.New(t).Store()
	h := newHubOn(t, streamYAML("10s", allSources), st, zap.NewNop(), nil)
	// Rows under the key of a machine that the hub does not know, as an
	// earlier queue can leave them, for example after a rollback.
	_, err := st.Accept(context.Background(), store.Acceptance{Source: "github", DeliveryID: "left", Queue: []store.Queued{{
		Event:   sinktest.Event("left-over"),
		Targets: []route.Target{{Subscriber: "machine", Sink: laptop}, {Subscriber: "machine", Sink: desktop}},
	}}})
	require.NoError(t, err)

	m := h.connect(laptop)
	m.quiet()
	assert.Equal(t, map[string]target{desktop: {State: "pending"}}, h.machineRows("left-over"))
	id := h.opened("d1")
	assert.Equal(t, id, m.event().Event.ID)
}

func TestStreamSendsTheOfflineEventsInOrderAndUsesNoAttempt(t *testing.T) {
	h := newHub(t, streamYAML("10s", allSources))
	h.connect(laptop).leave()
	first, second := h.opened("d1"), h.opened("d2")
	// Longer than one dispatcher poll: an offline machine must not use attempts.
	time.Sleep(1200 * time.Millisecond)
	for _, id := range []string{first, second} {
		assert.Equal(t, target{State: "pending"}, h.machineRows(id)[laptop])
	}

	m := h.connect(laptop)
	assert.Equal(t, first, m.event().Event.ID)
	assert.Equal(t, second, m.event().Event.ID)
	m.ack(first)
	m.ack(second)
	h.waitRow(first, laptop, "done", 1)
	h.waitRow(second, laptop, "done", 1)
	m.quiet()
}

func TestStreamSendsAnEventAgainWhenTheMachineLeftBeforeTheAck(t *testing.T) {
	h := newHub(t, streamYAML("10s", allSources))
	m := h.connect(laptop)
	id := h.opened("d1")
	assert.Equal(t, id, m.event().Event.ID)
	m.leave()

	m = h.connect(laptop)
	assert.Equal(t, id, m.event().Event.ID)
	assert.Equal(t, target{State: "pending"}, h.machineRows(id)[laptop])
	m.ack(id)
	h.waitRow(id, laptop, "done", 1)
}

func TestStreamGivesEachMachineItsOwnQueue(t *testing.T) {
	h := newHub(t, streamYAML("10s", allSources))
	a, b := h.connect(laptop), h.connect(desktop)
	id := h.opened("d1")
	assert.Equal(t, id, a.event().Event.ID)
	assert.Equal(t, id, b.event().Event.ID)
	a.ack(id)
	h.waitRow(id, laptop, "done", 1)
	assert.Equal(t, target{State: "pending"}, h.machineRows(id)[desktop])
	b.ack(id)

	b.leave()
	next := h.opened("d2")
	assert.Equal(t, next, a.event().Event.ID, "an offline machine does not delay the other")
	a.ack(next)
	h.waitRow(next, laptop, "done", 1)
	assert.Equal(t, target{State: "pending"}, h.machineRows(next)[desktop])
}

func TestStreamDoesNotSendAnEventOlderThanTheRetentionTime(t *testing.T) {
	st, shift := shiftedStore(t)
	h := newHubOn(t, streamYAML("10s", allSources), st, zap.NewNop(), nil)
	h.connect(laptop).leave()
	shift.Store(int64(-8 * day))
	old := h.opened("d1")
	shift.Store(int64(-6 * day))
	young := h.opened("d2")
	shift.Store(0)
	h.waitRow(old, laptop, "expired", 0)

	m := h.connect(laptop)
	assert.Equal(t, young, m.event().Event.ID)
	m.ack(young)
	m.quiet()
}

func TestStreamRemovesAMachineNotSeenForTheRetentionTime(t *testing.T) {
	st, shift := shiftedStore(t)
	h := newHubOn(t, streamYAML("10s", allSources), st, zap.NewNop(), nil)
	shift.Store(int64(-8 * day))
	m := h.connect(laptop)
	connected := machines(t, st)[0].LastSeenAt
	// The hub marks the machine as seen again when the socket ends.
	shift.Store(int64(-8*day - time.Hour))
	m.leave()
	require.Eventually(t, func() bool { return machines(t, st)[0].LastSeenAt.Before(connected) }, 5*time.Second, 10*time.Millisecond)
	shift.Store(0)
	queued := h.opened("d1")
	assert.Equal(t, target{State: "pending"}, h.machineRows(queued)[laptop])

	require.NoError(t, h.hub.Prune(context.Background()))
	assert.Empty(t, machines(t, st))
	assert.Empty(t, h.machineRows(queued), "the queue goes with the machine")
	assert.Empty(t, h.machineRows(h.opened("d2")), "a removed machine gets no new rows")

	m = h.connect(laptop)
	m.quiet()
	id := h.opened("d3")
	assert.Equal(t, id, m.event().Event.ID)
}

func TestStreamKeepsAMachineThatStaysConnectedLongerThanTheRetentionTime(t *testing.T) {
	st, shift := shiftedStore(t)
	h := newHubOn(t, streamYAML("10s", allSources), st, zap.NewNop(), nil)
	shift.Store(int64(-10 * day))
	m := h.connect(laptop)
	shift.Store(0)
	require.NoError(t, h.hub.Prune(context.Background()))
	require.Len(t, machines(t, st), 1)
	assert.WithinDuration(t, time.Now(), machines(t, st)[0].LastSeenAt, time.Minute)
	id := h.opened("d1")
	assert.Equal(t, id, m.event().Event.ID)

	// A restart prunes before the machine can connect again.
	h.hub.Stop()
	assert.Equal(t, websocket.StatusGoingAway, m.closeCode())
	h = newHubOn(t, streamYAML("10s", allSources), st, zap.NewNop(), nil)
	require.NoError(t, h.hub.Prune(context.Background()))
	require.Len(t, machines(t, st), 1)
	// Events that arrive before the machine is back are kept too.
	later := h.opened("d2")
	m = h.connect(laptop)
	assert.Equal(t, id, m.event().Event.ID)
	assert.Equal(t, later, m.event().Event.ID)
}

func TestStreamKeepsTheQueueOfAnOfflineMachineThroughAPrune(t *testing.T) {
	st, shift := shiftedStore(t)
	// Rows of a sink that the hub does not know go after eventsDays.
	h := newHubOn(t, streamYAML("10s", allSources)+"retention: {eventsDays: 1}\n", st, zap.NewNop(), nil)
	h.connect(laptop).leave()
	shift.Store(int64(-2 * day))
	id := h.opened("d1")
	shift.Store(0)
	require.NoError(t, h.hub.Prune(context.Background()))

	m := h.connect(laptop)
	assert.Equal(t, id, m.event().Event.ID)
}

func TestStreamLeavesCommentsOutAndKeepsTheCommenterOfAReview(t *testing.T) {
	h := newHub(t, streamYAML("10s", allSources))
	m := h.connect(laptop)
	comment := h.deliver("issue_comment", "d1", "github/issue_comment.human.json")
	review := h.deliver("issue_comment", "d2", "github/issue_comment.ocr-summary-edited.json")

	f := m.event()
	assert.Equal(t, review, f.Event.ID)
	assert.Equal(t, "review.finished", f.Event.Kind)
	assert.Equal(t, "kevinle128-ocr[bot]", f.Event.Data["commenter"])
	assert.Empty(t, h.machineRows(comment))
}

// markerStatus returns the fixture with another status in its review block.
func markerStatus(t *testing.T, name, status string) []byte {
	t.Helper()
	re := regexp.MustCompile(`<!-- ocr-serve:v2 ([A-Za-z0-9+/=]+) -->`)
	body := testutil.Fixture(t, name)
	found := re.FindSubmatch(body)
	require.NotNil(t, found)
	raw, err := base64.StdEncoding.DecodeString(string(found[1]))
	require.NoError(t, err)
	var block map[string]any
	require.NoError(t, json.Unmarshal(raw, &block))
	block["status"] = status
	raw, err = json.Marshal(block)
	require.NoError(t, err)
	return re.ReplaceAll(body, []byte("<!-- ocr-serve:v2 "+base64.StdEncoding.EncodeToString(raw)+" -->"))
}

func TestStreamGivesOneReviewWhenARunningRoundFinishes(t *testing.T) {
	h := newHub(t, streamYAML("10s", allSources))
	m := h.connect(laptop)
	res := h.github("issue_comment", "d1", markerStatus(t, "github/issue_comment.ocr-summary.json", "running"))
	require.Equal(t, http.StatusAccepted, res.Status)
	require.Equal(t, 0, res.Accepted)
	m.quiet()

	id := h.deliver("issue_comment", "d2", "github/issue_comment.ocr-summary-edited.json")
	f := m.event()
	assert.Equal(t, id, f.Event.ID)
	assert.Equal(t, "review.finished", f.Event.Kind)
	m.ack(id)
	m.quiet()
}

func TestStreamSendsOnlyListedProjects(t *testing.T) {
	h := newHub(t, streamYAML("10s", `  - {name: github, secretEnv: T_GH, repos: ["kevinle128/*"]}
  - {name: gitlab, secretEnv: T_GL, repos: ["other/**"]}`))
	m := h.connect(laptop)
	require.Equal(t, 0, h.gitlab("g1", testutil.Fixture(t, "gitlab/merge_request.open.json")).Accepted)
	id := h.opened("d1")
	assert.Equal(t, id, m.event().Event.ID, "the author is no subscriber")
	m.ack(id)
	m.quiet()
}

func TestStreamNewerConnectionOfAMachineReplacesTheOlder(t *testing.T) {
	h := newHub(t, streamYAML("10s", allSources))
	older := h.connect(laptop)
	newer := h.connect(laptop)
	assert.Equal(t, websocket.StatusCode(4409), older.closeCode())
	// The end of the older socket must not detach the newer one.
	time.Sleep(200 * time.Millisecond)
	id := h.opened("d1")
	assert.Equal(t, id, newer.event().Event.ID)
	newer.ack(id)
	h.waitRow(id, laptop, "done", 1)
}

func TestStreamClosesAMachineThatDoesNotAckAndCountsNoAttempt(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	// maxAttempts is 2 and the backoff 1h; neither may apply to a machine.
	h := newHubOn(t, streamYAML("200ms", allSources), storetest.New(t).Store(), zap.New(core), nil)
	m := h.connect(laptop)
	id := h.opened("d1")
	for range 4 {
		assert.Equal(t, id, m.event().Event.ID)
		assert.Equal(t, websocket.StatusPolicyViolation, m.closeCode())
		assert.Equal(t, target{State: "pending"}, h.machineRows(id)[laptop])
		m = h.connect(laptop)
	}
	assert.Equal(t, id, m.event().Event.ID)
	m.ack(id)
	h.waitRow(id, laptop, "done", 1)

	warned := logs.FilterField(zap.String("machine", laptop)).All()
	require.NotEmpty(t, warned)
	assert.Equal(t, zapcore.WarnLevel, warned[0].Level)
	assert.Equal(t, id, warned[0].ContextMap()["event"])
	for _, entry := range logs.All() {
		for _, v := range entry.ContextMap() {
			assert.NotContains(t, v, adminToken)
		}
		assert.NotContains(t, entry.Message, adminToken)
	}
}

func TestStreamEventThatIsNeverAckedDoesNotHoldBackTheLaterOnes(t *testing.T) {
	h := newHub(t, streamYAML("200ms", allSources))
	h.connect(laptop).leave()
	stuck, second, third := h.opened("d1"), h.opened("d2"), h.opened("d3")

	m := h.connect(laptop)
	for _, id := range []string{stuck, second, third} {
		assert.Equal(t, id, m.event().Event.ID)
	}
	m.ack(second)
	m.ack(third)
	assert.Equal(t, websocket.StatusPolicyViolation, m.closeCode())
	h.waitRow(second, laptop, "done", 1)
	h.waitRow(third, laptop, "done", 1)

	m = h.connect(laptop)
	assert.Equal(t, stuck, m.event().Event.ID)
	fourth := h.opened("d4")
	assert.Equal(t, websocket.StatusPolicyViolation, m.closeCode())
	m = h.connect(laptop)
	assert.Equal(t, stuck, m.event().Event.ID)
	assert.Equal(t, fourth, m.event().Event.ID)
	m.ack(fourth)
	h.waitRow(fourth, laptop, "done", 1)
	assert.Equal(t, target{State: "pending"}, h.machineRows(stuck)[laptop])
}

func TestStreamReloadDuringADeliveryKeepsTheSocketAndUsesNoAttempt(t *testing.T) {
	h := newHub(t, streamYAML("20s", allSources))
	m := h.connect(laptop)
	id := h.opened("d1")
	assert.Equal(t, id, m.event().Event.ID)

	// Another delivery timeout rebuilds the dispatcher of the machine.
	h.rewrite(streamYAML("21s", allSources))
	var types []string
	for range 2 {
		types = append(types, m.next().Type)
	}
	sort.Strings(types)
	assert.Equal(t, []string{"event", "projects"}, types)
	assert.Equal(t, target{State: "pending"}, h.machineRows(id)[laptop])
	m.ack(id)
	h.waitRow(id, laptop, "done", 1)
}

func TestStreamHubStopDuringADeliveryClosesTheSocketAndUsesNoAttempt(t *testing.T) {
	st := storetest.New(t).Store()
	h := newHubOn(t, streamYAML("20s", allSources), st, zap.NewNop(), nil)
	m := h.connect(laptop)
	id := h.opened("d1")
	assert.Equal(t, id, m.event().Event.ID)

	h.hub.Stop()
	assert.Equal(t, websocket.StatusGoingAway, m.closeCode())
	assert.Equal(t, target{State: "pending"}, h.machineRows(id)[laptop])
}

func TestStreamClosesAMachineThatStopsAnsweringPings(t *testing.T) {
	h := newHubOn(t, streamYAML("10s", allSources), storetest.New(t).Store(), zap.NewNop(), func(h *hub.Hub) {
		h.SetStreamTiming(10*time.Second, 200*time.Millisecond)
	})
	alive := h.connect(desktop)

	// A client that does not read answers no ping.
	ws := h.dial()
	write(t, ws, hello(adminToken, laptop))
	time.Sleep(1500 * time.Millisecond)
	silent := listen(t, ws)
	require.Equal(t, "ready", silent.next().Type)
	assert.Equal(t, websocket.StatusGoingAway, silent.closeCode())

	id := h.opened("d1")
	assert.Equal(t, id, alive.event().Event.ID, "a machine that answers stays connected")
	alive.ack(id)
	assert.Equal(t, target{State: "pending"}, h.machineRows(id)[laptop])
}

// flakyReceiver is a consumer that fails the first two calls for each event, so
// that every event needs retries.
type flakyReceiver struct {
	mu    sync.Mutex
	seen  map[string]int
	srv   *httptest.Server
	reply func(w http.ResponseWriter, id string)
}

func newFlakyReceiver(t *testing.T, id func([]byte) string, reply func(w http.ResponseWriter, id string)) *flakyReceiver {
	r := &flakyReceiver{seen: map[string]int{}, reply: reply}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		eventID := id(body)
		r.mu.Lock()
		r.seen[eventID]++
		n := r.seen[eventID]
		r.mu.Unlock()
		if n <= 2 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		r.reply(w, eventID)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

// otherDeliveries reads the delivery log of every sink that is not a machine,
// and counts the acked entries in it.
func otherDeliveries(t *testing.T, st *store.Store) (rows []string, acked int) {
	t.Helper()
	all, err := st.ListDeliveries(context.Background(), store.DeliveryQuery{Limit: 200})
	require.NoError(t, err)
	for _, d := range all {
		if d.Subscriber == "machine" {
			continue
		}
		if d.Outcome == store.OutcomeAcked {
			acked++
		}
		rows = append(rows, fmt.Sprintf("%s %s %s %d %s", d.Subscriber, d.Sink, d.EventID, d.Attempt, d.Outcome))
	}
	return rows, acked
}

// otherSinks runs the same webhooks against an OMB sink and a consumer
// subscription, with or without a machine that comes and goes, and returns
// what the delivery log says about those two.
func otherSinks(t *testing.T, withMachine bool) []string {
	t.Helper()
	omb := newFlakyReceiver(t, func(body []byte) string {
		var in struct{ Events []struct{ ID string } }
		if json.Unmarshal(body, &in) != nil || len(in.Events) != 1 {
			return ""
		}
		return in.Events[0].ID
	}, func(w http.ResponseWriter, id string) {
		_ = json.NewEncoder(w).Encode(map[string]any{"acked": []string{id}})
	})
	plane := newFlakyReceiver(t, func(body []byte) string {
		var e struct{ ID string }
		_ = json.Unmarshal(body, &e)
		return e.ID
	}, func(w http.ResponseWriter, _ string) {})
	config := func(timeout string) string {
		return `
sources:
  - {name: github, secretEnv: T_GH}
api: {tokenEnv: T_API}
defaults:
  delivery: {batchSize: 1, timeout: ` + timeout + `, backoff: {initial: 20ms, max: 40ms}}
subscribers:
  - id: kevin
    identities: {github: [kevinle128]}
    sinks:
      - {name: omb, type: omb, connector: github-event, url: "` + omb.srv.URL + `", secretEnv: T_API, filter: {providers: [github]}}
`
	}
	st, shift := shiftedStore(t)
	h := newHubOn(t, config("5s"), st, zap.NewNop(), nil)
	status, body := h.call(http.MethodPut, "/api/subscriptions/plane:a", adminToken, map[string]any{
		"url": plane.srv.URL, "secret": "s", "kinds": []string{"opened"}, "providers": []string{"github"},
	})
	require.Equal(t, http.StatusOK, status, body)

	var m *testMachine
	if withMachine {
		m = h.connect(laptop)
	}
	h.opened("d1")
	if withMachine {
		m.event()
		m.leave()
	}
	h.opened("d2")
	// A reload counts a retry for a call that it cancels, as it always did, so
	// both runs reload while the two sinks are idle.
	require.Eventually(t, func() bool { _, acked := otherDeliveries(t, st); return acked == 4 }, 15*time.Second, 20*time.Millisecond)
	// The first reload happens while the machine is connected.
	if withMachine {
		m = h.connect(laptop)
	}
	h.rewrite(config("6s"))
	require.Eventually(t, func() bool { return h.hub.Metrics().Value("hub_config_reloaded_total") > 0 }, 5*time.Second, 10*time.Millisecond)
	h.opened("d3")
	if withMachine {
		m.leave()
		m = h.connect(desktop)
		shift.Store(int64(-8 * day))
		m.leave()
		m = h.connect(laptop)
		shift.Store(0)
		require.NoError(t, h.hub.Prune(context.Background()))
		m.leave()
	}
	h.opened("d4")

	var out []string
	require.Eventually(t, func() bool {
		rows, acked := otherDeliveries(t, st)
		out = rows
		return acked == 8
	}, 15*time.Second, 20*time.Millisecond)
	slices.Sort(out)
	return out
}

func TestStreamDoesNotChangeTheDeliveriesOfTheOtherSinks(t *testing.T) {
	without := otherSinks(t, false)
	require.Len(t, without, 24, "four events, two sinks, two retries and one ack each")
	assert.Equal(t, without, otherSinks(t, true))
}
