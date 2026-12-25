package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
	"github.com/docker/docker/pkg/archive"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/docker/go-connections/nat"
)

// DockerClient wraps the Docker SDK client with higher-level operations
// needed by the NexusOps platform.
type DockerClient struct {
	cli client.APIClient
}

// ContainerConfig holds the parameters for creating a new container.
type ContainerConfig struct {
	Image   string            `json:"image"`
	Name    string            `json:"name"`
	Env     map[string]string `json:"env"`
	Ports   map[string]string `json:"ports"` // container_port -> host_port
	Volumes map[string]string `json:"volumes"`
	Cmd     []string          `json:"cmd"`
	WorkDir string            `json:"work_dir"`
	Labels  map[string]string `json:"labels"`

	Entrypoint []string `json:"entrypoint"`
	// VolumeMounts maps named volumes to paths inside the container.
	VolumeMounts map[string]string `json:"volume_mounts"`
	// Network is the network the container joins; Aliases are its extra names there.
	Network string   `json:"network"`
	Aliases []string `json:"aliases"`
	// PublishPort publishes this container port on a free port of 127.0.0.1.
	PublishPort int `json:"publish_port"`
	// NanoCPUs and MemoryBytes limit the container; 0 means no limit.
	NanoCPUs    int64 `json:"nano_cpus"`
	MemoryBytes int64 `json:"memory_bytes"`
	// Restart keeps the container running until it is stopped on purpose.
	Restart bool `json:"restart"`
}

// ContainerState is what an inspection tells about one container.
type ContainerState struct {
	Running  bool
	ExitCode int
	HostPort int // port on the host that leads to PublishPort, 0 if none
}

// ContainerInfo summarizes a running or stopped container.
type ContainerInfo struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Image   string            `json:"image"`
	State   string            `json:"state"`
	Status  string            `json:"status"`
	Ports   []PortBinding     `json:"ports"`
	Labels  map[string]string `json:"labels"`
	Created time.Time         `json:"created"`
}

// PortBinding describes a port mapping.
type PortBinding struct {
	ContainerPort string `json:"container_port"`
	HostPort      string `json:"host_port"`
	Protocol      string `json:"protocol"`
}

// BuildConfig holds parameters for building a Docker image.
type BuildConfig struct {
	ContextPath string            `json:"context_path"`
	Dockerfile  string            `json:"dockerfile"`
	Tags        []string          `json:"tags"`
	BuildArgs   map[string]string `json:"build_args"`
	NoCache     bool              `json:"no_cache"`
	Target      string            `json:"target"`
}

// NewDockerClient creates a DockerClient using environment defaults
// (DOCKER_HOST, DOCKER_API_VERSION, etc.).
func NewDockerClient() (*DockerClient, error) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("docker: creating client: %w", err)
	}
	return &DockerClient{cli: cli}, nil
}

// NewDockerClientWithHost creates a DockerClient that connects to a specific
// daemon endpoint.
func NewDockerClientWithHost(host string) (*DockerClient, error) {
	cli, err := client.NewClientWithOpts(
		client.WithHost(host),
		client.WithAPIVersionNegotiation(),
	)
	if err != nil {
		return nil, fmt.Errorf("docker: creating client for host %s: %w", host, err)
	}
	return &DockerClient{cli: cli}, nil
}

// APIClient returns the underlying Docker API client, which implements
// client.APIClient. Use this when a lower-level interface is required.
func (d *DockerClient) APIClient() client.APIClient {
	return d.cli
}

// NewFromAPI wraps an existing Docker API client.
func NewFromAPI(cli client.APIClient) *DockerClient {
	return &DockerClient{cli: cli}
}

// Ping checks that the Docker daemon answers.
func (d *DockerClient) Ping(ctx context.Context) error {
	if _, err := d.cli.Ping(ctx); err != nil {
		return fmt.Errorf("docker: daemon does not answer: %w", err)
	}
	return nil
}

// Negotiate agrees with the daemon on a version of the API. The client does this
// by itself at its first request, but not safely when several requests are the
// first at the same time.
func (d *DockerClient) Negotiate(ctx context.Context) {
	d.cli.NegotiateAPIVersion(ctx)
}

// Close releases the underlying Docker client resources.
func (d *DockerClient) Close() error {
	return d.cli.Close()
}

// PullImage pulls a container image from a registry.
func (d *DockerClient) PullImage(ctx context.Context, imageName string) error {
	reader, err := d.cli.ImagePull(ctx, imageName, types.ImagePullOptions{})
	if err != nil {
		return fmt.Errorf("docker: pulling image %s: %w", imageName, err)
	}
	defer reader.Close()

	// The daemon answers 200 first and reports a failure inside the stream.
	if err := readProgress(reader, nil); err != nil {
		return fmt.Errorf("docker: pulling image %s: %w", imageName, err)
	}
	return nil
}

// LocalImages is the beginning of the names of images that pipelines build. They
// only exist on the Docker host.
const LocalImages = "nexusops/"

// EnsureImage makes an image available: it pulls the newest version and falls
// back to a local image of the same name. Images of pipelines are never pulled:
// in a public registry the same name can belong to somebody else.
func (d *DockerClient) EnsureImage(ctx context.Context, imageName string) error {
	if strings.HasPrefix(imageName, LocalImages) {
		if _, _, err := d.cli.ImageInspectWithRaw(ctx, imageName); err != nil {
			if IsNotFound(err) {
				return fmt.Errorf("docker: the image %s is not on this Docker host; images of pipelines are never pulled", imageName)
			}
			return fmt.Errorf("docker: looking for image %s: %w", imageName, err)
		}
		return nil
	}
	pullErr := d.PullImage(ctx, imageName)
	if pullErr == nil {
		return nil
	}
	if _, _, err := d.cli.ImageInspectWithRaw(ctx, imageName); err == nil {
		return nil
	}
	return pullErr
}

// readProgress consumes the JSON message stream of a pull or build, passes the
// text to onLine and returns the error the daemon reported in it, if any.
func readProgress(r io.Reader, onLine func(string)) error {
	dec := json.NewDecoder(r)
	for {
		var msg struct {
			Stream string `json:"stream"`
			Error  string `json:"error"`
		}
		if err := dec.Decode(&msg); err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("reading progress: %w", err)
		}
		if msg.Error != "" {
			return fmt.Errorf("%s", msg.Error)
		}
		if onLine != nil {
			for _, line := range strings.Split(strings.TrimRight(msg.Stream, "\n"), "\n") {
				if line != "" {
					onLine(line)
				}
			}
		}
	}
}

// CreateContainer creates a new container from the given configuration and
// returns its ID.
func (d *DockerClient) CreateContainer(ctx context.Context, cfg ContainerConfig) (string, error) {
	// Build environment slice.
	var envSlice []string
	for k, v := range cfg.Env {
		envSlice = append(envSlice, fmt.Sprintf("%s=%s", k, v))
	}

	// Build port bindings.
	exposedPorts := nat.PortSet{}
	portBindings := nat.PortMap{}
	for containerPort, hostPort := range cfg.Ports {
		cp, err := nat.NewPort("tcp", containerPort)
		if err != nil {
			return "", fmt.Errorf("docker: parsing container port %s: %w", containerPort, err)
		}
		exposedPorts[cp] = struct{}{}
		portBindings[cp] = []nat.PortBinding{
			{HostIP: "0.0.0.0", HostPort: hostPort},
		}
	}

	if cfg.PublishPort > 0 {
		cp := nat.Port(fmt.Sprintf("%d/tcp", cfg.PublishPort))
		exposedPorts[cp] = struct{}{}
		portBindings[cp] = []nat.PortBinding{{HostIP: "127.0.0.1"}}
	}

	// Build volume binds.
	var binds []string
	for hostPath, containerPath := range cfg.Volumes {
		binds = append(binds, fmt.Sprintf("%s:%s", hostPath, containerPath))
	}

	containerCfg := &container.Config{
		Image:        cfg.Image,
		Env:          envSlice,
		Cmd:          cfg.Cmd,
		WorkingDir:   cfg.WorkDir,
		Entrypoint:   cfg.Entrypoint,
		ExposedPorts: exposedPorts,
		Labels:       cfg.Labels,
	}

	hostCfg := &container.HostConfig{
		PortBindings: portBindings,
		Binds:        binds,
		Resources:    container.Resources{NanoCPUs: cfg.NanoCPUs, Memory: cfg.MemoryBytes},
	}
	for name, path := range cfg.VolumeMounts {
		hostCfg.Mounts = append(hostCfg.Mounts, mount.Mount{Type: mount.TypeVolume, Source: name, Target: path})
	}
	if cfg.Restart {
		hostCfg.RestartPolicy = container.RestartPolicy{Name: container.RestartPolicyUnlessStopped}
	}
	var netCfg *network.NetworkingConfig
	if cfg.Network != "" {
		hostCfg.NetworkMode = container.NetworkMode(cfg.Network)
		netCfg = &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
			cfg.Network: {Aliases: cfg.Aliases},
		}}
	}

	resp, err := d.cli.ContainerCreate(ctx, containerCfg, hostCfg, netCfg, nil, cfg.Name)
	if err != nil {
		return "", fmt.Errorf("docker: creating container %s: %w", cfg.Name, err)
	}

	return resp.ID, nil
}

// StartContainer starts a stopped container by ID.
func (d *DockerClient) StartContainer(ctx context.Context, id string) error {
	if err := d.cli.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
		return fmt.Errorf("docker: starting container %s: %w", id, err)
	}
	return nil
}

// Inspect returns the state of a container.
func (d *DockerClient) Inspect(ctx context.Context, id string) (*ContainerState, error) {
	info, err := d.cli.ContainerInspect(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("docker: inspecting container %s: %w", id, err)
	}
	state := &ContainerState{}
	if info.ContainerJSONBase != nil && info.State != nil {
		state.Running = info.State.Running
		state.ExitCode = info.State.ExitCode
	}
	if info.NetworkSettings != nil {
		for _, bindings := range info.NetworkSettings.Ports {
			for _, b := range bindings {
				if port, err := strconv.Atoi(b.HostPort); err == nil && port > 0 {
					state.HostPort = port
				}
			}
		}
	}
	return state, nil
}

// IsNotFound reports whether err means that the container, image or volume does
// not exist (any more).
func IsNotFound(err error) bool {
	return errdefs.IsNotFound(err)
}

// CreateVolume creates a named volume.
func (d *DockerClient) CreateVolume(ctx context.Context, name string, labels map[string]string) error {
	if _, err := d.cli.VolumeCreate(ctx, volume.CreateOptions{Name: name, Labels: labels}); err != nil {
		return fmt.Errorf("docker: creating volume %s: %w", name, err)
	}
	return nil
}

// RemoveVolume deletes a named volume.
func (d *DockerClient) RemoveVolume(ctx context.Context, name string) error {
	if err := d.cli.VolumeRemove(ctx, name, true); err != nil {
		return fmt.Errorf("docker: removing volume %s: %w", name, err)
	}
	return nil
}

// EnsureNetwork creates a bridge network unless one with this name exists.
func (d *DockerClient) EnsureNetwork(ctx context.Context, name string) error {
	if _, err := d.cli.NetworkInspect(ctx, name, types.NetworkInspectOptions{}); err == nil {
		return nil
	}
	if _, err := d.cli.NetworkCreate(ctx, name, types.NetworkCreate{Driver: "bridge"}); err != nil {
		return fmt.Errorf("docker: creating network %s: %w", name, err)
	}
	return nil
}

// RemoveNetwork deletes a network.
func (d *DockerClient) RemoveNetwork(ctx context.Context, name string) error {
	if err := d.cli.NetworkRemove(ctx, name); err != nil {
		return fmt.Errorf("docker: removing network %s: %w", name, err)
	}
	return nil
}

// KillContainer stops a container at once.
func (d *DockerClient) KillContainer(ctx context.Context, id string) error {
	if err := d.cli.ContainerKill(ctx, id, "SIGKILL"); err != nil {
		return fmt.Errorf("docker: killing container %s: %w", id, err)
	}
	return nil
}

// CopyFrom returns a tar stream of a path inside a container. The container
// does not need to run.
func (d *DockerClient) CopyFrom(ctx context.Context, id, path string) (io.ReadCloser, error) {
	rc, _, err := d.cli.CopyFromContainer(ctx, id, path)
	if err != nil {
		return nil, fmt.Errorf("docker: copying %s from container: %w", path, err)
	}
	return rc, nil
}

// CopyTo unpacks a tar stream into a directory of a container.
func (d *DockerClient) CopyTo(ctx context.Context, id, dir string, archive io.Reader) error {
	if err := d.cli.CopyToContainer(ctx, id, dir, archive, types.CopyToContainerOptions{}); err != nil {
		return fmt.Errorf("docker: copying into %s of container: %w", dir, err)
	}
	return nil
}

// LogOptions selects the output of a container.
type LogOptions struct {
	Since      time.Time // zero: everything
	Timestamps bool      // every line starts with its time (RFC 3339) and a space
}

// FollowLogs writes the output of a container to stdout and stderr until the
// container stops or ctx ends.
func (d *DockerClient) FollowLogs(ctx context.Context, id string, o LogOptions, stdout, stderr io.Writer) error {
	since := ""
	if !o.Since.IsZero() {
		since = o.Since.UTC().Format(time.RFC3339Nano)
	}
	rc, err := d.cli.ContainerLogs(ctx, id, container.LogsOptions{
		ShowStdout: true, ShowStderr: true, Follow: true, Since: since, Timestamps: o.Timestamps,
	})
	if err != nil {
		return fmt.Errorf("docker: getting logs for container %s: %w", id, err)
	}
	defer rc.Close()
	// Without a terminal Docker mixes both streams into one, with a header
	// before every piece.
	if _, err := stdcopy.StdCopy(stdout, stderr, rc); err != nil && ctx.Err() == nil {
		return fmt.Errorf("docker: reading logs for container %s: %w", id, err)
	}
	return nil
}

// Usage returns the current CPU use (1.0 = one core) and memory use in bytes.
func (d *DockerClient) Usage(ctx context.Context, id string) (cpu float64, memory float64, err error) {
	resp, err := d.cli.ContainerStats(ctx, id, false)
	if err != nil {
		return 0, 0, fmt.Errorf("docker: reading usage of container %s: %w", id, err)
	}
	defer resp.Body.Close()
	var stats types.StatsJSON
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		return 0, 0, fmt.Errorf("docker: reading usage of container %s: %w", id, err)
	}
	used := float64(stats.CPUStats.CPUUsage.TotalUsage) - float64(stats.PreCPUStats.CPUUsage.TotalUsage)
	system := float64(stats.CPUStats.SystemUsage) - float64(stats.PreCPUStats.SystemUsage)
	if used > 0 && system > 0 {
		cores := float64(stats.CPUStats.OnlineCPUs)
		if cores == 0 {
			cores = 1
		}
		cpu = used / system * cores
	}
	return cpu, float64(stats.MemoryStats.Usage), nil
}

// StopContainer gracefully stops a running container with the given timeout.
func (d *DockerClient) StopContainer(ctx context.Context, id string, timeout time.Duration) error {
	timeoutSec := int(timeout.Seconds())
	options := container.StopOptions{Timeout: &timeoutSec}
	if err := d.cli.ContainerStop(ctx, id, options); err != nil {
		return fmt.Errorf("docker: stopping container %s: %w", id, err)
	}
	return nil
}

// RemoveContainer removes a container. If force is true, a running container
// will be killed first.
func (d *DockerClient) RemoveContainer(ctx context.Context, id string, force bool) error {
	opts := container.RemoveOptions{
		Force:         force,
		RemoveVolumes: true,
	}
	if err := d.cli.ContainerRemove(ctx, id, opts); err != nil {
		return fmt.Errorf("docker: removing container %s: %w", id, err)
	}
	return nil
}

// ListContainers returns information about all containers with a label, running
// and stopped.
func (d *DockerClient) ListContainers(ctx context.Context, label string) ([]ContainerInfo, error) {
	containers, err := d.cli.ContainerList(ctx, container.ListOptions{
		All: true, Filters: filters.NewArgs(filters.Arg("label", label)),
	})
	if err != nil {
		return nil, fmt.Errorf("docker: listing containers: %w", err)
	}

	infos := make([]ContainerInfo, 0, len(containers))
	for _, c := range containers {
		name := ""
		if len(c.Names) > 0 {
			name = c.Names[0]
			if len(name) > 0 && name[0] == '/' {
				name = name[1:]
			}
		}

		var ports []PortBinding
		for _, p := range c.Ports {
			ports = append(ports, PortBinding{
				ContainerPort: fmt.Sprintf("%d", p.PrivatePort),
				HostPort:      fmt.Sprintf("%d", p.PublicPort),
				Protocol:      p.Type,
			})
		}

		infos = append(infos, ContainerInfo{
			ID:      c.ID,
			Name:    name,
			Image:   c.Image,
			State:   c.State,
			Status:  c.Status,
			Ports:   ports,
			Labels:  c.Labels,
			Created: time.Unix(c.Created, 0),
		})
	}
	return infos, nil
}

// WaitForContainer blocks until the container exits and returns its exit code.
func (d *DockerClient) WaitForContainer(ctx context.Context, id string) (int64, error) {
	statusCh, errCh := d.cli.ContainerWait(ctx, id, container.WaitConditionNotRunning)
	select {
	case err := <-errCh:
		if err != nil {
			return -1, fmt.Errorf("docker: waiting for container %s: %w", id, err)
		}
	case status := <-statusCh:
		if status.Error != nil {
			return status.StatusCode, fmt.Errorf("docker: container %s exited with error: %s", id, status.Error.Message)
		}
		return status.StatusCode, nil
	case <-ctx.Done():
		return -1, ctx.Err()
	}
	return -1, nil
}

// BuildImage builds a Docker image from a directory on this machine.
func (d *DockerClient) BuildImage(ctx context.Context, cfg BuildConfig) error {
	tar, err := archive.TarWithOptions(cfg.ContextPath, &archive.TarOptions{})
	if err != nil {
		return fmt.Errorf("docker: creating build context tar from %s: %w", cfg.ContextPath, err)
	}
	defer tar.Close()
	return d.BuildImageFrom(ctx, tar, cfg, nil)
}

// BuildImageFrom builds a Docker image from a build context that is already a
// tar stream. Every line of the build output is passed to onLine.
func (d *DockerClient) BuildImageFrom(ctx context.Context, buildContext io.Reader, cfg BuildConfig, onLine func(string)) error {
	dockerfile := cfg.Dockerfile
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	buildArgs := make(map[string]*string)
	for k, v := range cfg.BuildArgs {
		buildArgs[k] = &v
	}

	resp, err := d.cli.ImageBuild(ctx, buildContext, types.ImageBuildOptions{
		Tags:       cfg.Tags,
		Dockerfile: dockerfile,
		BuildArgs:  buildArgs,
		NoCache:    cfg.NoCache,
		Remove:     true,
		Target:     cfg.Target,
	})
	if err != nil {
		return fmt.Errorf("docker: building image: %w", err)
	}
	defer resp.Body.Close()
	if err := readProgress(resp.Body, onLine); err != nil {
		return fmt.Errorf("docker: building image: %w", err)
	}
	return nil
}

// RunContainer is a convenience method that creates, starts, and optionally
// waits for a container.
func (d *DockerClient) RunContainer(ctx context.Context, cfg ContainerConfig, wait bool) (string, int64, error) {
	id, err := d.CreateContainer(ctx, cfg)
	if err != nil {
		return "", -1, err
	}

	if err := d.StartContainer(ctx, id); err != nil {
		_ = d.RemoveContainer(ctx, id, true)
		return "", -1, err
	}

	if !wait {
		return id, 0, nil
	}

	exitCode, err := d.WaitForContainer(ctx, id)
	return id, exitCode, err
}
