package platform

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kasidit-wansudon/nexusops/internal/deploy/strategy"
	"github.com/kasidit-wansudon/nexusops/internal/monitor/alert"
	monitorlog "github.com/kasidit-wansudon/nexusops/internal/monitor/log"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/lines"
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

// follow reads the output of a replica until it ends, which it also does when the
// container is restarted: the next check goes on where this one has stopped. The
// caller holds s.mu.
func (s *Service) follow(d *Deployment, id, name string, read func(ctx context.Context, since time.Time, out, errOut io.Writer) error) {
	if s.followers[id] != nil {
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.followers[id] = cancel
	since, known := s.readUpTo[id]
	if !known {
		// After a restart of the server the last minutes are enough.
		since = time.Now().Add(-10 * time.Minute)
	}
	service := LogService(d.ProjectID, d.Environment)
	labels := map[string]string{"replica": name, "version": fmt.Sprintf("v%d", d.Version)}
	go func() {
		last := since // both writers are called by the same goroutine
		writer := func() io.WriteCloser {
			at := time.Now() // of the last line, for the pieces of a long one
			return lines.NewStampedWriter(func(line string) {
				if stamp, text, ok := strings.Cut(line, " "); ok {
					if t, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
						at, line = t, text
					}
				}
				if line == "" || !at.After(since) {
					return
				}
				if at.After(last) {
					last = at
				}
				s.Logs.Push(&monitorlog.LogEntry{
					Timestamp: at, Level: logLevel(line), Service: service, Message: line, Labels: labels,
				})
			})
		}
		out, errOut := writer(), writer()
		err := read(ctx, since, out, errOut)
		out.Close()
		errOut.Close()
		if err != nil && ctx.Err() == nil {
			s.logf("output of %s: %v", name, err)
		}
		cancel()
		s.mu.Lock()
		delete(s.followers, id)
		s.readUpTo[id] = last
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
	for id, last := range s.readUpTo {
		// Reading starts ten minutes back when nothing is known.
		if time.Since(last) > 10*time.Minute {
			delete(s.readUpTo, id)
		}
	}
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
	if dockerErr == nil {
		s.removeLeftovers(ctx)
		s.resume()
	}
	s.Sessions.Cleanup()
	if s.cfg.AdminKey != "" {
		// The key from the settings is valid for as long as it stands there.
		s.mu.Lock()
		s.keys.Renew(s.state.AdminKeyID)
		s.mu.Unlock()
	}
}

// checkDeployment works on a copy and writes the result into the original, if
// that is still active.
func (s *Service) checkDeployment(ctx context.Context, d *Deployment) {
	health := Health{Status: HealthDown}
	replicas := d.Replicas
	usage := map[string][2]float64{} // name of a replica -> CPU and memory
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
				usage[r.Name] = [2]float64{cpu, memory}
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
		// A rollout or a change of the number of replicas may have come and gone
		// in the meantime: then this says nothing about what runs now.
		if live.Spec.Replicas != d.Spec.Replicas || !sameReplicas(live.Replicas, replicas) {
			continue
		}
		for _, r := range replicas {
			if u, ok := usage[r.Name]; ok {
				s.Metrics.SetContainerMetrics(r.Name, u[0], u[1])
			} else {
				s.Metrics.RemoveContainer(r.Name)
			}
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

// removeLeftovers removes the containers of deployments that no longer have them:
// the server was killed in the middle of a rollout, or Docker could not remove
// them at the time. Containers of deployments this server does not know are not
// its business.
func (s *Service) removeLeftovers(ctx context.Context) {
	if s.onDocker == nil {
		return
	}
	owned, err := s.onDocker.Owned(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.logf("looking for forgotten containers: %v", err)
		}
		return
	}
	s.mu.Lock()
	deployments, used := map[string]*Deployment{}, map[string]bool{}
	for _, d := range s.state.Deployments {
		deployments[d.ID] = d
		for _, r := range d.Replicas {
			used[r.ID] = true
		}
	}
	var forgotten []strategy.Replica
	for _, c := range owned {
		d := deployments[c.Deployment]
		if d != nil && !used[c.ID] && !s.busy[d.ProjectID+"/"+d.Environment] {
			forgotten = append(forgotten, c.Replica)
			s.logf("container %s is not in use any more and is removed", c.Name)
		}
	}
	s.mu.Unlock()
	if err := strategy.StopAll(ctx, s.onDocker, forgotten); err != nil {
		s.logf("%v", err) // the next check tries again
	}
}

// unfinished is an active version whose replacement was interrupted by a crash.
type unfinished struct {
	d    *Deployment
	next time.Time     // when to try again
	wait time.Duration // after the next failure
}

// settled is how long after the start of the server a replica that looks fine can
// still end, because Docker had been asked to stop it before the crash.
const settled = 30 * time.Second

// resume brings the versions back to their full size whose replacement was
// interrupted by a crash: replicas that were stopped are started again, missing
// ones are replaced. When that fails, a later check tries again. What the new
// version has left is removed by the next check.
func (s *Service) resume() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return
	}
	var open []*unfinished
	for _, u := range s.halted {
		d := u.d
		if d.Status != DeployActive || d.Spec.Provider != "docker" || s.onDocker == nil {
			continue
		}
		open = append(open, u)
		key := d.ProjectID + "/" + d.Environment
		if s.busy[key] || time.Now().Before(u.next) {
			continue
		}
		s.busy[key] = true
		have := append([]strategy.Replica{}, d.Replicas...)
		s.work.Add(1)
		go func() {
			defer s.work.Done()
			replicas, changed, err := s.scaleOnDocker(s.ctx, d, have, d.Spec.Replicas)
			s.mu.Lock()
			defer s.mu.Unlock()
			defer s.release(d.ProjectID, d.Environment)
			switch {
			case err != nil:
				u.next = time.Now().Add(u.wait)
				u.wait = min(max(2*u.wait, monitorInterval), 5*time.Minute)
				if s.ctx.Err() == nil {
					s.logf("v%d of %s could not be completed after the interrupted deployment: %v", d.Version, key, err)
				}
			case !changed && time.Since(s.started) > settled:
				d.Interrupted = false
				s.halted = slices.DeleteFunc(s.halted, func(x *unfinished) bool { return x == u })
				s.save()
			case changed:
				s.logf("v%d of %s runs in full size again after the interrupted deployment", d.Version, key)
				d.Replicas, d.URL = replicas, s.url(&Deployment{ProjectID: d.ProjectID, Environment: d.Environment, Spec: d.Spec, Replicas: replicas})
				s.watch(d)
				s.save()
			}
		}()
	}
	s.halted = open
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
		// The proxy refuses the whole list when one route leads nowhere.
		if d.Status != DeployActive || d.Spec.Provider != "docker" || len(d.Replicas) == 0 {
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
