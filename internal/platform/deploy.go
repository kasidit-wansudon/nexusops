package platform

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/docker/go-units"

	dockerdeploy "github.com/kasidit-wansudon/nexusops/internal/deploy/docker"
	k8sdeploy "github.com/kasidit-wansudon/nexusops/internal/deploy/kubernetes"
	"github.com/kasidit-wansudon/nexusops/internal/deploy/strategy"
	projectconfig "github.com/kasidit-wansudon/nexusops/internal/project/config"
	"github.com/kasidit-wansudon/nexusops/internal/team/activity"
	"github.com/kasidit-wansudon/nexusops/internal/team/role"
)

// DeployRequest asks for a new version of a service. Empty fields of Spec are
// taken from the version that runs now, then from the defaults.
type DeployRequest struct {
	Environment string `json:"environment"`
	Image       string `json:"image"`
	Spec
	// UseSpecAsIs takes Spec without looking at the running version. It is set
	// when the spec comes from a complete nexusops.yaml.
	UseSpecAsIs bool `json:"use_spec_as_is"`

	runID      string
	rollbackOf string
	expiresAt  *time.Time
}

// SpecFromConfig reads the deploy section of a nexusops.yaml.
func SpecFromConfig(c projectconfig.DeployConfig) Spec {
	return Spec{
		Provider: c.Provider, Strategy: c.Strategy, Replicas: c.Replicas, Port: c.Port,
		HealthPath: c.HealthCheck.Path, HealthInterval: c.HealthCheck.Interval,
		HealthTimeout: c.HealthCheck.Timeout, HealthRetries: c.HealthCheck.Retries,
		CPU: c.Resources.CPU, Memory: c.Resources.Memory, Env: c.Env,
	}
}

func (s *Service) completeSpec(spec, current Spec) Spec {
	pick := func(values ...string) string {
		for _, v := range values {
			if v != "" {
				return v
			}
		}
		return ""
	}
	pickInt := func(values ...int) int {
		for _, v := range values {
			if v != 0 {
				return v
			}
		}
		return 0
	}
	spec.Provider = pick(spec.Provider, current.Provider, s.cfg.Provider)
	spec.Strategy = pick(spec.Strategy, current.Strategy, "rolling")
	spec.Replicas = pickInt(spec.Replicas, current.Replicas, 1)
	spec.Port = pickInt(spec.Port, current.Port, 8080)
	spec.HealthPath = pick(spec.HealthPath, current.HealthPath)
	spec.HealthInterval = pick(spec.HealthInterval, current.HealthInterval, "10s")
	spec.HealthTimeout = pick(spec.HealthTimeout, current.HealthTimeout, "5s")
	spec.HealthRetries = pickInt(spec.HealthRetries, current.HealthRetries, 6)
	spec.CPU = pick(spec.CPU, current.CPU)
	spec.Memory = pick(spec.Memory, current.Memory)
	if spec.Env == nil {
		spec.Env = current.Env
	}
	return spec
}

const maxReplicas = 50

func (spec Spec) validate() error {
	if spec.Replicas < 1 || spec.Replicas > maxReplicas {
		return invalid("replicas must be between 1 and %d", maxReplicas)
	}
	if spec.Port < 1 || spec.Port > 65535 {
		return invalid("invalid port %d", spec.Port)
	}
	if spec.HealthRetries < 1 {
		return invalid("health check retries must be at least 1")
	}
	for _, d := range []string{spec.HealthInterval, spec.HealthTimeout} {
		if v, err := time.ParseDuration(d); err != nil || v <= 0 {
			return invalid("%q is not a duration such as 10s", d)
		}
	}
	if _, err := parseCPU(spec.CPU); err != nil {
		return err
	}
	if _, err := parseMemory(spec.Memory); err != nil {
		return err
	}
	if _, err := strategy.New(spec.Strategy); err != nil {
		return invalid("%v", err)
	}
	return nil
}

// parseCPU reads "500m" or "0.5" as billionths of a core.
func parseCPU(v string) (int64, error) {
	if v == "" {
		return 0, nil
	}
	factor := 1e9
	number := v
	if strings.HasSuffix(v, "m") {
		factor, number = 1e6, strings.TrimSuffix(v, "m")
	}
	f, err := strconv.ParseFloat(number, 64)
	if err != nil || f <= 0 || f > 1e6 {
		return 0, invalid("%q is not an amount of CPU such as 500m or 0.5", v)
	}
	return int64(f * factor), nil
}

// parseMemory reads "256Mi", "1Gi" or "512M" as bytes.
func parseMemory(v string) (int64, error) {
	if v == "" {
		return 0, nil
	}
	var n int64
	var err error
	if strings.HasSuffix(v, "i") {
		n, err = units.RAMInBytes(v + "B")
	} else {
		n, err = units.FromHumanSize(v)
	}
	if err != nil || n <= 0 {
		return 0, invalid("%q is not an amount of memory such as 256Mi", v)
	}
	return n, nil
}

// subdomain is the name under which an environment is published. Production has
// the plain name of the project.
func subdomain(project, environment string) string {
	if environment == "production" {
		return project
	}
	return project + "-" + environment
}

var reference = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// target describes the replicas of a deployment. The variables are those of
// this moment; missing names those that are used but not set any more, their
// values are empty.
func (s *Service) target(d *Deployment) (target *strategy.DeployTarget, missing []string, err error) {
	values, err := s.vars.Export(d.ProjectID, d.Environment)
	if err != nil {
		return nil, nil, err
	}
	env := map[string]string{}
	for name, value := range d.Spec.Env {
		env[name] = reference.ReplaceAllStringFunc(value, func(ref string) string {
			ref = ref[2 : len(ref)-1]
			v, ok := values[ref]
			if !ok && !slices.Contains(missing, ref) {
				missing = append(missing, ref)
			}
			return v
		})
	}
	sort.Strings(missing)
	for name, value := range values {
		env[name] = value
	}
	cpu, _ := parseCPU(d.Spec.CPU)
	memory, _ := parseMemory(d.Spec.Memory)
	interval, _ := time.ParseDuration(d.Spec.HealthInterval)
	timeout, _ := time.ParseDuration(d.Spec.HealthTimeout)
	name := fmt.Sprintf("nexusops-%s-v%d", subdomain(d.ProjectID, d.Environment), d.Version)
	if d.Spec.Provider == "kubernetes" {
		name = subdomain(d.ProjectID, d.Environment)
	}
	return &strategy.DeployTarget{
		Name: name, Image: d.Image, Replicas: d.Spec.Replicas, Port: d.Spec.Port, Env: env,
		NanoCPUs: cpu, MemoryBytes: memory,
		Labels: map[string]string{
			"nexusops.project": d.ProjectID, "nexusops.environment": d.Environment,
			"nexusops.version": strconv.Itoa(d.Version), dockerdeploy.DeploymentLabel: d.ID,
		},
		HealthCheck: strategy.HealthCheck{Path: d.Spec.HealthPath, Interval: interval, Timeout: timeout, Retries: d.Spec.HealthRetries},
	}, missing, nil
}

// active returns the deployment that serves an environment. The caller holds s.mu.
func (s *Service) active(project, environment string) *Deployment {
	for i := len(s.state.Deployments) - 1; i >= 0; i-- {
		d := s.state.Deployments[i]
		if d.ProjectID == project && d.Environment == environment && d.Status == DeployActive {
			return d
		}
	}
	return nil
}

// Deploy starts the rollout of a new version and returns at once; the state of
// the returned deployment tells how it goes on.
func (s *Service) Deploy(a Actor, project string, req DeployRequest) (*Deployment, error) {
	if req.Environment == "" {
		req.Environment = "production"
	}
	if !envPattern.MatchString(req.Environment) {
		return nil, invalid("environment %q: use up to 20 of a-z, 0-9 and hyphens", req.Environment)
	}
	if req.Image == "" || strings.ContainsAny(req.Image, " \n\t") {
		return nil, invalid("give the image to deploy")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deploy(a, project, req)
}

// deploy does the work of Deploy. The caller holds s.mu.
func (s *Service) deploy(a Actor, project string, req DeployRequest) (*Deployment, error) {
	if s.state.Projects[project] == nil {
		return nil, notFound("project", project)
	}
	key := project + "/" + req.Environment
	if s.busy[key] {
		return nil, conflict("a deployment of %s is running already", key)
	}
	previous := s.active(project, req.Environment)

	spec := req.Spec
	current := Spec{}
	if previous != nil && !req.UseSpecAsIs {
		current = previous.Spec
	}
	spec = s.completeSpec(spec, current)
	if err := spec.validate(); err != nil {
		return nil, err
	}
	if err := s.checkProvider(spec, previous); err != nil {
		return nil, err
	}
	// "shop" in "eu" and "shop-eu" in production would share an address.
	name := subdomain(project, req.Environment)
	for _, d := range s.state.Deployments {
		if (d.Status == DeployActive || d.Status == DeployRunning) && d.ProjectID != project && subdomain(d.ProjectID, d.Environment) == name {
			return nil, conflict("%s/%s is already published as %q", d.ProjectID, d.Environment, name)
		}
	}

	version := 1
	for _, d := range s.state.Deployments {
		if d.ProjectID == project && d.Environment == req.Environment && d.Version >= version {
			version = d.Version + 1
		}
	}
	d := &Deployment{
		ID: newID(), ProjectID: project, Environment: req.Environment, Version: version,
		Image: req.Image, Spec: spec, Status: DeployRunning, DeployedBy: a.UserID,
		RunID: req.runID, RollbackOf: req.rollbackOf, ExpiresAt: req.expiresAt,
		Replicas: []strategy.Replica{}, Health: Health{Status: HealthUnknown}, StartedAt: time.Now(),
	}
	target, missing, err := s.target(d)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		return nil, invalid("the variables %s are used in deploy.env but not set for %s", strings.Join(missing, ", "), d.Environment)
	}
	s.state.Deployments = append(s.state.Deployments, d)
	s.busy[key] = true
	kind, text := activity.EventDeployStarted, "started the deployment of %s to %s as v%d"
	if d.RollbackOf != "" {
		kind, text = activity.EventRollbackTriggered, "started to go back to %s in %s as v%d"
	}
	s.record(kind, a.UserID, project, fmt.Sprintf(text, d.Image, d.Environment, d.Version))
	s.save()
	if s.saveErr != nil {
		// Without a record the containers would be lost after a restart.
		delete(s.busy, key)
		s.state.Deployments = s.state.Deployments[:len(s.state.Deployments)-1]
		return nil, s.saveErr
	}

	s.work.Add(1)
	go func() {
		defer s.work.Done()
		s.rollOut(d, previous, target)
	}()
	return d.clone(), nil
}

func (s *Service) checkProvider(spec Spec, previous *Deployment) error {
	switch spec.Provider {
	case "docker":
		if s.onDocker == nil {
			return invalid("this server has no connection to Docker")
		}
		if spec.Strategy == "canary" && previous != nil && s.proxy == nil {
			return invalid("canary needs the NexusOps proxy, which splits the traffic")
		}
	case "kubernetes":
		if s.onK8s == nil {
			return invalid("this server has no connection to Kubernetes")
		}
		if spec.Strategy != "rolling" {
			return invalid("on Kubernetes only the strategy rolling is available")
		}
	default:
		return invalid("unknown provider %q", spec.Provider)
	}
	if previous != nil && previous.Spec.Provider != spec.Provider {
		return conflict("the environment runs on %s; stop it before moving it to %s", previous.Spec.Provider, spec.Provider)
	}
	return nil
}

func (d *Deployment) clone() *Deployment {
	cp := *d
	cp.Replicas = append([]strategy.Replica{}, d.Replicas...)
	return &cp
}

// rollOut replaces previous by d and writes down the result.
func (s *Service) rollOut(d, previous *Deployment, target *strategy.DeployTarget) {
	var replicas []strategy.Replica
	var err error
	if d.Spec.Provider == "kubernetes" {
		err = s.rollOutOnK8s(d, previous, target)
	} else {
		replicas, err = s.rollOutOnDocker(d, previous, target)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	d.FinishedAt = &now
	seconds := now.Sub(d.StartedAt).Seconds()
	// With this error the new version is all that is left to serve.
	halfway := errors.Is(err, strategy.ErrOnlyNewServes)
	if err != nil {
		d.Error = err.Error()
		s.logf("deployment %s of %s/%s failed after %.0fs: %v", d.ID, d.ProjectID, d.Environment, seconds, err)
	}
	if err != nil && !halfway {
		d.Status = DeployFailed
		if previous != nil {
			previous.Replicas = replicas // some may have been started again
			s.watch(previous)
		}
		s.record(activity.EventDeployFailed, d.DeployedBy, d.ProjectID, fmt.Sprintf("deployment of v%d to %s failed: %s", d.Version, d.Environment, firstLine(d.Error)))
	} else {
		if previous != nil {
			previous.Status, previous.Replicas, previous.Interrupted = DeploySuperseded, []strategy.Replica{}, false
		}
		d.Status, d.Replicas = DeployActive, replicas
		d.URL = s.url(d)
		d.Health = Health{Status: HealthHealthy, Ready: d.Spec.Replicas, CheckedAt: &now}
		s.watch(d)
		kind, text := activity.EventDeployCompleted, "deployed v%d to %s"
		if d.RollbackOf != "" {
			kind, text = activity.EventRollbackCompleted, "rolled back with v%d in %s"
		}
		if halfway {
			d.Health = Health{Status: HealthDegraded, Ready: len(replicas), CheckedAt: &now}
			kind, text = activity.EventDeployFailed, "deployment of v%d to %s failed half way, but the old version could not be started again"
		}
		s.record(kind, d.DeployedBy, d.ProjectID, fmt.Sprintf(text, d.Version, d.Environment))
	}
	s.notifyDeployment(d)
	s.Metrics.SetDeploymentStatus(d.ProjectID, d.Environment, map[bool]string{true: "running", false: "failed"}[d.Status == DeployActive])
	s.countActive()
	s.release(d.ProjectID, d.Environment)
	s.save()
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// countActive brings the metrics up to date after something was started or
// removed. The caller holds s.mu.
func (s *Service) countActive() {
	n := 0
	inUse := map[string]bool{}
	for _, d := range s.state.Deployments {
		if d.Status == DeployActive {
			n++
		}
		for _, r := range d.Replicas {
			inUse[r.Name] = true
		}
	}
	s.Metrics.SetActiveDeployments(float64(n))
	s.Metrics.KeepContainers(inUse)
}

// url is the address of a deployment. Without a domain it is the address of the
// first replica, which changes with every version.
func (s *Service) url(d *Deployment) string {
	if s.cfg.BaseDomain != "" && (s.proxy != nil || d.Spec.Provider == "kubernetes") {
		return s.cfg.BaseScheme + "://" + subdomain(d.ProjectID, d.Environment) + "." + s.cfg.BaseDomain
	}
	if d.Spec.Provider == "kubernetes" {
		return "http://" + s.onK8s.Address(subdomain(d.ProjectID, d.Environment), d.Spec.Port)
	}
	if len(d.Replicas) > 0 {
		return "http://" + d.Replicas[0].Address
	}
	return ""
}

func (s *Service) rollOutOnDocker(d, previous *Deployment, target *strategy.DeployTarget) ([]strategy.Replica, error) {
	var running *strategy.Running
	var missing []string
	if previous != nil {
		// The new version may use other variables than the old one, which is only
		// started again when something fails.
		old, notSet, err := s.target(previous)
		if err != nil {
			return previous.Replicas, err
		}
		running, missing = &strategy.Running{Target: old, Replicas: previous.Replicas}, notSet
	}
	how, err := strategy.New(d.Spec.Strategy)
	if err != nil {
		return nil, err
	}
	if canary, ok := how.(*strategy.Canary); ok {
		canary.Interval = s.cfg.CanaryInterval
	}
	replicas, err := how.Execute(s.ctx, s.onDocker.Infra(s.router(d)), running, target)
	if err != nil && len(missing) > 0 && !errors.Is(err, strategy.ErrOnlyNewServes) && !sameReplicas(replicas, running.Replicas) {
		err = errors.Join(err, fmt.Errorf("the previous version was started again without the variables %s, which are not set any more", strings.Join(missing, ", ")))
	}
	return replicas, err
}

// sameReplicas reports whether two lists name the same containers. Their
// addresses may differ.
func sameReplicas(a, b []strategy.Replica) bool {
	return slices.EqualFunc(a, b, func(x, y strategy.Replica) bool { return x.ID == y.ID })
}

// router returns the function that switches the traffic of an environment.
func (s *Service) router(d *Deployment) func(context.Context, []strategy.Backend) error {
	name := subdomain(d.ProjectID, d.Environment)
	return func(ctx context.Context, backends []strategy.Backend) error {
		if s.proxy == nil {
			return nil
		}
		s.routeMu.Lock()
		defer s.routeMu.Unlock()
		route := Route{Subdomain: name, ProjectID: d.ProjectID, Environment: d.Environment, Backends: backends}
		if err := s.proxy.Set(ctx, route); err != nil {
			return err
		}
		s.mu.Lock()
		s.routes[name] = route
		s.mu.Unlock()
		return nil
	}
}

func (s *Service) rollOutOnK8s(d, previous *Deployment, target *strategy.DeployTarget) error {
	name := subdomain(d.ProjectID, d.Environment)
	host := ""
	if s.cfg.BaseDomain != "" {
		host = name + "." + s.cfg.BaseDomain
	}
	err := s.onK8s.Deploy(s.ctx, target, k8sdeploy.Resources{CPU: d.Spec.CPU, Memory: d.Spec.Memory}, host)
	if err == nil {
		return nil
	}
	// The old pods still serve; put the old version back so they stay.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), 2*time.Minute)
	defer cancel()
	if previous == nil {
		return errors.Join(err, s.onK8s.Delete(ctx, name))
	}
	old, missing, oldErr := s.target(previous)
	if len(missing) > 0 {
		oldErr = fmt.Errorf("the variables %s are not set any more", strings.Join(missing, ", "))
	}
	if oldErr == nil {
		oldErr = s.onK8s.Deploy(ctx, old, k8sdeploy.Resources{CPU: previous.Spec.CPU, Memory: previous.Spec.Memory}, host)
	}
	if oldErr != nil {
		return errors.Join(err, fmt.Errorf("the previous version could not be restored: %w", oldErr))
	}
	return err
}

// Rollback deploys the image and the settings of an earlier version again.
// version 0 means the last one that worked before the current one.
func (s *Service) Rollback(a Actor, project, environment string, version int) (*Deployment, error) {
	if environment == "" {
		environment = "production"
	}
	s.mu.Lock()
	current := s.active(project, environment)
	var wanted *Deployment
	for i := len(s.state.Deployments) - 1; i >= 0 && wanted == nil; i-- {
		d := s.state.Deployments[i]
		if d.ProjectID != project || d.Environment != environment {
			continue
		}
		worked := d.Status == DeploySuperseded || d.Status == DeployStopped
		if version > 0 && d.Version == version && worked {
			wanted = d.clone()
		}
		// Going back twice must not bring the version back that one has left.
		if version == 0 && worked && (current == nil || (d.Version < current.Version && d.Image != current.Image && !s.leftBy(current, d))) {
			wanted = d.clone()
		}
	}
	s.mu.Unlock()
	if wanted == nil {
		if version > 0 {
			return nil, notFound("version that has worked", "v"+strconv.Itoa(version))
		}
		return nil, conflict("there is no earlier version of %s/%s to go back to", project, environment)
	}
	return s.Deploy(a, project, DeployRequest{
		Environment: environment, Image: wanted.Image, Spec: wanted.Spec, UseSpecAsIs: true, rollbackOf: wanted.ID,
	})
}

// leftBy reports whether current is a rollback that happened because d, or
// something newer than the version it went back to, was not wanted.
func (s *Service) leftBy(current, d *Deployment) bool {
	if current.RollbackOf == "" {
		return false
	}
	for _, origin := range s.state.Deployments {
		if origin.ID == current.RollbackOf {
			return d.Version > origin.Version
		}
	}
	return false
}

// Scale changes the number of replicas of the running version.
func (s *Service) Scale(ctx context.Context, a Actor, project, environment string, replicas int) (*Deployment, error) {
	if replicas < 1 || replicas > maxReplicas {
		return nil, invalid("replicas must be between 1 and %d", maxReplicas)
	}
	s.mu.Lock()
	key := project + "/" + environment
	d := s.active(project, environment)
	if d == nil {
		s.mu.Unlock()
		return nil, notFound("running deployment", key)
	}
	if s.busy[key] {
		s.mu.Unlock()
		return nil, conflict("a deployment of %s is running", key)
	}
	s.busy[key] = true
	have := append([]strategy.Replica{}, d.Replicas...)
	s.mu.Unlock()

	var err error
	if d.Spec.Provider == "kubernetes" {
		err = s.onK8s.Scale(ctx, subdomain(project, environment), replicas)
	} else {
		have, _, err = s.scaleOnDocker(ctx, d, have, replicas)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.release(project, environment)
	if err != nil {
		return nil, err
	}
	d.Spec.Replicas, d.Replicas = replicas, have
	s.watch(d)
	s.countActive()
	s.record("deploy.scaled", a.UserID, project, fmt.Sprintf("set %s to %d replicas", environment, replicas))
	s.save()
	return d.clone(), s.saveErr
}

// scaleOnDocker returns as many replicas of a deployment as wanted, all of them
// running: those of before, except that stopped ones are started again and missing
// ones are replaced. changed is false when there was nothing to do.
func (s *Service) scaleOnDocker(ctx context.Context, d *Deployment, before []strategy.Replica, replicas int) (all []strategy.Replica, changed bool, err error) {
	if s.onDocker == nil {
		return nil, false, invalid("this server has no connection to Docker")
	}
	target, missing, err := s.target(d)
	if err != nil {
		return nil, false, err
	}
	var have []strategy.Replica
	for _, r := range before {
		r, ended, gone, err := s.onDocker.Revive(ctx, r, d.Spec.Port)
		if err != nil && !gone {
			return nil, false, err
		}
		if err != nil {
			s.logf("replica %s is replaced: %v", r.Name, err)
		}
		changed = changed || ended || gone
		if gone {
			continue
		}
		if ended {
			if err := s.onDocker.WaitHealthy(ctx, target, r); err != nil {
				s.logf("replica %s was started again, but: %v", r.Name, err)
			}
		}
		have = append(have, r)
	}
	if !changed && len(have) == replicas {
		return have, false, nil
	}
	infra := s.onDocker.Infra(s.router(d))
	route := func(set []strategy.Replica) error {
		backends := make([]strategy.Backend, 0, len(set))
		for _, r := range set {
			backends = append(backends, strategy.Backend{Address: r.Address, Weight: 1})
		}
		return infra.Route(ctx, backends)
	}

	if replicas < len(have) {
		if err := route(have[:replicas]); err != nil {
			return nil, false, err
		}
		if err := strategy.StopAll(ctx, infra, have[replicas:]); err != nil {
			s.logf("%v", err) // the next check tries again
		}
		return have[:replicas], true, nil
	}

	if len(missing) > 0 && len(have) < replicas {
		return nil, false, invalid("the running version uses the variables %s, which are not set for %s any more; deploy a version without them or set them again", strings.Join(missing, ", "), d.Environment)
	}
	names := map[string]bool{}
	for _, r := range have {
		names[r.Name] = true
	}
	var added []strategy.Replica
	undo := func(err error) ([]strategy.Replica, bool, error) {
		return nil, false, errors.Join(err, strategy.StopAll(ctx, infra, added))
	}
	for index := 0; len(have)+len(added) < replicas; index++ {
		if names[fmt.Sprintf("%s-%d", target.Name, index+1)] {
			continue
		}
		r, err := infra.Start(ctx, target, index)
		if err != nil {
			return undo(err)
		}
		added = append(added, r)
		if err := infra.WaitHealthy(ctx, target, r); err != nil {
			return undo(fmt.Errorf("replica %s is not healthy: %w", r.Name, err))
		}
	}
	all = append(have, added...)
	if err := route(all); err != nil {
		return undo(err)
	}
	return all, true, nil
}

// StopEnvironment removes the running version of an environment and its route.
func (s *Service) StopEnvironment(ctx context.Context, a Actor, project, environment string) error {
	s.mu.Lock()
	key := project + "/" + environment
	d := s.active(project, environment)
	if d == nil {
		s.mu.Unlock()
		return notFound("running deployment", key)
	}
	if s.busy[key] {
		s.mu.Unlock()
		return conflict("a deployment of %s is running", key)
	}
	s.busy[key] = true
	name := subdomain(project, environment)
	delete(s.routes, name)
	replicas := append([]strategy.Replica{}, d.Replicas...)
	s.mu.Unlock()

	var err error
	if d.Spec.Provider == "kubernetes" {
		err = s.onK8s.Delete(ctx, name)
	} else if s.onDocker == nil {
		err = invalid("this server has no connection to Docker")
	} else {
		if s.proxy != nil {
			s.routeMu.Lock()
			if routeErr := s.proxy.Remove(ctx, name); routeErr != nil {
				s.logf("route %s: %v", name, routeErr) // the next full update removes it
			}
			s.routeMu.Unlock()
		}
		err = strategy.StopAll(ctx, s.onDocker, replicas)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.release(project, environment)
	if err != nil {
		return err
	}
	d.Status, d.Replicas, d.Health = DeployStopped, []strategy.Replica{}, Health{Status: HealthUnknown}
	s.unwatch(d)
	s.record("deploy.stopped", a.UserID, project, "stopped "+environment)
	s.Metrics.SetDeploymentStatus(project, environment, "stopped")
	s.countActive()
	s.save()
	return s.saveErr
}

// Promote deploys the image that runs in one environment to another one.
func (s *Service) Promote(a Actor, project, from, to string) (*Deployment, error) {
	if from == to {
		return nil, invalid("choose two different environments")
	}
	s.mu.Lock()
	d := s.active(project, from)
	if d != nil {
		d = d.clone()
	}
	s.mu.Unlock()
	if d == nil {
		return nil, notFound("running deployment", project+"/"+from)
	}
	return s.Deploy(a, project, DeployRequest{Environment: to, Image: d.Image, Spec: d.Spec, UseSpecAsIs: true, runID: d.RunID})
}

// Deployment returns one deployment.
func (s *Service) Deployment(id string) (*Deployment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.state.Deployments {
		if d.ID == id {
			return d.clone(), nil
		}
	}
	return nil, notFound("deployment", id)
}

// Deployments returns the deployments the actor may read, newest first. Empty
// filters match everything. The limit is for those that are over: what runs is
// always in the list.
func (s *Service) Deployments(a Actor, project, environment string, limit int) []*Deployment {
	if limit <= 0 {
		limit = 100
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list := []*Deployment{}
	for i := len(s.state.Deployments) - 1; i >= 0; i-- {
		d := s.state.Deployments[i]
		if len(list) >= limit && d.Status != DeployActive && d.Status != DeployRunning {
			continue
		}
		if (project == "" || d.ProjectID == project) && (environment == "" || d.Environment == environment) &&
			s.allowed(a, d.ProjectID, role.ProjectRead) {
			list = append(list, d.clone())
		}
	}
	return list
}

// Status returns the newest deployment of an environment and the one that is
// serving, which differ during a rollout and after a failed one.
func (s *Service) Status(project, environment string) (latest, active *Deployment, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.state.Deployments) - 1; i >= 0 && latest == nil; i-- {
		if d := s.state.Deployments[i]; d.ProjectID == project && d.Environment == environment {
			latest = d.clone()
		}
	}
	if latest == nil {
		return nil, nil, notFound("deployment", project+"/"+environment)
	}
	if d := s.active(project, environment); d != nil {
		active = d.clone()
	}
	return latest, active, nil
}
