// Package docker runs services as containers of one Docker host.
package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kasidit-wansudon/nexusops/internal/deploy/strategy"
	pkgdocker "github.com/kasidit-wansudon/nexusops/internal/pkg/docker"
)

// RouteFunc sends the traffic of a service to the given backends.
type RouteFunc func(ctx context.Context, backends []strategy.Backend) error

// Deployer starts and stops replicas.
type Deployer struct {
	client *pkgdocker.DockerClient
	// network is the Docker network that replicas join. When it is empty every
	// replica is published on a free port of 127.0.0.1 instead.
	network string
}

// NewDeployer creates a Deployer. Set network when NexusOps and its proxy run in
// containers themselves: they then reach the replicas by name in that network.
func NewDeployer(client *pkgdocker.DockerClient, network string) *Deployer {
	return &Deployer{client: client, network: network}
}

// Infra returns the building blocks a rollout strategy needs, with route as the
// way to switch traffic.
func (d *Deployer) Infra(route RouteFunc) strategy.Infra {
	return &infra{Deployer: d, route: route}
}

type infra struct {
	*Deployer
	route RouteFunc
	ready map[string]bool // images that have been pulled during this rollout
}

func (i *infra) Route(ctx context.Context, backends []strategy.Backend) error {
	if i.route == nil {
		return nil
	}
	return i.route(ctx, backends)
}

// Start pulls the image if needed and starts one replica.
func (i *infra) Start(ctx context.Context, t *strategy.DeployTarget, index int) (strategy.Replica, error) {
	if !i.ready[t.Image] {
		if err := i.client.EnsureImage(ctx, t.Image); err != nil {
			return strategy.Replica{}, err
		}
		if i.network != "" {
			if err := i.client.EnsureNetwork(ctx, i.network); err != nil {
				return strategy.Replica{}, err
			}
		}
		if i.ready == nil {
			i.ready = map[string]bool{}
		}
		i.ready[t.Image] = true
	}

	name := fmt.Sprintf("%s-%d", t.Name, index+1)
	cfg := pkgdocker.ContainerConfig{
		Image:       t.Image,
		Name:        name,
		Env:         t.Env,
		Labels:      t.Labels,
		NanoCPUs:    t.NanoCPUs,
		MemoryBytes: t.MemoryBytes,
		Restart:     true,
	}
	if i.network != "" {
		cfg.Network = i.network
	} else {
		cfg.PublishPort = t.Port
	}

	id, err := i.client.CreateContainer(ctx, cfg)
	if err != nil {
		return strategy.Replica{}, err
	}
	r := strategy.Replica{ID: id, Name: name}
	if err = i.client.StartContainer(ctx, id); err == nil {
		r.Address, err = i.Address(ctx, r, t.Port)
	}
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = i.client.RemoveContainer(cleanup, id, true)
		return strategy.Replica{}, err
	}
	return r, nil
}

// Stop stops a replica gracefully and removes it.
func (d *Deployer) Stop(ctx context.Context, r strategy.Replica) error {
	if err := d.client.StopContainer(ctx, r.ID, 10*time.Second); err != nil && pkgdocker.IsNotFound(err) {
		return nil
	}
	if err := d.client.RemoveContainer(ctx, r.ID, true); err != nil && !pkgdocker.IsNotFound(err) {
		return err
	}
	return nil
}

// DeploymentLabel is the label that says to which deployment a container belongs.
const DeploymentLabel = "nexusops.deployment"

// Owned is a container that a deployment has started.
type Owned struct {
	strategy.Replica
	Deployment string
}

// Owned lists the containers of all deployments, running or not.
func (d *Deployer) Owned(ctx context.Context) ([]Owned, error) {
	containers, err := d.client.ListContainers(ctx, DeploymentLabel)
	if err != nil {
		return nil, err
	}
	list := make([]Owned, 0, len(containers))
	for _, c := range containers {
		list = append(list, Owned{Replica: strategy.Replica{ID: c.ID, Name: c.Name}, Deployment: c.Labels[DeploymentLabel]})
	}
	return list, nil
}

// Revive starts a replica again whose container has ended, and returns it with its
// present address. A container that somebody has stopped stays that way otherwise,
// even with a restart policy. ended is true when it had to be started; gone when
// the container does not exist or cannot be started, in which case it is removed.
func (d *Deployer) Revive(ctx context.Context, r strategy.Replica, port int) (revived strategy.Replica, ended, gone bool, err error) {
	state, err := d.client.Inspect(ctx, r.ID)
	if err != nil {
		if pkgdocker.IsNotFound(err) {
			return r, false, true, nil
		}
		return r, false, false, err
	}
	if state.Running {
		return r, false, false, nil
	}
	if err = d.client.StartContainer(ctx, r.ID); err == nil {
		r.Address, err = d.Address(ctx, r, port)
	}
	if err != nil {
		return r, true, true, errors.Join(err, d.Stop(ctx, r))
	}
	return r, true, false, nil
}

// Address returns where a running replica can be reached. A published port
// changes when Docker restarts the container.
func (d *Deployer) Address(ctx context.Context, r strategy.Replica, port int) (string, error) {
	if d.network != "" {
		return net.JoinHostPort(r.Name, strconv.Itoa(port)), nil
	}
	state, err := d.client.Inspect(ctx, r.ID)
	if err != nil {
		return "", err
	}
	if !state.Running {
		return "", fmt.Errorf("container %s ended with exit code %d", r.Name, state.ExitCode)
	}
	if state.HostPort == 0 {
		return "", fmt.Errorf("container %s has no published port", r.Name)
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(state.HostPort)), nil
}

// WaitHealthy probes a replica every second until it is healthy. It gives up
// when the container has ended or after interval x retries.
func (d *Deployer) WaitHealthy(ctx context.Context, t *strategy.DeployTarget, r strategy.Replica) error {
	hc := t.HealthCheck
	limit := hc.Interval * time.Duration(hc.Retries)
	if limit <= 0 {
		limit = time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	step := min(time.Second, limit/5)
	for {
		err := d.Probe(ctx, hc, r)
		if err == nil {
			return nil
		}
		if state, inspectErr := d.client.Inspect(ctx, r.ID); inspectErr == nil && !state.Running {
			return fmt.Errorf("the container ended with exit code %d", state.ExitCode)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("gave up after %s: %w", limit, err)
		case <-time.After(step):
		}
	}
}

// Probe checks the health of a replica once.
func (d *Deployer) Probe(ctx context.Context, hc strategy.HealthCheck, r strategy.Replica) error {
	timeout := hc.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if hc.Path == "" {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", r.Address)
		if err != nil {
			return err
		}
		return conn.Close()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+r.Address+"/"+strings.TrimPrefix(hc.Path, "/"), nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%s answered with status %d", hc.Path, resp.StatusCode)
	}
	return nil
}

// Usage returns the CPU use (1.0 = one core) and memory use in bytes.
func (d *Deployer) Usage(ctx context.Context, r strategy.Replica) (cpu, memory float64, err error) {
	return d.client.Usage(ctx, r.ID)
}

// FollowLogs copies the output of a replica until it ends or ctx is done. Every
// line starts with its time.
func (d *Deployer) FollowLogs(ctx context.Context, r strategy.Replica, since time.Time, stdout, stderr io.Writer) error {
	return d.client.FollowLogs(ctx, r.ID, pkgdocker.LogOptions{Since: since, Timestamps: true}, stdout, stderr)
}
