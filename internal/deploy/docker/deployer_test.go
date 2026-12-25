package docker

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kasidit-wansudon/nexusops/internal/deploy/strategy"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/docker/dockertest"
)

func target(name, image string) *strategy.DeployTarget {
	return &strategy.DeployTarget{
		Name: name, Image: image, Replicas: 2, Port: 8080,
		Env:         map[string]string{"MODE": "test"},
		HealthCheck: strategy.HealthCheck{Path: "/health", Interval: 100 * time.Millisecond, Retries: 5},
	}
}

func TestRolloutOnDocker(t *testing.T) {
	daemon := dockertest.New(t)
	d := NewDeployer(daemon.Client(), "")
	var routed []strategy.Backend
	infra := d.Infra(func(_ context.Context, b []strategy.Backend) error { routed = b; return nil })
	ctx := context.Background()

	v1 := target("web-1", "app:1")
	first, err := strategy.NewRollingUpdate(1).Execute(ctx, infra, nil, v1)
	require.NoError(t, err)
	assert.Equal(t, []string{"app:1", "app:1"}, daemon.Containers())
	assert.Equal(t, []string{"MODE=test"}, daemon.Env("app:1"))
	require.Len(t, routed, 2)
	assert.Contains(t, routed[0].Address, "127.0.0.1:")

	second, err := strategy.NewRollingUpdate(1).Execute(ctx, infra, &strategy.Running{Target: v1, Replicas: first}, target("web-2", "app:2"))
	require.NoError(t, err)
	assert.Equal(t, []string{"app:2", "app:2"}, daemon.Containers())

	// A version that answers 500 must not replace the running one.
	kept, err := strategy.NewRollingUpdate(1).Execute(ctx, infra, &strategy.Running{Target: target("web-2", "app:2"), Replicas: second}, target("web-3", "broken:3"))
	require.ErrorContains(t, err, "answered with status 500")
	assert.Equal(t, second, kept)
	assert.Equal(t, []string{"app:2", "app:2"}, daemon.Containers())

	for _, r := range kept {
		require.NoError(t, d.Stop(ctx, r))
		require.NoError(t, d.Stop(ctx, r), "stopping twice is fine")
	}
	assert.Empty(t, daemon.Containers())
}

func TestImageThatDoesNotExist(t *testing.T) {
	daemon := dockertest.New(t)
	_, err := NewDeployer(daemon.Client(), "").Infra(nil).Start(context.Background(), target("web", "missing:1"), 0)
	require.ErrorContains(t, err, "pull access denied")
	containers, _, _ := daemon.Leftovers()
	assert.Zero(t, containers)
}

// Somebody else may own the name "nexusops" in a public registry. An image that a
// pipeline has built here must never be looked up there.
func TestImageOfAPipelineIsNeverPulled(t *testing.T) {
	daemon := dockertest.New(t)
	infra := NewDeployer(daemon.Client(), "").Infra(nil)
	_, err := infra.Start(context.Background(), target("web", "nexusops/web:abc"), 0)
	require.ErrorContains(t, err, "not on this Docker host")

	daemon.AddImage("nexusops/web:abc")
	_, err = infra.Start(context.Background(), target("web", "nexusops/web:abc"), 0)
	require.NoError(t, err)
	assert.Empty(t, daemon.Pulled)
}

func TestAddressInANetwork(t *testing.T) {
	daemon := dockertest.New(t)
	r, err := NewDeployer(daemon.Client(), "nexusops").Infra(nil).Start(context.Background(), target("web", "app:1"), 0)
	require.NoError(t, err)
	assert.Equal(t, "web-1:8080", r.Address)
	_, _, networks := daemon.Leftovers()
	assert.Equal(t, 1, networks)
}

func TestWaitHealthyNoticesACrash(t *testing.T) {
	daemon := dockertest.New(t)
	d := NewDeployer(daemon.Client(), "")
	tgt := target("web", "app:1")
	tgt.HealthCheck.Interval = 10 * time.Second
	r, err := d.Infra(nil).Start(context.Background(), tgt, 0)
	require.NoError(t, err)
	daemon.Crash("app:1")
	started := time.Now()
	assert.ErrorContains(t, d.WaitHealthy(context.Background(), tgt, r), "ended with exit code 1")
	assert.Less(t, time.Since(started), 3*time.Second)
}

func TestProbeWithoutPath(t *testing.T) {
	daemon := dockertest.New(t)
	d := NewDeployer(daemon.Client(), "")
	r, err := d.Infra(nil).Start(context.Background(), target("web", "broken:1"), 0)
	require.NoError(t, err)
	assert.NoError(t, d.Probe(context.Background(), strategy.HealthCheck{}, r), "the port is open")
	assert.Error(t, d.Probe(context.Background(), strategy.HealthCheck{Path: "/"}, r))
}
