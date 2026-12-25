package platform

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kasidit-wansudon/nexusops/internal/auth/apikey"
	"github.com/kasidit-wansudon/nexusops/internal/auth/session"
	dockerdeploy "github.com/kasidit-wansudon/nexusops/internal/deploy/docker"
	k8sdeploy "github.com/kasidit-wansudon/nexusops/internal/deploy/kubernetes"
	"github.com/kasidit-wansudon/nexusops/internal/monitor/alert"
	monitorlog "github.com/kasidit-wansudon/nexusops/internal/monitor/log"
	"github.com/kasidit-wansudon/nexusops/internal/monitor/metrics"
	"github.com/kasidit-wansudon/nexusops/internal/notification"
	pipelinelog "github.com/kasidit-wansudon/nexusops/internal/pipeline/log"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/remote"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/config"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/docker"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/ws"
	"github.com/kasidit-wansudon/nexusops/internal/project/env"
	"github.com/kasidit-wansudon/nexusops/internal/team/activity"
	"github.com/kasidit-wansudon/nexusops/internal/team/member"
	"github.com/kasidit-wansudon/nexusops/internal/team/role"
)

// Service is the platform.
type Service struct {
	cfg      *config.AppConfig
	docker   *docker.DockerClient   // nil without Docker
	onDocker *dockerdeploy.Deployer // nil without Docker
	onK8s    *k8sdeploy.Deployer    // nil without Kubernetes
	exec     remote.Executor        // nil without Docker and without a runner
	proxy    *ProxyClient           // nil without a proxy
	RunLogs  *pipelinelog.Streamer  // output of pipeline runs
	Logs     *monitorlog.Aggregator // output of deployed services
	Metrics  *metrics.Collector     // Prometheus metrics
	Hub      *ws.Hub                // live events for the dashboard
	Sessions *session.MemoryStore   // browser sessions, gone after a restart
	alerts   *alert.Engine          // firing alerts
	notifier *notification.Dispatcher
	channels []string // names of the configured notification channels

	vars   *env.Manager
	keys   *apikey.Manager
	teams  *member.Manager
	events *activity.Feed
	roles  map[string]*role.Role

	ctx  context.Context // ends when the service is closed
	stop context.CancelFunc
	work sync.WaitGroup // runs and rollouts in progress
	slot chan struct{}  // free places for pipeline runs

	routeMu sync.Mutex // held while routes are sent to the proxy; taken before mu

	mu        sync.Mutex
	state     state
	saveErr   error
	busy      map[string]bool          // "<project>/<environment>" with a rollout in progress
	waiting   map[string]*waitingBuild // the same -> build to deploy when the rollout has ended
	closing   map[string]bool          // the same -> to be stopped when the rollout has ended
	halted    []*unfinished            // versions whose replacement the last stop of the server has interrupted
	started   time.Time
	cancels   map[string]context.CancelFunc // run ID -> cancel
	routes    map[string]Route              // subdomain -> wanted route
	followers map[string]context.CancelFunc // replica ID -> stop reading its log
	readUpTo  map[string]time.Time          // replica ID -> time of the last line that was read
	logStart  map[string]int                // run ID -> lines its log has lost at the beginning, if any
	seenAcks  map[string]string             // alert ID -> user who has seen it
	dockerErr error                         // result of the last ping
}

// Options are the parts of the platform that depend on the machine.
type Options struct {
	Docker *docker.DockerClient
	K8s    *k8sdeploy.Deployer
	Exec   remote.Executor
	Proxy  *ProxyClient
	// RunLogs is the streamer the executor writes to.
	RunLogs *pipelinelog.Streamer
}

// New loads the state from the data directory. It returns the admin key when it
// had to create one; that is the only time it can be read.
func New(cfg *config.AppConfig, opts Options) (s *Service, newAdminKey string, err error) {
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "logs"), 0o700); err != nil {
		return nil, "", fmt.Errorf("data directory: %w", err)
	}
	key, err := secretKey(cfg.SecretKey, cfg.DataDir)
	if err != nil {
		return nil, "", fmt.Errorf("secret key: %w", err)
	}
	vars, err := env.NewManager(key)
	if err != nil {
		return nil, "", err
	}

	s = &Service{
		cfg: cfg, docker: opts.Docker, onK8s: opts.K8s, exec: opts.Exec, proxy: opts.Proxy, RunLogs: opts.RunLogs,
		Logs: monitorlog.NewAggregator(20000), Metrics: metrics.NewCollector(), Hub: ws.NewHub(),
		Sessions: session.NewMemoryStore(cfg.SessionTTL), alerts: alert.NewEngine(),
		notifier: notification.NewDispatcher(2),
		vars:     vars, keys: apikey.NewManager(key), teams: member.NewManager(),
		events: activity.NewFeed(maxEvents), roles: role.DefaultRoles(),
		started: time.Now(),
		slot:    make(chan struct{}, cfg.MaxRuns), busy: map[string]bool{}, cancels: map[string]context.CancelFunc{},
		waiting: map[string]*waitingBuild{}, closing: map[string]bool{},
		routes: map[string]Route{}, followers: map[string]context.CancelFunc{}, readUpTo: map[string]time.Time{},
		logStart: map[string]int{}, seenAcks: map[string]string{},
	}
	if opts.Docker != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		opts.Docker.Negotiate(ctx)
		cancel()
		s.onDocker = dockerdeploy.NewDeployer(opts.Docker, cfg.DockerNetwork)
	}
	s.ctx, s.stop = context.WithCancel(context.Background())
	if err := s.load(); err != nil {
		return nil, "", err
	}
	newAdminKey, err = s.prepareUsers()
	if err != nil {
		return nil, "", err
	}
	s.setUpNotifications()
	s.Hub.Authorize = s.mayJoin

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.state.Deployments {
		switch d.Status {
		case DeployActive:
			s.watch(d)
			s.Metrics.SetDeploymentStatus(d.ProjectID, d.Environment, "running")
		case DeployFailed, DeployStopped:
			s.Metrics.SetDeploymentStatus(d.ProjectID, d.Environment, d.Status)
		}
	}
	s.countActive()
	s.save()
	return s, newAdminKey, s.saveErr
}

// Start begins the background work. Close ends it.
func (s *Service) Start() {
	s.resume()
	go s.Hub.Run()
	go s.notifier.Start(s.ctx)
	go s.monitor()
	s.alerts.Start(s.ctx, monitorInterval, s.alertMetrics)
}

// Close stops the background work, cancels pipeline runs and waits for rollouts
// to clean up. Deployed services go on running.
func (s *Service) Close(ctx context.Context) {
	s.stop()
	done := make(chan struct{})
	go func() { s.work.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.save()
}

func (s *Service) logf(format string, args ...any) { log.Printf("nexusops: "+format, args...) }

// Config returns the settings the service was started with.
func (s *Service) Config() *config.AppConfig { return s.cfg }

// record adds an event to the activity feed and tells the dashboards. The
// caller holds s.mu.
func (s *Service) record(kind, actor, project, description string) {
	event := &activity.Event{Type: kind, ActorID: actor, ProjectID: project, Description: description}
	if u := s.state.Users[actor]; u != nil {
		event.ActorName = u.Name
	}
	_ = s.events.Record(event)
	s.publish(project, kind)
}

// publish tells dashboards that something about a project has changed. They
// fetch the details themselves.
func (s *Service) publish(project, kind string) {
	payload := []byte(fmt.Sprintf(`{"type":"event","payload":{"kind":%q,"project_id":%q}}`, kind, project))
	s.Hub.BroadcastToRoom("project:"+project, payload)
	s.Hub.BroadcastToRoom("all", payload)
}

// ---------------------------------------------------------------------------
// Projects
// ---------------------------------------------------------------------------

var (
	projectPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)
	envPattern     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,18}[a-z0-9])?$`)
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func notFound(what, id string) error { return fmt.Errorf("%w: %s %q", ErrNotFound, what, id) }

func conflict(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrConflict, fmt.Sprintf(format, args...))
}

func checkRepository(repo string) error {
	for _, prefix := range []string{"https://", "http://", "ssh://", "git@"} {
		if strings.HasPrefix(repo, prefix) && !strings.ContainsAny(repo, " \n\t") {
			return nil
		}
	}
	return invalid("the repository must be an https or ssh address")
}

// CreateProject adds a project. Its creator becomes its owner.
func (s *Service) CreateProject(a Actor, p Project) (*Project, error) {
	p.Name = strings.TrimSpace(p.Name)
	if !projectPattern.MatchString(p.Name) {
		return nil, invalid("a project name has 1 to 40 characters: a-z, 0-9 and hyphens inside")
	}
	if err := checkRepository(p.Repository); err != nil {
		return nil, err
	}
	if p.Branch == "" {
		p.Branch = "main"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Projects[p.Name] != nil {
		return nil, conflict("the project %q exists already", p.Name)
	}
	if err := s.checkTeam(p.TeamID); err != nil {
		return nil, err
	}
	p.ID = p.Name
	p.CreatedBy = a.UserID
	p.Members = map[string]string{a.UserID: "owner"}
	p.CreatedAt = time.Now()
	p.UpdatedAt = p.CreatedAt
	s.state.Projects[p.ID] = &p
	s.record(activity.EventProjectCreated, a.UserID, p.ID, "created the project "+p.ID)
	s.save()
	return p.clone(), s.saveErr
}

func (s *Service) checkTeam(id string) error {
	if id == "" {
		return nil
	}
	if _, err := s.teams.GetTeam(id); err != nil {
		return invalid("%v", err)
	}
	return nil
}

func (p *Project) clone() *Project {
	cp := *p
	cp.Members = make(map[string]string, len(p.Members))
	for k, v := range p.Members {
		cp.Members[k] = v
	}
	return &cp
}

// Project returns one project.
func (s *Service) Project(id string) (*Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.state.Projects[id]
	if p == nil {
		return nil, notFound("project", id)
	}
	return p.clone(), nil
}

// Projects returns the projects the actor may read, ordered by name.
func (s *Service) Projects(a Actor) []*Project {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := []*Project{}
	for _, p := range s.state.Projects {
		if s.allowed(a, p.ID, role.ProjectRead) {
			list = append(list, p.clone())
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	return list
}

// ProjectChange holds the fields that can be changed; nil leaves a field alone.
type ProjectChange struct {
	Description *string `json:"description"`
	Repository  *string `json:"repository"`
	Branch      *string `json:"branch"`
	TeamID      *string `json:"team_id"`
}

// UpdateProject changes the settings of a project.
func (s *Service) UpdateProject(a Actor, id string, c ProjectChange) (*Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.state.Projects[id]
	if p == nil {
		return nil, notFound("project", id)
	}
	if c.Repository != nil {
		if err := checkRepository(*c.Repository); err != nil {
			return nil, err
		}
	}
	if c.Branch != nil && *c.Branch == "" {
		return nil, invalid("the branch must not be empty")
	}
	if c.TeamID != nil {
		// The team gets access to the project, so this is a question of access.
		if !s.allowed(a, id, role.TeamManage) {
			return nil, fmt.Errorf("%w: only an owner may change the team", ErrDenied)
		}
		if err := s.checkTeam(*c.TeamID); err != nil {
			return nil, err
		}
		p.TeamID = *c.TeamID
	}
	if c.Description != nil {
		p.Description = *c.Description
	}
	if c.Repository != nil {
		p.Repository = *c.Repository
	}
	if c.Branch != nil {
		p.Branch = *c.Branch
	}
	p.UpdatedAt = time.Now()
	s.record(activity.EventProjectUpdated, a.UserID, id, "changed the project "+id)
	s.save()
	return p.clone(), s.saveErr
}

// DeleteProject stops all environments of a project and removes it with its
// variables and its history.
func (s *Service) DeleteProject(ctx context.Context, a Actor, id string) error {
	s.mu.Lock()
	if s.state.Projects[id] == nil {
		s.mu.Unlock()
		return notFound("project", id)
	}
	var environments []string
	for _, d := range s.state.Deployments {
		if d.ProjectID == id && d.Status == DeployActive {
			environments = append(environments, d.Environment)
		}
	}
	for _, r := range s.state.Runs {
		if r.ProjectID == id && !r.Ended() {
			s.mu.Unlock()
			return conflict("a pipeline of %q is running", id)
		}
	}
	s.mu.Unlock()

	for _, e := range environments {
		if err := s.StopEnvironment(ctx, a, id, e); err != nil {
			return fmt.Errorf("stop %s: %w", e, err)
		}
	}
	s.removeLeftovers(ctx) // nobody knows them any more once the project is gone

	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.busy {
		if strings.HasPrefix(key, id+"/") {
			return conflict("a deployment of %q is running", id)
		}
	}
	delete(s.state.Projects, id)
	s.vars.DeleteProject(id)
	runs := s.state.Runs[:0]
	for _, r := range s.state.Runs {
		if r.ProjectID == id {
			_ = os.Remove(s.logPath(r.ID))
			delete(s.logStart, r.ID)
			continue
		}
		runs = append(runs, r)
	}
	s.state.Runs = runs
	deployments := s.state.Deployments[:0]
	for _, d := range s.state.Deployments {
		if d.ProjectID != id {
			deployments = append(deployments, d)
		}
	}
	s.state.Deployments = deployments
	s.Metrics.RemoveProject(id)
	s.record(activity.EventProjectDeleted, a.UserID, id, "deleted the project "+id)
	s.save()
	return s.saveErr
}

// ---------------------------------------------------------------------------
// Variables
// ---------------------------------------------------------------------------

var variablePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// SetVariables stores variables of an environment.
func (s *Service) SetVariables(a Actor, project, environment string, values map[string]string) error {
	if !envPattern.MatchString(environment) {
		return invalid("environment %q: use a-z, 0-9 and hyphens", environment)
	}
	if len(values) == 0 {
		return invalid("no variables given")
	}
	names := make([]string, 0, len(values))
	for name := range values {
		if !variablePattern.MatchString(name) {
			return invalid("%q is not a valid variable name", name)
		}
		names = append(names, name)
	}
	sort.Strings(names)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Projects[project] == nil {
		return notFound("project", project)
	}
	if err := s.vars.Import(project, environment, values); err != nil {
		return err
	}
	s.record(activity.EventEnvUpdated, a.UserID, project, fmt.Sprintf("set %s in %s", strings.Join(names, ", "), environment))
	s.save()
	return s.saveErr
}

// Variables lists the variables of an environment with masked values.
func (s *Service) Variables(project, environment string) ([]*env.EnvVar, error) {
	return s.vars.List(project, environment)
}

// Variable returns the value of one variable.
func (s *Service) Variable(project, environment, name string) (string, error) {
	value, err := s.vars.Get(project, name, environment)
	if errors.Is(err, env.ErrVarNotFound) || errors.Is(err, env.ErrProjectNotFound) {
		return "", notFound("variable", name)
	}
	return value, err
}

// ExportVariables returns all values of an environment.
func (s *Service) ExportVariables(project, environment string) (map[string]string, error) {
	return s.vars.Export(project, environment)
}

// DeleteVariable removes a variable.
func (s *Service) DeleteVariable(a Actor, project, environment, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.vars.Delete(project, name, environment); err != nil {
		return notFound("variable", name)
	}
	s.record(activity.EventEnvUpdated, a.UserID, project, fmt.Sprintf("deleted %s in %s", name, environment))
	s.save()
	return s.saveErr
}

// Events returns the newest events the actor may see.
func (s *Service) Events(a Actor, project string, limit int) []*activity.Event {
	if limit <= 0 || limit > maxEvents {
		limit = 50
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list := []*activity.Event{}
	for _, e := range s.events.Recent(maxEvents) {
		if len(list) == limit {
			break
		}
		if project != "" && e.ProjectID != project {
			continue
		}
		if s.allowed(a, e.ProjectID, role.ProjectRead) {
			list = append(list, e)
		}
	}
	return list
}

func newID() string { return strings.ReplaceAll(uuid.NewString(), "-", "")[:16] }
