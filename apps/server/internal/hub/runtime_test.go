package hub

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git-event-hub/internal/config"
	"git-event-hub/internal/metrics"
	"git-event-hub/internal/route"
	_ "git-event-hub/internal/sink/omb"
	_ "git-event-hub/internal/sink/webhook"
	_ "git-event-hub/internal/source/githubapp"
	_ "git-event-hub/internal/source/gitlab"
	"git-event-hub/internal/store"
	"git-event-hub/internal/store/storetest"
)

func TestConfiguredKeysIncludeDisabledSinks(t *testing.T) {
	cfg, err := config.Parse([]byte(`
sources:
  - {name: github, secretEnv: T_GH}
subscribers:
  - id: kevin
    identities: {github: [kevinle128]}
    sinks:
      - {name: omb, type: webhook, url: "http://omb.test/hook"}
      - {name: paused, type: webhook, url: "http://omb.test/other", enabled: false}
  - id: lan
    enabled: false
    identities: {github: [lan]}
    sinks:
      - {name: hermes, type: webhook, url: "http://hermes.test/hook"}
`))
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"kevin/omb", "kevin/paused", "lan/hermes"}, configuredKeys(cfg))
}

func TestCheckRefusesAnOMBSinkWithoutItsProviderFilter(t *testing.T) {
	cfg, err := config.Parse([]byte(`
sources:
  - {name: github, secretEnv: T_GH}
subscribers:
  - id: kevin
    identities: {github: [kevinle128]}
    sinks:
      - {name: omb-github, type: omb, connector: github-event, url: "https://omb.test/events/github-event", secretEnv: T_OMB}
`))
	require.NoError(t, err)
	getenv := func(string) string { return "set" }
	err = Check(getenv)(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "filter.providers: [github]")
}

func TestCheckAcceptsTheExampleConfig(t *testing.T) {
	cfg, err := config.Load("../../config/example.yaml")
	require.NoError(t, err)
	require.NoError(t, Check(func(string) string { return "ci" })(cfg))
}

func TestPruneKeysIncludeConsumerQueues(t *testing.T) {
	cfg, err := config.Parse([]byte(`
sources:
  - {name: github, secretEnv: T_GH}
subscribers:
  - id: kevin
    identities: {github: [kevinle128]}
    sinks:
      - {name: omb, type: webhook, url: "http://omb.test/hook"}
`))
	require.NoError(t, err)
	rt, err := buildRuntime(cfg, func(string) string { return "set" }, []route.Consumer{
		{Name: "plane:a", Providers: []string{"gitlab"}, Kinds: []string{"opened"}},
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"kevin/omb", "consumer/plane:a"}, pruneKeys(rt))
}

func TestStoredConsumersRunAfterARestart(t *testing.T) {
	db := storetest.New(t)
	_, err := db.Store().UpsertConsumer(context.Background(), store.Consumer{
		Name: "plane:a", URL: "http://plane.test/hook", Secret: "s",
		Kinds: []string{"opened"}, Providers: []string{"gitlab"},
	})
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
sources:
  - {name: gitlab, secretEnv: T_GL}
subscribers:
  - id: kevin
    identities: {gitlab: [kevin.le]}
    sinks:
      - {name: omb, type: webhook, url: "http://omb.test/hook"}
`), 0o600))
	cs, err := config.NewStore(path, nil, zap.NewNop())
	require.NoError(t, err)
	h, err := New(db.Reopen(), cs, metrics.New(), zap.NewNop(), func(string) string { return "set" })
	require.NoError(t, err)
	require.NoError(t, h.Start())
	defer h.Stop()

	var keys []string
	for _, st := range h.Statuses(context.Background()) {
		keys = append(keys, st.Key)
	}
	assert.ElementsMatch(t, []string{"kevin/omb", "consumer/plane:a"}, keys)
}

func TestProductionConfigAcceptsGitLabProjectsOfTheTrackerGroup(t *testing.T) {
	cfg, err := config.Load("../../../../deploy/k8s/config/config.yaml")
	require.NoError(t, err)
	rt, err := buildRuntime(cfg, func(string) string { return "set" }, nil)
	require.NoError(t, err)
	scope := rt.scopes["gitlab"]
	assert.True(t, scope.Any("vtc/nt/game-mobile-studio"))
	assert.True(t, scope.Any("vtc/nt/sub/group/project"), "a project in a subgroup is in scope")
	assert.False(t, scope.Any("vtc/other/project"))
	assert.False(t, scope.Any("vtc/ntx/project"))
}
