package strategy

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeInfra keeps replicas in memory and writes down every step.
type fakeInfra struct {
	mu        sync.Mutex
	live      map[string]string // name -> image
	log       []string
	routes    [][]Backend
	unhealthy func(target *DeployTarget, r Replica) bool
	onRoute   func(n int) error
	onStart   func(name string) error
	stopTakes time.Duration
}

func newFake() *fakeInfra { return &fakeInfra{live: map[string]string{}} }

func (f *fakeInfra) Start(_ context.Context, t *DeployTarget, i int) (Replica, error) {
	name := fmt.Sprintf("%s-%d", t.Name, i+1)
	if f.onStart != nil {
		if err := f.onStart(name); err != nil {
			return Replica{}, err
		}
	}
	if _, exists := f.live[name]; exists {
		return Replica{}, fmt.Errorf("%s exists", name)
	}
	f.live[name] = t.Image
	f.log = append(f.log, "start "+name)
	return Replica{ID: name, Name: name, Address: name + ":80"}, nil
}

func (f *fakeInfra) Stop(ctx context.Context, r Replica) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(f.stopTakes):
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.live, r.Name)
	f.log = append(f.log, "stop "+r.Name)
	return nil
}

func (f *fakeInfra) WaitHealthy(_ context.Context, t *DeployTarget, r Replica) error {
	if f.unhealthy != nil && f.unhealthy(t, r) {
		return errors.New("status 500")
	}
	return nil
}

func (f *fakeInfra) Route(_ context.Context, b []Backend) error {
	for _, backend := range b {
		name := strings.TrimSuffix(backend.Address, ":80")
		if _, ok := f.live[name]; !ok {
			return fmt.Errorf("traffic sent to %s, which does not run", name)
		}
	}
	f.routes = append(f.routes, b)
	f.log = append(f.log, "route "+share(b))
	if f.onRoute != nil {
		return f.onRoute(len(f.routes))
	}
	return nil
}

// steps returns the log. Replicas are stopped together, in any order; here they
// are sorted.
func (f *fakeInfra) steps() []string {
	for from := 0; from < len(f.log); from++ {
		to := from
		for to < len(f.log) && strings.HasPrefix(f.log[to], "stop ") {
			to++
		}
		sort.Strings(f.log[from:to])
	}
	return f.log
}

// share writes the traffic share of the new version ("v2") in percent.
func share(b []Backend) string {
	total, fresh := 0, 0
	for _, x := range b {
		total += x.Weight
		if strings.HasPrefix(x.Address, "v2") {
			fresh += x.Weight
		}
	}
	return fmt.Sprintf("%d%%", fresh*100/total)
}

func deployed(t *testing.T, f *fakeInfra, replicas int) *Running {
	target := &DeployTarget{Name: "v1", Image: "app:1", Replicas: replicas}
	got, err := NewBlueGreen().Execute(context.Background(), f, nil, target)
	require.NoError(t, err)
	require.Len(t, got, replicas)
	f.log, f.routes = nil, nil
	return &Running{Target: target, Replicas: got}
}

func names(replicas []Replica) []string {
	var out []string
	for _, r := range replicas {
		out = append(out, r.Name)
	}
	return out
}

func quick(name string) Strategy {
	s, _ := New(name)
	switch s := s.(type) {
	case *BlueGreen:
		s.SwapDelay = 0
	case *Canary:
		s.Interval = 0
	}
	return s
}

func TestRollingReplacesOneByOne(t *testing.T) {
	f := newFake()
	current := deployed(t, f, 2)
	got, err := quick("rolling").Execute(context.Background(), f, current, &DeployTarget{Name: "v2", Image: "app:2", Replicas: 2})
	require.NoError(t, err)
	assert.Equal(t, []string{"v2-1", "v2-2"}, names(got))
	assert.Equal(t, []string{
		"start v2-1", "route 50%", "stop v1-1",
		"start v2-2", "route 100%", "stop v1-2",
	}, f.steps())
}

func TestRollingFromManyToOne(t *testing.T) {
	f := newFake()
	current := deployed(t, f, 3)
	_, err := quick("rolling").Execute(context.Background(), f, current, &DeployTarget{Name: "v2", Image: "app:2", Replicas: 1})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"v2-1": "app:2"}, f.live)
}

func TestBlueGreenSwitchesAtOnce(t *testing.T) {
	f := newFake()
	current := deployed(t, f, 2)
	_, err := quick("blue-green").Execute(context.Background(), f, current, &DeployTarget{Name: "v2", Image: "app:2", Replicas: 2})
	require.NoError(t, err)
	assert.Equal(t, []string{"start v2-1", "start v2-2", "route 100%", "stop v1-1", "stop v1-2"}, f.steps())
}

func TestCanaryRaisesTheShare(t *testing.T) {
	f := newFake()
	current := deployed(t, f, 3)
	_, err := quick("canary").Execute(context.Background(), f, current, &DeployTarget{Name: "v2", Image: "app:2", Replicas: 2})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"start v2-1", "route 10%", "route 40%", "route 70%", "start v2-2", "route 100%",
		"stop v1-1", "stop v1-2", "stop v1-3",
	}, f.steps())
}

// Whatever the strategy, a version that does not become healthy must leave the
// old version running in full, with all of the traffic.
func TestUnhealthyVersionChangesNothing(t *testing.T) {
	for _, name := range []string{"rolling", "blue-green", "canary"} {
		for _, failing := range []string{"v2-1", "v2-2"} {
			t.Run(name+" "+failing, func(t *testing.T) {
				f := newFake()
				current := deployed(t, f, 2)
				f.unhealthy = func(_ *DeployTarget, r Replica) bool { return r.Name == failing }
				kept, err := quick(name).Execute(context.Background(), f, current, &DeployTarget{Name: "v2", Image: "app:2", Replicas: 2})
				require.Error(t, err)
				assert.ElementsMatch(t, []string{"v1-1", "v1-2"}, names(kept))
				assert.Equal(t, map[string]string{"v1-1": "app:1", "v1-2": "app:1"}, f.live)
				if len(f.routes) > 0 {
					last := f.routes[len(f.routes)-1]
					assert.Len(t, last, 2)
					assert.Equal(t, "0%", share(last))
				}
			})
		}
	}
}

func TestRoutingErrorRestoresTheOldVersion(t *testing.T) {
	for _, name := range []string{"rolling", "blue-green", "canary"} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			current := deployed(t, f, 2)
			f.onRoute = func(n int) error {
				if n == 1 {
					return errors.New("proxy is down")
				}
				return nil
			}
			kept, err := quick(name).Execute(context.Background(), f, current, &DeployTarget{Name: "v2", Image: "app:2", Replicas: 2})
			require.ErrorContains(t, err, "proxy is down")
			assert.Len(t, kept, 2)
			assert.Equal(t, map[string]string{"v1-1": "app:1", "v1-2": "app:1"}, f.live)
		})
	}
}

func TestCancelledRollout(t *testing.T) {
	for _, name := range []string{"rolling", "canary"} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			current := deployed(t, f, 2)
			ctx, cancel := context.WithCancel(context.Background())
			f.onRoute = func(n int) error { cancel(); return nil }
			_, err := quick(name).Execute(ctx, f, current, &DeployTarget{Name: "v2", Image: "app:2", Replicas: 2})
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, map[string]string{"v1-1": "app:1", "v1-2": "app:1"}, f.live)
		})
	}
}

func TestFirstDeploymentThatFailsLeavesNothing(t *testing.T) {
	for _, name := range []string{"rolling", "blue-green", "canary"} {
		f := newFake()
		f.unhealthy = func(*DeployTarget, Replica) bool { return true }
		kept, err := quick(name).Execute(context.Background(), f, nil, &DeployTarget{Name: "v2", Replicas: 2})
		assert.Error(t, err)
		assert.Empty(t, kept)
		assert.Empty(t, f.live)
	}
}

// Programs that ignore SIGTERM take their full ten seconds, each of them.
func TestEveryOldReplicaIsRemoved(t *testing.T) {
	defer func(d time.Duration) { stopTimeout = d }(stopTimeout)
	stopTimeout = 300 * time.Millisecond
	for _, name := range []string{"rolling", "blue-green", "canary"} {
		f := newFake()
		current := deployed(t, f, 9)
		f.stopTakes = 60 * time.Millisecond
		_, err := quick(name).Execute(context.Background(), f, current, &DeployTarget{Name: "v2", Image: "app:2", Replicas: 1})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"v2-1": "app:2"}, f.live, name)
	}
}

func TestStopAllNamesWhatIsLeft(t *testing.T) {
	defer func(d time.Duration) { stopTimeout = d }(stopTimeout)
	stopTimeout = 10 * time.Millisecond
	f := newFake()
	current := deployed(t, f, 2)
	f.stopTakes = time.Minute
	err := StopAll(context.Background(), f, current.Replicas)
	assert.ErrorContains(t, err, "replica v1-1 could not be removed")
	assert.ErrorContains(t, err, "replica v1-2 could not be removed")
}

func TestNothingCanBeStartedAnyMore(t *testing.T) {
	f := newFake()
	current := deployed(t, f, 1)
	f.onStart = func(name string) error {
		if name != "v2-1" {
			return errors.New("no space left on device")
		}
		return nil
	}
	kept, err := quick("rolling").Execute(context.Background(), f, current, &DeployTarget{Name: "v2", Image: "app:2", Replicas: 2})
	require.ErrorIs(t, err, ErrOnlyNewServes)
	assert.Equal(t, []string{"v2-1"}, names(kept))
	assert.Equal(t, map[string]string{"v2-1": "app:2"}, f.live)
	assert.Equal(t, "route 100%", f.steps()[1], "the traffic stays where it is")
}

func TestNewAndDefaults(t *testing.T) {
	_, err := New("big-bang")
	assert.Error(t, err)
	for _, name := range []string{"rolling", "blue-green", "canary"} {
		s, err := New(name)
		require.NoError(t, err)
		assert.Equal(t, name, s.Name())
		_, err = s.Execute(context.Background(), newFake(), nil, nil)
		assert.ErrorContains(t, err, "target must not be nil")
	}
	assert.Equal(t, 1, NewRollingUpdate(0).BatchSize)
	assert.Equal(t, 1, NewCanary(-5).Weight)
	assert.Equal(t, 100, NewCanary(150).Weight)
	assert.Equal(t, 1, computeCanaryReplicas(0, 50))
	assert.Equal(t, 5, computeCanaryReplicas(10, 50))
}
