// Package strategy holds the ways to replace a running version of a service
// with a new one. A strategy decides the order of the steps; an Infra carries
// them out.
package strategy

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// HealthCheck defines how to verify a deployment target is healthy. Without a
// path a replica is healthy as soon as its port accepts connections.
type HealthCheck struct {
	Path     string
	Interval time.Duration
	Timeout  time.Duration
	Retries  int
}

// DeployTarget is one version of a service.
type DeployTarget struct {
	Name        string // unique per deployment, prefix of the replica names
	Image       string
	Replicas    int
	Port        int
	Env         map[string]string
	NanoCPUs    int64
	MemoryBytes int64
	Labels      map[string]string
	HealthCheck HealthCheck
}

// Replica is one running instance of a target.
type Replica struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"` // host:port under which the proxy reaches it
}

// Backend is a replica with its share of the traffic.
type Backend struct {
	Address string `json:"address"`
	Weight  int    `json:"weight"`
}

// Running is the version that serves traffic before a rollout.
type Running struct {
	Target   *DeployTarget
	Replicas []Replica
}

// Infra carries out the steps of a rollout.
type Infra interface {
	// Start starts one replica. When it fails nothing may be left behind.
	Start(ctx context.Context, target *DeployTarget, index int) (Replica, error)
	// Stop removes a replica. Removing one that is gone is not an error. Several
	// replicas are stopped at the same time.
	Stop(ctx context.Context, replica Replica) error
	// WaitHealthy returns nil once the replica is healthy, or an error when it
	// does not become healthy in the time its health check allows.
	WaitHealthy(ctx context.Context, target *DeployTarget, replica Replica) error
	// Route sends the traffic of the service to these backends and no others.
	Route(ctx context.Context, backends []Backend) error
}

// ErrOnlyNewServes is part of the error of a rollout that failed half way when the
// previous version could not be started again either. The replicas returned with
// it are those of the new version that are healthy: without them nothing would
// serve any more.
var ErrOnlyNewServes = errors.New("the previous version could not be started again, the healthy replicas of the new one go on")

// Strategy is the contract every deployment strategy must satisfy.
type Strategy interface {
	// Execute replaces current, which is nil on a first deployment, by target
	// and returns the new replicas. When it fails, the replicas it started are
	// gone and the returned replicas are those of current. The one exception is
	// ErrOnlyNewServes.
	Execute(ctx context.Context, infra Infra, current *Running, target *DeployTarget) ([]Replica, error)

	// Name returns a human-readable identifier for this strategy.
	Name() string
}

// New returns the strategy with the given name; an empty name means rolling.
func New(name string) (Strategy, error) {
	switch name {
	case "", "rolling":
		return NewRollingUpdate(1), nil
	case "blue-green":
		return NewBlueGreen(), nil
	case "canary":
		return NewCanary(10), nil
	}
	return nil, fmt.Errorf("unknown strategy %q (rolling, blue-green, canary)", name)
}

func check(target *DeployTarget) error {
	if target == nil {
		return errors.New("target must not be nil")
	}
	if target.Replicas <= 0 {
		target.Replicas = 1
	}
	return nil
}

func evenly(sets ...[]Replica) []Backend {
	backends := []Backend{}
	for _, set := range sets {
		for _, r := range set {
			backends = append(backends, Backend{Address: r.Address, Weight: 1})
		}
	}
	return backends
}

// startHealthy starts the replicas from..to-1 and waits until all of them are
// healthy. When one fails, all of them are removed.
func startHealthy(ctx context.Context, infra Infra, target *DeployTarget, from, to int) ([]Replica, error) {
	var started []Replica
	for i := from; i < to; i++ {
		r, err := infra.Start(ctx, target, i)
		if err != nil {
			_ = StopAll(ctx, infra, started)
			return nil, fmt.Errorf("start replica %d: %w", i+1, err)
		}
		started = append(started, r)
	}
	for i, r := range started {
		if err := infra.WaitHealthy(ctx, target, r); err != nil {
			_ = StopAll(ctx, infra, started)
			return nil, fmt.Errorf("replica %d is not healthy: %w", from+i+1, err)
		}
	}
	return started, nil
}

// stopTimeout is how long one replica may take to stop and to be removed.
var stopTimeout = time.Minute

// Stopper removes replicas, see Infra.
type Stopper interface {
	Stop(ctx context.Context, replica Replica) error
}

// StopAll removes replicas, all at the same time because each of them may take a
// while to end. It goes on when ctx has been cancelled, because it is used to
// clean up. The error names the replicas that are still there.
func StopAll(ctx context.Context, infra Stopper, replicas []Replica) error {
	errs := make([]error, len(replicas))
	var wg sync.WaitGroup
	for i, r := range replicas {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
			defer cancel()
			if err := infra.Stop(ctx, r); err != nil {
				errs[i] = fmt.Errorf("replica %s could not be removed: %w", r.Name, err)
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func pause(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// ---------------------------------------------------------------------------
// RollingUpdate
// ---------------------------------------------------------------------------

// RollingUpdate replaces replicas one batch at a time. New replicas get traffic
// before the old ones of the same batch are removed.
type RollingUpdate struct {
	BatchSize int
}

// NewRollingUpdate creates a RollingUpdate strategy that replaces batchSize
// containers at a time.  If batchSize <= 0 it defaults to 1.
func NewRollingUpdate(batchSize int) *RollingUpdate {
	if batchSize <= 0 {
		batchSize = 1
	}
	return &RollingUpdate{BatchSize: batchSize}
}

// Name returns "rolling".
func (r *RollingUpdate) Name() string { return "rolling" }

// Execute performs a rolling update from current to target.
func (r *RollingUpdate) Execute(ctx context.Context, infra Infra, current *Running, target *DeployTarget) ([]Replica, error) {
	if err := check(target); err != nil {
		return nil, err
	}
	var before, old, fresh []Replica
	if current != nil {
		before = current.Replicas
		old = append(old, before...)
	}

	for len(fresh) < target.Replicas {
		if err := ctx.Err(); err != nil {
			return r.restore(ctx, infra, current, old, fresh, fmt.Errorf("rolling update cancelled: %w", err))
		}
		batch := min(r.BatchSize, target.Replicas-len(fresh))
		started, err := startHealthy(ctx, infra, target, len(fresh), len(fresh)+batch)
		if err != nil {
			return r.restore(ctx, infra, current, old, fresh, err)
		}
		fresh = append(fresh, started...)

		// The last batch takes all remaining old replicas with it.
		leaving := min(batch, len(old))
		if len(fresh) == target.Replicas {
			leaving = len(old)
		}
		if err := infra.Route(ctx, evenly(old[leaving:], fresh)); err != nil {
			return r.restore(ctx, infra, current, old, fresh, fmt.Errorf("switch traffic: %w", err))
		}
		_ = StopAll(ctx, infra, old[:leaving])
		old = old[leaving:]
	}
	return fresh, nil
}

// restore brings the previous version back to its full size after a failure.
func (r *RollingUpdate) restore(ctx context.Context, infra Infra, current *Running, old, fresh []Replica, cause error) ([]Replica, error) {
	if current == nil {
		_ = StopAll(ctx, infra, fresh)
		return nil, cause
	}
	ctx = context.WithoutCancel(ctx)
	kept := append([]Replica{}, old...)
	for i := 0; len(kept) < len(current.Replicas) && i < len(current.Replicas); i++ {
		if containsName(kept, current.Replicas[i]) {
			continue
		}
		replica, err := infra.Start(ctx, current.Target, i)
		if err != nil {
			cause = errors.Join(cause, fmt.Errorf("the previous version could not be restored completely: %w", err))
			break
		}
		kept = append(kept, replica)
	}
	if len(kept) == 0 && len(fresh) > 0 {
		return fresh, errors.Join(cause, ErrOnlyNewServes)
	}
	if len(fresh) > 0 {
		if err := infra.Route(ctx, evenly(kept)); err != nil {
			cause = errors.Join(cause, fmt.Errorf("switch traffic back: %w", err))
		}
	}
	_ = StopAll(ctx, infra, fresh)
	return kept, cause
}

func containsName(replicas []Replica, r Replica) bool {
	for _, k := range replicas {
		if k.Name == r.Name {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// BlueGreen
// ---------------------------------------------------------------------------

// BlueGreen starts the new version alongside the old one, switches all traffic
// at once, then removes the old version.
type BlueGreen struct {
	SwapDelay time.Duration // time for open connections before the old version is removed
}

// NewBlueGreen creates a BlueGreen strategy with sensible defaults.
func NewBlueGreen() *BlueGreen {
	return &BlueGreen{SwapDelay: 5 * time.Second}
}

// Name returns "blue-green".
func (bg *BlueGreen) Name() string { return "blue-green" }

// Execute performs a blue-green deployment.
func (bg *BlueGreen) Execute(ctx context.Context, infra Infra, current *Running, target *DeployTarget) ([]Replica, error) {
	if err := check(target); err != nil {
		return nil, err
	}
	var old []Replica
	if current != nil {
		old = current.Replicas
	}
	fresh, err := startHealthy(ctx, infra, target, 0, target.Replicas)
	if err != nil {
		return old, err
	}
	if err := infra.Route(ctx, evenly(fresh)); err != nil {
		if len(old) > 0 {
			_ = infra.Route(context.WithoutCancel(ctx), evenly(old))
		}
		_ = StopAll(ctx, infra, fresh)
		return old, fmt.Errorf("switch traffic: %w", err)
	}
	if len(old) > 0 {
		_ = pause(ctx, bg.SwapDelay)
		_ = StopAll(ctx, infra, old)
	}
	return fresh, nil
}

// ---------------------------------------------------------------------------
// Canary
// ---------------------------------------------------------------------------

// Canary sends a growing share of the traffic to the new version and checks its
// health before every increase.
type Canary struct {
	Weight    int           // share of the first step in percent (1-100)
	Increment int           // added at every step
	Interval  time.Duration // time spent at every step
}

// NewCanary creates a Canary strategy starting at initialWeight percent of
// traffic.  If initialWeight is out of range it is clamped.
func NewCanary(initialWeight int) *Canary {
	return &Canary{
		Weight:    max(1, min(100, initialWeight)),
		Increment: 30,
		Interval:  30 * time.Second,
	}
}

// Name returns "canary".
func (c *Canary) Name() string { return "canary" }

// Execute gradually shifts traffic to the target version. A first deployment
// has nothing to compare with and gets all traffic at once.
func (c *Canary) Execute(ctx context.Context, infra Infra, current *Running, target *DeployTarget) ([]Replica, error) {
	if err := check(target); err != nil {
		return nil, err
	}
	if current == nil || len(current.Replicas) == 0 {
		fresh, err := startHealthy(ctx, infra, target, 0, target.Replicas)
		if err != nil {
			return nil, err
		}
		if err := infra.Route(ctx, evenly(fresh)); err != nil {
			_ = StopAll(ctx, infra, fresh)
			return nil, fmt.Errorf("switch traffic: %w", err)
		}
		return fresh, nil
	}

	old := current.Replicas
	var fresh []Replica
	abort := func(err error) ([]Replica, error) {
		if routeErr := infra.Route(context.WithoutCancel(ctx), evenly(old)); routeErr != nil {
			err = errors.Join(err, fmt.Errorf("switch traffic back: %w", routeErr))
		}
		_ = StopAll(ctx, infra, fresh)
		return old, err
	}

	for weight := c.Weight; ; weight = min(100, weight+max(1, c.Increment)) {
		if needed := computeCanaryReplicas(target.Replicas, weight); needed > len(fresh) {
			more, err := startHealthy(ctx, infra, target, len(fresh), needed)
			if err != nil {
				return abort(err)
			}
			fresh = append(fresh, more...)
		}
		if err := infra.Route(ctx, split(old, fresh, weight)); err != nil {
			return abort(fmt.Errorf("set traffic to %d%%: %w", weight, err))
		}
		if weight == 100 {
			break
		}
		if err := pause(ctx, c.Interval); err != nil {
			return abort(fmt.Errorf("canary cancelled at %d%%: %w", weight, err))
		}
		for i, r := range fresh {
			if err := infra.WaitHealthy(ctx, target, r); err != nil {
				return abort(fmt.Errorf("canary replica %d is not healthy at %d%%: %w", i+1, weight, err))
			}
		}
	}
	_ = StopAll(ctx, infra, old)
	return fresh, nil
}

// split gives the new replicas together weight percent of the traffic,
// whatever the number of replicas on both sides is.
func split(old, fresh []Replica, weight int) []Backend {
	var backends []Backend
	if weight < 100 {
		for _, r := range old {
			backends = append(backends, Backend{Address: r.Address, Weight: (100 - weight) * len(fresh)})
		}
	}
	for _, r := range fresh {
		w := weight * len(old)
		if weight == 100 {
			w = 1
		}
		backends = append(backends, Backend{Address: r.Address, Weight: w})
	}
	return backends
}

func computeCanaryReplicas(total, weightPct int) int {
	return max(1, max(1, total)*weightPct/100)
}
