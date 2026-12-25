package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kasidit-wansudon/nexusops/internal/pipeline/artifact"
	pipelinelog "github.com/kasidit-wansudon/nexusops/internal/pipeline/log"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/parser"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/runner"
	projectconfig "github.com/kasidit-wansudon/nexusops/internal/project/config"
	projectgit "github.com/kasidit-wansudon/nexusops/internal/project/git"
	"github.com/kasidit-wansudon/nexusops/internal/team/activity"
	"github.com/kasidit-wansudon/nexusops/internal/team/role"
)

// RunRequest asks for a pipeline run.
type RunRequest struct {
	Branch string `json:"branch"`
	Commit string `json:"commit"`
	Config string `json:"config"` // a pipeline file to use instead of the one in the repository

	event        string
	pullRequest  int
	targetBranch string
}

// TriggerRun queues a run of the pipeline of a project.
func (s *Service) TriggerRun(a Actor, project string, req RunRequest) (*Run, error) {
	if s.exec == nil {
		return nil, invalid("this server has neither Docker nor a runner, so it cannot run pipelines")
	}
	if strings.HasPrefix(req.Branch, "-") || strings.HasPrefix(req.Commit, "-") {
		return nil, invalid("invalid branch or commit")
	}
	if req.Config != "" {
		p, err := parser.ParsePipeline([]byte(req.Config))
		if err != nil {
			return nil, invalid("%v", err)
		}
		if errs := parser.Validate(p); len(errs) > 0 {
			return nil, invalid("%v", errs[0])
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.state.Projects[project]
	if p == nil {
		return nil, notFound("project", project)
	}
	if req.Branch == "" {
		req.Branch = p.Branch
	}
	event := req.event
	if event == "" {
		event = "manual"
	}
	number := 1
	for _, r := range s.state.Runs {
		if r.ProjectID == project && r.Number >= number {
			number = r.Number + 1
		}
	}
	r := &Run{
		ID: newID(), ProjectID: project, Number: number, Status: StatusQueued, Event: event,
		PullRequest: req.pullRequest, TargetBranch: req.targetBranch, Branch: req.Branch, Commit: req.Commit,
		Config: req.Config, OwnConfig: req.Config != "", TriggeredBy: a.UserID,
		Steps: []runner.StepResult{}, CreatedAt: time.Now(),
	}
	s.state.Runs = append(s.state.Runs, r)
	s.record(activity.EventPipelineTriggered, a.UserID, project, fmt.Sprintf("started pipeline #%d on %s", number, r.Branch))
	s.save()

	job := runner.Job{
		ID: r.ID, Project: project, Repository: p.Repository, Branch: r.Branch, Commit: r.Commit, Config: r.Config,
		Event: req.event, TargetBranch: r.TargetBranch, DefaultBranch: p.Branch,
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.cancels[r.ID] = cancel
	s.work.Add(1)
	go func() {
		defer s.work.Done()
		defer cancel()
		s.execute(ctx, r, job)
	}()
	return r.clone(), s.saveErr
}

func (r *Run) clone() *Run {
	cp := *r
	cp.Steps = append([]runner.StepResult{}, r.Steps...)
	return &cp
}

// buildEnvironment is the environment whose variables pipelines get.
const buildEnvironment = "build"

func (s *Service) execute(ctx context.Context, r *Run, job runner.Job) {
	result := &runner.PipelineResult{Status: runner.StatusCancelled, Commit: r.Commit}
	select {
	case s.slot <- struct{}{}:
		vars, err := s.vars.Export(job.Project, buildEnvironment)
		if err != nil {
			result = &runner.PipelineResult{Status: runner.StatusFailed, Error: err.Error()}
		} else {
			job.Env = vars
			s.mu.Lock()
			now := time.Now()
			r.Status, r.StartedAt = runner.StatusRunning, &now
			s.publish(r.ProjectID, "pipeline.started")
			s.mu.Unlock()
			result = s.exec.Execute(ctx, job, func(step runner.StepResult) { s.stepChanged(r, step) })
		}
		<-s.slot
	case <-ctx.Done():
	}
	s.keepLog(r.ID)

	s.mu.Lock()
	now := time.Now()
	r.FinishedAt = &now
	r.Status, r.Error, r.Image = result.Status, result.Error, result.Image
	r.Commit, r.CommitMessage = result.Commit, result.CommitMessage
	if len(result.Steps) > 0 {
		r.Steps = result.Steps
	}
	if result.Config != "" {
		r.Config = result.Config
	}
	delete(s.cancels, r.ID)
	started := r.CreatedAt
	if r.StartedAt != nil {
		started = *r.StartedAt
	}
	s.Metrics.RecordBuild(r.ProjectID, r.Status, now.Sub(started).Seconds())
	kind := activity.EventPipelineCompleted
	if r.Status == runner.StatusFailed {
		kind = activity.EventPipelineFailed
	}
	s.record(kind, r.TriggeredBy, r.ProjectID, fmt.Sprintf("pipeline #%d: %s", r.Number, r.Status))
	s.notifyRun(r)
	s.save()
	run := r.clone()
	s.mu.Unlock()

	if run.Status == runner.StatusSuccess && run.Image != "" {
		s.deployBuild(r, run)
	}
}

// waitingBuild is an image that is deployed as soon as the environment is free.
type waitingBuild struct {
	run *Run
	req DeployRequest
}

const (
	notDeployed = "the image was built but not deployed: "
	outdated    = notDeployed + "a newer build of %s came first"
)

// deployBuild deploys the image of a successful run when deploy.on_success asks
// for it: runs of the default branch go to that environment, pull requests get a
// preview environment of their own. Whatever the order in which runs end, the
// newest one is what stays.
func (s *Service) deployBuild(live, run *Run) {
	cfg, err := projectconfig.Parse([]byte(run.Config))
	if err != nil || cfg.Deploy.OnSuccess == "" {
		return
	}
	project, err := s.Project(run.ProjectID)
	if err != nil {
		return
	}
	req := DeployRequest{Image: run.Image, Spec: SpecFromConfig(cfg.Deploy), UseSpecAsIs: true, runID: run.ID}
	switch {
	case run.PullRequest > 0:
		req.Environment = previewEnvironment(run.PullRequest)
		expires := time.Now().Add(s.cfg.PreviewTTL)
		req.expiresAt = &expires
	case run.Branch == project.Branch:
		req.Environment = cfg.Deploy.OnSuccess
	default:
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	key := run.ProjectID + "/" + req.Environment
	before := s.waiting[key]
	switch {
	case live.closed:
		live.Error = notDeployed + "the pull request is closed"
	case s.newerBuild(live, req.Environment) || (before != nil && before.run.Number > live.Number):
		live.Error = fmt.Sprintf(outdated, req.Environment)
	case s.busy[key]:
		if before != nil {
			before.run.WaitsFor, before.run.Error = "", fmt.Sprintf(outdated, req.Environment)
		}
		s.waiting[key] = &waitingBuild{live, req}
		live.WaitsFor = req.Environment
	default:
		s.startBuild(&waitingBuild{live, req})
	}
	s.save()
}

// newerBuild reports whether an environment has got the image of a later run
// already. The caller holds s.mu.
func (s *Service) newerBuild(run *Run, environment string) bool {
	numbers := map[string]int{}
	for _, r := range s.state.Runs {
		numbers[r.ID] = r.Number
	}
	for _, d := range s.state.Deployments {
		if d.ProjectID == run.ProjectID && d.Environment == environment && d.Status != DeployFailed && numbers[d.RunID] > run.Number {
			return true
		}
	}
	return false
}

// startBuild deploys the image of a run. The caller holds s.mu and saves.
func (s *Service) startBuild(b *waitingBuild) {
	run := b.run
	run.WaitsFor = ""
	d, err := s.deploy(Actor{UserID: run.TriggeredBy}, run.ProjectID, b.req)
	if err == nil {
		run.DeploymentID = d.ID
		return
	}
	run.Error = notDeployed + err.Error()
	s.record(activity.EventDeployFailed, run.TriggeredBy, run.ProjectID, fmt.Sprintf("pipeline #%d: %s", run.Number, run.Error))
	s.notifyDeployFailure(run.ProjectID, b.req.Environment, fmt.Sprintf("of pipeline #%d", run.Number), err.Error())
}

// release ends the work on an environment and goes on with what has waited for
// it. The caller holds s.mu.
func (s *Service) release(project, environment string) {
	key := project + "/" + environment
	delete(s.busy, key)
	if s.ctx.Err() != nil {
		return // the server stops; the next start marks what has waited
	}
	next, closing := s.waiting[key], s.closing[key]
	delete(s.waiting, key)
	delete(s.closing, key)
	if next != nil {
		defer s.save()
	}
	if next != nil && !next.run.closed {
		s.startBuild(next)
		return
	}
	if next != nil {
		next.run.WaitsFor, next.run.Error = "", notDeployed+"the pull request is closed"
	}
	if closing {
		s.work.Add(1)
		go func() {
			defer s.work.Done()
			s.stopPreview(s.ctx, project, environment)
		}()
	}
}

// closePreview ends everything that belongs to a pull request: its pipeline
// runs, a rollout that is going on and the environment. Runs that are started
// later, because it was opened again, are not concerned.
func (s *Service) closePreview(project string, pullRequest int) {
	environment := previewEnvironment(pullRequest)
	s.mu.Lock()
	for _, r := range s.state.Runs {
		if r.ProjectID == project && r.PullRequest == pullRequest {
			r.closed = true
			if cancel := s.cancels[r.ID]; cancel != nil {
				cancel()
			}
		}
	}
	busy := s.busy[project+"/"+environment]
	if busy {
		s.closing[project+"/"+environment] = true
	}
	s.mu.Unlock()
	if !busy {
		ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
		defer cancel()
		s.stopPreview(ctx, project, environment)
	}
}

func (s *Service) stopPreview(ctx context.Context, project, environment string) {
	err := s.StopEnvironment(ctx, Actor{UserID: "webhook"}, project, environment)
	if err != nil && !errors.Is(err, ErrNotFound) { // not every pull request has a preview
		s.logf("preview %s of %s: %v", environment, project, err)
	}
}

func previewEnvironment(pullRequest int) string { return fmt.Sprintf("pr-%d", pullRequest) }

func (s *Service) stepChanged(r *Run, step runner.StepResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range r.Steps {
		if r.Steps[i].StageName == step.StageName && r.Steps[i].StepName == step.StepName {
			r.Steps[i] = step
			s.publish(r.ProjectID, "pipeline.step")
			return
		}
	}
	r.Steps = append(r.Steps, step)
	s.publish(r.ProjectID, "pipeline.step")
}

func (s *Service) logPath(run string) string {
	return filepath.Join(s.cfg.DataDir, "logs", filepath.Base(run)+".json")
}

// keepLog moves the output of a finished run from memory to a file.
func (s *Service) keepLog(run string) {
	lines, end := s.RunLogs.LogsFrom(run, 0)
	if len(lines) == 0 {
		return
	}
	data, err := json.Marshal(lines)
	if err == nil {
		err = os.WriteFile(s.logPath(run), data, 0o600)
	}
	if err != nil {
		s.logf("log of run %s: %v", run, err)
		return
	}
	// Whoever is reading it now goes on at the same line in the file.
	if lost := end - len(lines); lost > 0 {
		s.mu.Lock()
		s.logStart[run] = lost
		s.mu.Unlock()
	}
	s.RunLogs.Flush(run)
}

// RunLog returns the output of a run, optionally of one step only.
func (s *Service) RunLog(run, step string) []*pipelinelog.LogEntry {
	lines, _ := s.RunLogFrom(run, 0)
	out := make([]*pipelinelog.LogEntry, 0, len(lines))
	for _, l := range lines {
		if step == "" || l.StepName == step {
			out = append(out, l)
		}
	}
	return out
}

// RunLogFrom returns the output of a run from a line on, and the number of the
// line that comes next. Lines that were dropped because there are too many are
// counted but left out.
func (s *Service) RunLogFrom(run string, from int) (lines []*pipelinelog.LogEntry, next int) {
	if lines, next = s.RunLogs.LogsFrom(run, from); next > 0 {
		return lines, next
	}
	data, err := os.ReadFile(s.logPath(run))
	if err != nil || json.Unmarshal(data, &lines) != nil {
		return nil, from
	}
	s.mu.Lock()
	start := s.logStart[run]
	s.mu.Unlock()
	next = start + len(lines)
	return lines[min(max(from-start, 0), len(lines)):], next
}

// Run returns one pipeline run.
func (s *Service) Run(id string) (*Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.state.Runs {
		if r.ID == id {
			return r.clone(), nil
		}
	}
	return nil, notFound("pipeline run", id)
}

// Runs returns the runs the actor may read, newest first.
func (s *Service) Runs(a Actor, project string, limit int) []*Run {
	if limit <= 0 {
		limit = 100
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list := []*Run{}
	for i := len(s.state.Runs) - 1; i >= 0 && len(list) < limit; i-- {
		r := s.state.Runs[i]
		if (project == "" || r.ProjectID == project) && s.allowed(a, r.ProjectID, role.ProjectRead) {
			cp := r.clone()
			cp.Config = "" // only shown for a single run
			list = append(list, cp)
		}
	}
	return list
}

// CancelRun stops a run that has not ended.
func (s *Service) CancelRun(id string) (*Run, error) {
	r, err := s.Run(id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	cancel := s.cancels[id]
	s.mu.Unlock()
	if cancel == nil {
		return nil, conflict("the run has ended already")
	}
	cancel()
	return r, nil
}

// RetryRun starts a new run for the same commit.
func (s *Service) RetryRun(a Actor, id string) (*Run, error) {
	r, err := s.Run(id)
	if err != nil {
		return nil, err
	}
	if !r.Ended() {
		return nil, conflict("the run has not ended yet")
	}
	req := RunRequest{Branch: r.Branch, Commit: r.Commit, pullRequest: r.PullRequest, targetBranch: r.TargetBranch}
	if r.OwnConfig {
		req.Config = r.Config
	}
	return s.TriggerRun(a, r.ProjectID, req)
}

// Artifacts lists what a run has saved.
func (s *Service) Artifacts(ctx context.Context, run string) ([]*artifact.Artifact, error) {
	if s.exec == nil {
		return []*artifact.Artifact{}, nil
	}
	list, err := s.exec.Artifacts(ctx, run)
	if list == nil {
		list = []*artifact.Artifact{}
	}
	return list, err
}

// OpenArtifact opens an artifact that belongs to the run.
func (s *Service) OpenArtifact(ctx context.Context, run, id string) (io.ReadCloser, *artifact.Artifact, error) {
	list, err := s.Artifacts(ctx, run)
	if err != nil {
		return nil, nil, err
	}
	for _, a := range list {
		if a.ID == id {
			rc, err := s.exec.OpenArtifact(ctx, id)
			return rc, a, err
		}
	}
	return nil, nil, notFound("artifact", id)
}

// Webhook reacts to a push or a pull request. Projects are found by their
// repository.
func (s *Service) Webhook(host string, e *projectgit.WebhookEvent) {
	actor := Actor{UserID: "webhook"}
	for _, project := range s.projectsOf(host, e.Repository) {
		req := RunRequest{Branch: e.Branch, Commit: e.CommitHash}
		if e.PullRequest == nil {
			if e.Branch == "" || strings.HasPrefix(e.Branch, "refs/") || strings.Trim(e.CommitHash, "0") == "" {
				continue // a tag, or a branch that was deleted
			}
			req.event = "push"
		} else {
			pr := e.PullRequest
			switch pr.Action {
			case "closed", "close", "merge":
				s.closePreview(project, pr.Number)
				continue
			case "opened", "synchronize", "reopened", "open", "reopen", "update":
			default:
				continue
			}
			if pr.Fork {
				s.mu.Lock()
				s.record("pipeline.refused", actor.UserID, project, fmt.Sprintf("pull request %d comes from a fork and is not built", pr.Number))
				s.save()
				s.mu.Unlock()
				continue
			}
			req.event, req.pullRequest, req.targetBranch = "pull_request", pr.Number, pr.TargetBranch
		}
		if _, err := s.TriggerRun(actor, project, req); err != nil {
			s.logf("webhook for %s: %v", project, err)
		}
	}
}

// projectsOf finds the projects whose repository is "owner/name" on a host.
func (s *Service) projectsOf(host, repository string) []string {
	want := strings.ToLower(host + "/" + repository)
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for _, p := range s.state.Projects {
		if normalizeRepository(p.Repository) == want {
			ids = append(ids, p.ID)
		}
	}
	return ids
}

// normalizeRepository turns the ways to write a clone address into
// "host/owner/name".
func normalizeRepository(address string) string {
	r := strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(address, "/"), ".git"))
	if _, rest, ok := strings.Cut(r, "://"); ok {
		r = rest
	} else {
		r = strings.Replace(r, ":", "/", 1) // git@host:owner/name
	}
	if at := strings.LastIndex(r, "@"); at >= 0 {
		r = r[at+1:]
	}
	return r
}
