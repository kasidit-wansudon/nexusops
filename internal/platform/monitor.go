package platform

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/kasidit-wansudon/nexusops/internal/deploy/strategy"
	"github.com/kasidit-wansudon/nexusops/internal/monitor/alert"
	monitorlog "github.com/kasidit-wansudon/nexusops/internal/monitor/log"
	"github.com/kasidit-wansudon/nexusops/internal/team/role"
)

const (
	monitorInterval = 10 * time.Second
	alertAfter      = 30 * time.Second // how long something must be wrong
)

// LogService is the name under which the output of an environment is collected.
func LogService(project, environment string) string { return project + "/" + environment }

// watch starts to collect the output of a deployment and to alert about it. The
// caller holds s.mu.
func (s *Service) watch(d *Deployment) {
	key := d.ProjectID + "/" + d.Environment
	s.alerts.AddRule(&alert.Rule{
		ID: "replicas:" + key, Name: key + " has replicas that are not healthy",
		Condition: "unhealthy:" + key, Threshold: 0, Duration: alertAfter,
		Severity: alert.SeverityCritical, Enabled: true, Channels: s.channels,
		Labels: map[string]string{"project": d.ProjectID, "environment": d.Environment},
	})
	if d.Spec.Provider == "docker" && s.onDocker != nil {
		for _, r := range d.Replicas {
			s.follow(d, r.ID, r.Name, func(ctx context.Context, since time.Time, out, errOut io.Writer) error {
				return s.onDocker.FollowLogs(ctx, r, since, out, errOut)
			})
		}
	}
}

func (s *Service) unwatch(d *Deployment) {
	s.alerts.RemoveRule("replicas:" + d.ProjectID + "/" + d.Environment)
}

// follow reads the output of a replica until it ends. The caller holds s.mu.
func (s *Service) follow(d *Deployment, id, name string, read func(ctx context.Context, since time.Time, out, errOut io.Writer) error) {
	if s.followers[id] != nil {
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.followers[id] = cancel
	service := LogService(d.ProjectID, d.Environment)
	labels := map[string]string{"replica": name, "version": fmt.Sprintf("v%d", d.Version)}
	// After a restart of the server the last minutes are enough.
	since := time.Now().Add(-10 * time.Minute)
	go func() {
		out, errOut := s.logWriter(service, labels), s.logWriter(service, labels)
		err := read(ctx, since, out, errOut)
		out.Close()
		errOut.Close()
		if err != nil && ctx.Err() == nil {
			s.logf("output of %s: %v", name, err)
		}
		cancel()
		s.mu.Lock()
		delete(s.followers, id)
		s.mu.Unlock()
	}()
}

var levelPattern = regexp.MustCompile(`(?i)\b(debug|info|warn|warning|error|fatal|panic)\b`)

// logLevel guesses the level from the beginning of a line.
func logLevel(line string) monitorlog.Level {
	head := line
	if len(head) > 120 {
		head = head[:120]
	}
	switch strings.ToLower(levelPattern.FindString(head)) {
	case "debug":
		return monitorlog.LevelDebug
	case "info":
		return monitorlog.LevelInfo
	case "warn", "warning":
		return monitorlog.LevelWarn
	case "error", "fatal", "panic":
		return monitorlog.LevelError
	}
	// Also for lines on stderr: many programs write their whole log there.
	return monitorlog.LevelInfo
}

// logWriter turns output into log entries.
func (s *Service) logWriter(service string, labels map[string]string) io.WriteCloser {
	pr, pw := io.Pipe()
	go func() {
		reader := bufio.NewReaderSize(pr, 64*1024)
		for {
			line, err := reader.ReadString('\n')
			if line = strings.TrimRight(line, "\r\n"); line != "" {
				s.Logs.Push(&monitorlog.LogEntry{
					Timestamp: time.Now(), Level: logLevel(line),
					Service: service, Message: line, Labels: labels,
				})
			}
			if err != nil {
				return
			}
		}
	}()
	return pw
}

// monitor checks everything that runs, again and again.
func (s *Service) monitor() {
	ticker := time.NewTicker(monitorInterval)
	defer ticker.Stop()
	for {
		s.Check(s.ctx)
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Check looks at Docker and at every active deployment once, brings the proxy up
// to date and removes previews that have expired.
func (s *Service) Check(ctx context.Context) {
	var dockerErr error
	if s.docker != nil {
		pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		dockerErr = s.docker.Ping(pingCtx)
		cancel()
	}

	s.mu.Lock()
	s.dockerErr = dockerErr
	var list []*Deployment
	var expired []*Deployment
	for _, d := range s.state.Deployments {
		if d.Status != DeployActive || s.busy[d.ProjectID+"/"+d.Environment] {
			continue
		}
		if d.ExpiresAt != nil && time.Now().After(*d.ExpiresAt) {
			expired = append(expired, d.clone())
			continue
		}
		list = append(list, d.clone())
	}
	s.mu.Unlock()

	for _, d := range expired {
		if err := s.StopEnvironment(ctx, Actor{UserID: "expiry"}, d.ProjectID, d.Environment); err != nil {
			s.logf("expired preview %s/%s: %v", d.ProjectID, d.Environment, err)
		}
	}

	var wg sync.WaitGroup
	for _, d := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.checkDeployment(ctx, d)
		}()
	}
	wg.Wait()
	s.syncRoutes(ctx)
	s.Sessions.Cleanup()
}

// checkDeployment works on a copy and writes the result into the original, if
// that is still active.
func (s *Service) checkDeployment(ctx context.Context, d *Deployment) {
	health := Health{Status: HealthDown}
	replicas := d.Replicas
	var problem string
	if d.Spec.Provider == "kubernetes" {
		if s.onK8s == nil {
			problem = "no connection to Kubernetes"
		} else if ready, _, err := s.onK8s.Ready(ctx, subdomain(d.ProjectID, d.Environment)); err != nil {
			problem = err.Error()
		} else {
			health.Ready = ready
		}
		s.followPods(ctx, d)
	} else if s.onDocker == nil {
		problem = "no connection to Docker"
	} else {
		timeout, _ := time.ParseDuration(d.Spec.HealthTimeout)
		probe := strategy.HealthCheck{Path: d.Spec.HealthPath, Timeout: timeout}
		for i := range replicas {
			r := &replicas[i]
			address, err := s.onDocker.Address(ctx, *r, d.Spec.Port)
			if err == nil {
				r.Address = address
				err = s.onDocker.Probe(ctx, probe, *r)
			}
			if err != nil {
				problem = r.Name + ": " + err.Error()
				continue
			}
			health.Ready++
			if cpu, memory, err := s.onDocker.Usage(ctx, *r); err == nil {
				health.CPU += cpu
				health.Memory += memory
				s.Metrics.SetContainerMetrics(r.Name, cpu, memory)
			}
		}
	}
	switch {
	case health.Ready >= d.Spec.Replicas:
		health.Status = HealthHealthy
	case health.Ready > 0:
		health.Status = HealthDegraded
	}
	health.Message = problem
	if ctx.Err() != nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	health.CheckedAt = &now
	for _, live := range s.state.Deployments {
		if live.ID != d.ID || live.Status != DeployActive || s.busy[d.ProjectID+"/"+d.Environment] {
			continue
		}
		changed := live.Health.Status != health.Status
		live.Health, live.Replicas = health, replicas
		if live.Spec.Provider == "docker" {
			live.URL = s.url(live)
		}
		s.watch(live) // reads the output again after a container was restarted
		if changed {
			s.publish(live.ProjectID, "deploy.health")
		}
	}
}

func (s *Service) followPods(ctx context.Context, d *Deployment) {
	if s.onK8s == nil {
		return
	}
	pods, err := s.onK8s.Pods(ctx, subdomain(d.ProjectID, d.Environment))
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, pod := range pods {
		s.follow(d, "pod:"+pod, pod, func(ctx context.Context, since time.Time, out, _ io.Writer) error {
			return s.onK8s.FollowLogs(ctx, pod, since, out)
		})
	}
}

// syncRoutes sends all routes to the proxy. During a rollout the last route the
// rollout has set is repeated.
func (s *Service) syncRoutes(ctx context.Context) {
	if s.proxy == nil {
		return
	}
	// Nobody may change a route between reading and sending them.
	s.routeMu.Lock()
	defer s.routeMu.Unlock()

	s.mu.Lock()
	routes := []Route{}
	for _, d := range s.state.Deployments {
		if d.Status != DeployActive || d.Spec.Provider != "docker" {
			continue
		}
		name := subdomain(d.ProjectID, d.Environment)
		if _, set := s.routes[name]; !set || !s.busy[d.ProjectID+"/"+d.Environment] {
			s.routes[name] = routeOf(d)
		}
		routes = append(routes, s.routes[name])
	}
	s.mu.Unlock()
	if err := s.proxy.SetAll(ctx, routes); err != nil && ctx.Err() == nil {
		s.logf("routes: %v", err)
	}
}

func routeOf(d *Deployment) Route {
	r := Route{Subdomain: subdomain(d.ProjectID, d.Environment), ProjectID: d.ProjectID, Environment: d.Environment}
	for _, replica := range d.Replicas {
		r.Backends = append(r.Backends, strategy.Backend{Address: replica.Address, Weight: 1})
	}
	return r
}

// Component is a part NexusOps depends on.
type Component struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

// Components reports the state of the platform itself.
func (s *Service) Components() []Component {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := func(name string, err error) Component {
		if err != nil {
			return Component{Name: name, Status: HealthDown, Message: err.Error()}
		}
		return Component{Name: name, Status: HealthHealthy}
	}
	list := []Component{state("storage", s.saveErr)}
	if s.docker != nil {
		list = append(list, state("docker", s.dockerErr))
	}
	return list
}

// alertMetrics are the numbers the alert rules look at.
func (s *Service) alertMetrics() map[string]float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	values := map[string]float64{"docker_down": 0}
	if s.docker != nil && s.dockerErr != nil {
		values["docker_down"] = 1
	}
	for _, d := range s.state.Deployments {
		if d.Status == DeployActive {
			values["unhealthy:"+d.ProjectID+"/"+d.Environment] = float64(max(0, d.Spec.Replicas-d.Health.Ready))
		}
	}
	return values
}

// Alert is a firing alert with the name of the user who has seen it.
type Alert struct {
	ID             string    `json:"id"`
	Title          string    `json:"title"`
	Severity       string    `json:"severity"`
	ProjectID      string    `json:"project_id"`
	Environment    string    `json:"environment"`
	StartedAt      time.Time `json:"started_at"`
	AcknowledgedBy string    `json:"acknowledged_by"`
}

// Alerts returns the alerts that are firing now.
func (s *Service) Alerts(a Actor) []Alert {
	list := []Alert{}
	firing := s.alerts.ActiveAlerts()
	s.mu.Lock()
	defer s.mu.Unlock()
	acks := map[string]string{}
	for _, x := range firing {
		if by, ok := s.seenAcks[x.ID]; ok {
			acks[x.ID] = by
		}
		if !s.allowed(a, x.Labels["project"], role.ProjectRead) {
			continue
		}
		list = append(list, Alert{
			ID: x.ID, Title: x.Annotations["rule"], Severity: x.Labels["severity"],
			ProjectID: x.Labels["project"], Environment: x.Labels["environment"],
			StartedAt: x.StartsAt, AcknowledgedBy: s.seenAcks[x.ID],
		})
	}
	s.seenAcks = acks // forget those of alerts that are over
	return list
}

// Acknowledge notes who has seen an alert.
func (s *Service) Acknowledge(a Actor, id string) error {
	for _, x := range s.Alerts(a) {
		if x.ID == id {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.seenAcks[id] = a.UserID
			return nil
		}
	}
	return notFound("alert", id)
}
