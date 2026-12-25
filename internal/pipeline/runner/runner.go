// Package runner executes pipelines. Every step runs in its own Docker
// container; the steps of one run share a volume that holds the checked-out
// repository and is mounted at /workspace.
package runner

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kasidit-wansudon/nexusops/internal/pipeline/artifact"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/cache"
	logpkg "github.com/kasidit-wansudon/nexusops/internal/pipeline/log"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/parser"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/docker"
	projectconfig "github.com/kasidit-wansudon/nexusops/internal/project/config"
)

// Status constants for step and pipeline results.
const (
	StatusPending   = "pending"
	StatusRunning   = "running"
	StatusSuccess   = "success"
	StatusFailed    = "failed"
	StatusSkipped   = "skipped"
	StatusCancelled = "cancelled"
)

const (
	workspace  = "/workspace"
	gitImage   = "alpine/git:latest"
	configFile = "nexusops.yaml"

	// StepCheckout and StepImage are the names of the steps that the runner
	// adds before and after the steps of the pipeline file.
	StepCheckout = "checkout"
	StepImage    = "build-image"

	maxCopiedFile = 16 << 20
)

// Job describes one pipeline run.
type Job struct {
	ID         string            `json:"id"`
	Project    string            `json:"project"`
	Repository string            `json:"repository"` // clone URL; empty runs the steps in an empty workspace
	Branch     string            `json:"branch"`
	Commit     string            `json:"commit"` // optional, defaults to the head of the branch
	Config     string            `json:"config"` // optional, defaults to nexusops.yaml of the repository
	Env        map[string]string `json:"env"`

	// Event is what started the run: "push", "pull_request" or "" for a person.
	// Runs that were not started by a person only go ahead when the trigger in
	// the pipeline file allows it. TargetBranch is the branch a pull request goes
	// to, DefaultBranch the one that is built when the file names no branches.
	Event         string `json:"event"`
	TargetBranch  string `json:"target_branch"`
	DefaultBranch string `json:"default_branch"`
}

// errNotTriggered ends a run that the pipeline file does not want.
var errNotTriggered = errors.New("the trigger of the pipeline file does not include this event")

// StepResult captures the outcome of executing a single pipeline step.
type StepResult struct {
	StageName string        `json:"stage_name"`
	StepName  string        `json:"step_name"`
	Status    string        `json:"status"`
	StartTime time.Time     `json:"start_time"`
	EndTime   time.Time     `json:"end_time"`
	ExitCode  int           `json:"exit_code"`
	Error     string        `json:"error,omitempty"`
	Duration  time.Duration `json:"duration"`
}

// PipelineResult captures the outcome of an entire pipeline execution.
type PipelineResult struct {
	PipelineID    string        `json:"pipeline_id"`
	Status        string        `json:"status"`
	Error         string        `json:"error,omitempty"`
	Commit        string        `json:"commit,omitempty"`
	CommitMessage string        `json:"commit_message,omitempty"`
	Config        string        `json:"config,omitempty"` // the pipeline file that was used
	Image         string        `json:"image,omitempty"`  // the image that was built, if any
	Steps         []StepResult  `json:"steps"`
	StartTime     time.Time     `json:"start_time"`
	EndTime       time.Time     `json:"end_time"`
	Duration      time.Duration `json:"duration"`
}

// Runner orchestrates the execution of pipeline steps inside containers.
type Runner struct {
	docker        *docker.DockerClient
	logStreamer   *logpkg.Streamer
	artifactStore *artifact.Store
	buildCache    *cache.Cache
}

// NewRunner creates a Runner. The cache may be nil.
func NewRunner(dockerClient *docker.DockerClient, logStreamer *logpkg.Streamer, artifactStore *artifact.Store, buildCache *cache.Cache) *Runner {
	return &Runner{
		docker:        dockerClient,
		logStreamer:   logStreamer,
		artifactStore: artifactStore,
		buildCache:    buildCache,
	}
}

// run is the state of one execution.
type run struct {
	*Runner
	job      Job
	volume   string
	checkout string // id of the stopped checkout container, used to read files of the workspace
	mask     *strings.Replacer
	onStep   func(StepResult)

	mu     sync.Mutex
	result *PipelineResult
}

// Execute runs a job from checkout to image build. onStep, which may be nil, is
// called whenever a step starts or ends. The result is never nil; its Status
// says how the run ended.
func (r *Runner) Execute(ctx context.Context, job Job, onStep func(StepResult)) *PipelineResult {
	x := &run{
		Runner: r,
		job:    job,
		volume: "nexusops-run-" + job.ID,
		mask:   maskSecrets(job.Env),
		onStep: onStep,
		result: &PipelineResult{
			PipelineID: job.ID,
			Status:     StatusRunning,
			StartTime:  time.Now(),
			Commit:     job.Commit,
			Steps:      []StepResult{},
		},
	}

	err := x.execute(ctx)

	res := x.result
	res.EndTime = time.Now()
	res.Duration = res.EndTime.Sub(res.StartTime)
	switch {
	case ctx.Err() == context.Canceled:
		res.Status = StatusCancelled
	case errors.Is(err, errNotTriggered):
		res.Status = StatusSkipped
		res.Error = err.Error()
	case err != nil:
		res.Status = StatusFailed
		res.Error = err.Error()
	default:
		res.Status = StatusSuccess
	}
	return res
}

func (x *run) execute(ctx context.Context) error {
	if err := x.docker.CreateVolume(ctx, x.volume, map[string]string{"nexusops.run": x.job.ID}); err != nil {
		return err
	}
	defer x.cleanup()

	if x.job.Repository != "" {
		if err := x.checkOut(ctx); err != nil {
			return err
		}
	}
	if x.job.Config == "" {
		if x.job.Repository == "" {
			return errors.New("the run has neither a repository nor a pipeline file")
		}
		data, err := x.readWorkspaceFile(ctx, configFile)
		if err != nil {
			return fmt.Errorf("the repository has no readable %s: %w", configFile, err)
		}
		x.job.Config = string(data)
	}
	x.result.Config = x.job.Config

	pipeline, err := parser.ParsePipeline([]byte(x.job.Config))
	if err != nil {
		return err
	}
	if errs := parser.Validate(pipeline); len(errs) > 0 {
		return errors.Join(errs...)
	}
	if !triggered(pipeline.Trigger, x.job) {
		return errNotTriggered
	}
	tiers, err := parser.ResolveDependencyOrder(pipeline)
	if err != nil {
		return err
	}

	var failure error
	for _, tier := range tiers {
		if failure != nil {
			for _, stage := range tier {
				x.skip(stage.Name, stage.Steps)
			}
			continue
		}
		failure = x.runTier(ctx, tier)
	}
	if failure != nil {
		return failure
	}

	cfg, err := projectconfig.Parse([]byte(x.job.Config))
	if err != nil {
		return err
	}
	if cfg.Build.Enabled && x.checkout != "" {
		return x.buildImage(ctx, cfg.Build)
	}
	return nil
}

// triggered applies the trigger section. Without one, pushes to the default
// branch are built and pull requests are not.
func triggered(t parser.Trigger, job Job) bool {
	if job.Event == "" {
		return true
	}
	events, branches := t.Events, t.Branches
	if len(events) == 0 {
		events = []string{"push"}
	}
	if len(branches) == 0 {
		branches = []string{job.DefaultBranch}
	}
	branch := job.Branch
	if job.Event == "pull_request" {
		branch = job.TargetBranch
	}
	for _, pattern := range branches {
		if ok, _ := path.Match(pattern, branch); ok {
			for _, event := range events {
				if event == job.Event {
					return true
				}
			}
		}
	}
	return false
}

func (x *run) cleanup() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if x.checkout != "" {
		_ = x.docker.RemoveContainer(ctx, x.checkout, true)
	}
	_ = x.docker.RemoveVolume(ctx, x.volume)
}

// checkOut clones the repository into the workspace. The container is kept
// until the end of the run, because files are read through it.
func (x *run) checkOut(ctx context.Context) error {
	return x.track("", StepCheckout, func(res *StepResult) error {
		script := `git clone --quiet --depth 50 ${GIT_BRANCH:+--branch "$GIT_BRANCH"} -- "$GIT_URL" /workspace
git config --global --add safe.directory /workspace
cd /workspace
if [ -n "$GIT_COMMIT" ]; then
  git cat-file -e "$GIT_COMMIT^{commit}" 2>/dev/null || git fetch --quiet --depth 1 origin "$GIT_COMMIT"
  git checkout --quiet "$GIT_COMMIT"
fi
git log -1 --format='%H%n%s' > /workspace/.git/nexusops-head
git log -1 --format='checked out %h %s'`
		id, code, err := x.container(ctx, StepCheckout, docker.ContainerConfig{
			Image: gitImage,
			Cmd:   []string{script},
			Env: map[string]string{
				"GIT_URL":             x.job.Repository,
				"GIT_BRANCH":          x.job.Branch,
				"GIT_COMMIT":          x.job.Commit,
				"GIT_TERMINAL_PROMPT": "0",
			},
		}, nil)
		x.checkout = id
		if err != nil {
			return err
		}
		if res.ExitCode = code; code != 0 {
			return fmt.Errorf("cloning %s failed", x.job.Repository)
		}
		if head, err := x.readWorkspaceFile(ctx, ".git/nexusops-head"); err == nil {
			commit, message, _ := strings.Cut(strings.TrimSpace(string(head)), "\n")
			x.result.Commit, x.result.CommitMessage = commit, message
			x.job.Commit = commit
		}
		return nil
	})
}

// runTier runs independent stages at the same time and returns the first error.
func (x *run) runTier(ctx context.Context, stages []parser.Stage) error {
	errs := make([]error, len(stages))
	var wg sync.WaitGroup
	for i, stage := range stages {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = x.runStage(ctx, stage)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// runStage runs the steps marked parallel at the same time, then the other
// steps one after the other. The first failure skips the rest.
func (x *run) runStage(ctx context.Context, stage parser.Stage) error {
	var parallel, sequential []parser.Step
	for _, step := range stage.Steps {
		if step.Parallel {
			parallel = append(parallel, step)
		} else {
			sequential = append(sequential, step)
		}
	}

	errs := make([]error, len(parallel))
	var wg sync.WaitGroup
	for i, step := range parallel {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = x.runStep(ctx, stage.Name, step)
		}()
	}
	wg.Wait()
	failure := errors.Join(errs...)

	for i, step := range sequential {
		if failure != nil {
			x.skip(stage.Name, sequential[i:])
			break
		}
		failure = x.runStep(ctx, stage.Name, step)
	}
	return failure
}

// runStep runs one step, again if it fails and has retries left. A failure of a
// step with allow_failure is recorded but not returned.
func (x *run) runStep(ctx context.Context, stage string, step parser.Step) error {
	err := x.track(stage, step.Name, func(res *StepResult) error {
		var err error
		for attempt := 0; attempt <= step.Retry; attempt++ {
			if attempt > 0 {
				x.log(step.Name, logpkg.StreamStderr, fmt.Sprintf("retry %d of %d", attempt, step.Retry))
			}
			if err = x.attempt(ctx, stage, step, res); err == nil || ctx.Err() != nil {
				break
			}
		}
		return err
	})
	if err != nil && step.AllowFailure && ctx.Err() == nil {
		return nil
	}
	return err
}

func (x *run) attempt(ctx context.Context, stage string, step parser.Step, res *StepResult) error {
	stepCtx := ctx
	if step.Timeout > 0 {
		var cancel context.CancelFunc
		stepCtx, cancel = context.WithTimeout(ctx, step.Timeout)
		defer cancel()
	}

	network, stop, err := x.startServices(stepCtx, stage, step)
	defer stop()
	if err != nil {
		return err
	}

	env := map[string]string{
		"CI":                  "true",
		"NEXUSOPS_PROJECT":    x.job.Project,
		"NEXUSOPS_RUN_ID":     x.job.ID,
		"NEXUSOPS_BRANCH":     x.job.Branch,
		"NEXUSOPS_COMMIT_SHA": x.job.Commit,
	}
	for _, m := range []map[string]string{x.job.Env, step.Env} {
		for k, v := range m {
			env[k] = v
		}
	}

	cacheKey := ""
	if step.Cache != nil && x.buildCache != nil {
		cacheKey = x.cacheKey(stepCtx, step.Cache.Key)
	}

	id, code, err := x.container(stepCtx, step.Name, docker.ContainerConfig{
		Image:   step.Image,
		Cmd:     []string{strings.Join(step.Commands, "\n")},
		Env:     env,
		Network: network,
	}, func(id string) {
		if cacheKey != "" {
			x.restoreCache(stepCtx, id, step, cacheKey)
		}
	})
	if id != "" {
		defer x.remove(id)
	}
	if errors.Is(stepCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("step %q took longer than %s", step.Name, step.Timeout)
	}
	if err != nil {
		return err
	}
	if res.ExitCode = code; code != 0 {
		return fmt.Errorf("step %q exited with code %d", step.Name, code)
	}

	if step.Artifacts != nil && x.artifactStore != nil {
		for _, p := range step.Artifacts.Paths {
			if err := x.saveArtifact(ctx, id, step.Name, p); err != nil {
				return err
			}
		}
	}
	if cacheKey != "" {
		x.saveCache(ctx, id, step, cacheKey)
	}
	return nil
}

// container pulls the image, runs the script in cfg.Cmd to its end and returns
// the exit code. prepare is called between creation and start. The container is
// left behind so that files can be copied out of it; the caller removes it. The
// id is empty when no container was created.
func (x *run) container(ctx context.Context, step string, cfg docker.ContainerConfig, prepare func(id string)) (string, int, error) {
	if err := x.docker.EnsureImage(ctx, cfg.Image); err != nil {
		return "", 0, err
	}
	cfg.Entrypoint = []string{"/bin/sh", "-e", "-c"}
	cfg.WorkDir = workspace
	cfg.VolumeMounts = map[string]string{x.volume: workspace}
	cfg.Labels = map[string]string{"nexusops.run": x.job.ID}
	id, err := x.docker.CreateContainer(ctx, cfg)
	if err != nil {
		return "", 0, err
	}
	if prepare != nil {
		prepare(id)
	}
	if err := x.docker.StartContainer(ctx, id); err != nil {
		return id, 0, err
	}

	stdout, stderr := x.lineWriter(step, logpkg.StreamStdout), x.lineWriter(step, logpkg.StreamStderr)
	logErr := x.docker.FollowLogs(ctx, id, "", stdout, stderr)
	stdout.Close()
	stderr.Close()
	if logErr != nil && ctx.Err() == nil {
		x.log(step, logpkg.StreamStderr, "the output of this step is incomplete: "+logErr.Error())
	}

	code, err := x.docker.WaitForContainer(ctx, id)
	if ctx.Err() != nil {
		killCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = x.docker.KillContainer(killCtx, id)
		return id, 0, ctx.Err()
	}
	return id, int(code), err
}

func (x *run) remove(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = x.docker.RemoveContainer(ctx, id, true)
}

// startServices starts the sidecar containers of a step in a network of their
// own, where the step reaches them by name. stop is never nil.
func (x *run) startServices(ctx context.Context, stage string, step parser.Step) (network string, stop func(), err error) {
	if len(step.Services) == 0 {
		return "", func() {}, nil
	}
	// Steps of two stages can have the same name.
	sum := sha256.Sum256([]byte(stage + "\x00" + step.Name))
	network = x.volume + "-" + hex.EncodeToString(sum[:4])
	var ids []string
	stop = func() {
		for _, id := range ids {
			x.remove(id)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = x.docker.RemoveNetwork(ctx, network)
	}
	if err := x.docker.EnsureNetwork(ctx, network); err != nil {
		return "", stop, err
	}
	for _, svc := range step.Services {
		if err := x.docker.EnsureImage(ctx, svc.Image); err != nil {
			return "", stop, fmt.Errorf("service %q: %w", svc.Name, err)
		}
		id, err := x.docker.CreateContainer(ctx, docker.ContainerConfig{
			Image: svc.Image, Env: svc.Env, Network: network, Aliases: []string{svc.Name},
			Labels: map[string]string{"nexusops.run": x.job.ID},
		})
		if err != nil {
			return "", stop, fmt.Errorf("service %q: %w", svc.Name, err)
		}
		ids = append(ids, id)
		if err := x.docker.StartContainer(ctx, id); err != nil {
			return "", stop, fmt.Errorf("service %q: %w", svc.Name, err)
		}
	}
	return network, stop, nil
}

// buildImage builds the Dockerfile of the repository.
func (x *run) buildImage(ctx context.Context, build projectconfig.BuildConfig) error {
	return x.track("", StepImage, func(*StepResult) error {
		buildContext, err := x.docker.CopyFrom(ctx, x.checkout, path.Join(workspace, path.Clean("/"+build.Context))+"/.")
		if err != nil {
			return err
		}
		defer buildContext.Close()

		tag := x.job.ID
		if len(x.job.Commit) >= 12 {
			tag = x.job.Commit[:12]
		}
		image := ImageName(x.job.Project) + ":" + tag
		err = x.docker.BuildImageFrom(ctx, buildContext, docker.BuildConfig{
			Dockerfile: build.Dockerfile,
			Tags:       []string{image},
		}, func(line string) { x.log(StepImage, logpkg.StreamStdout, line) })
		if err != nil {
			return err
		}
		x.result.Image = image
		x.log(StepImage, logpkg.StreamStdout, "built "+image)
		return nil
	})
}

// ImageName is the name, without tag, of the images built for a project.
func ImageName(project string) string {
	return docker.LocalImages + project
}

// track records the start and the end of a step.
func (x *run) track(stage, name string, work func(*StepResult) error) error {
	res := StepResult{StageName: stage, StepName: name, Status: StatusRunning, StartTime: time.Now()}
	x.mu.Lock()
	index := len(x.result.Steps)
	x.result.Steps = append(x.result.Steps, res)
	x.mu.Unlock()
	x.report(res)

	err := work(&res)

	res.EndTime = time.Now()
	res.Duration = res.EndTime.Sub(res.StartTime)
	res.Status = StatusSuccess
	if err != nil {
		res.Status = StatusFailed
		if errors.Is(err, context.Canceled) {
			res.Status = StatusCancelled
		}
		res.Error = err.Error()
		x.log(name, logpkg.StreamStderr, res.Error)
	}
	x.mu.Lock()
	x.result.Steps[index] = res
	x.mu.Unlock()
	x.report(res)
	return err
}

func (x *run) skip(stage string, steps []parser.Step) {
	for _, step := range steps {
		res := StepResult{StageName: stage, StepName: step.Name, Status: StatusSkipped}
		x.mu.Lock()
		x.result.Steps = append(x.result.Steps, res)
		x.mu.Unlock()
		x.report(res)
	}
}

func (x *run) report(res StepResult) {
	if x.onStep != nil {
		x.onStep(res)
	}
}

func (x *run) log(step, stream, line string) {
	if x.logStreamer != nil {
		x.logStreamer.Write(&logpkg.LogEntry{
			PipelineID: x.job.ID, StepName: step, Stream: stream, Line: x.mask.Replace(line),
		})
	}
}

// lineWriter returns a writer that turns output into log lines.
func (x *run) lineWriter(step, stream string) *lineWriter {
	pr, pw := io.Pipe()
	w := &lineWriter{PipeWriter: pw, done: make(chan struct{})}
	go func() {
		defer close(w.done)
		reader := bufio.NewReaderSize(pr, 64*1024)
		for {
			line, err := reader.ReadString('\n')
			if line = strings.TrimRight(line, "\r\n"); line != "" || err == nil {
				x.log(step, stream, line)
			}
			if err != nil {
				return
			}
		}
	}()
	return w
}

type lineWriter struct {
	*io.PipeWriter
	done chan struct{}
}

func (w *lineWriter) Close() error {
	err := w.PipeWriter.Close()
	<-w.done
	return err
}

// maskSecrets hides the values of the project's variables in the log, line by
// line because the log is written that way. Short values are left alone, they
// would hide ordinary words. Long values come first: the replacer takes the first
// that fits, and one value can be the beginning of another.
func maskSecrets(env map[string]string) *strings.Replacer {
	var values []string
	for _, v := range env {
		for _, line := range strings.Split(v, "\n") {
			if line = strings.TrimSpace(line); len(line) >= 6 {
				values = append(values, line)
			}
		}
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	pairs := make([]string, 0, 2*len(values))
	for _, v := range values {
		pairs = append(pairs, v, "***")
	}
	return strings.NewReplacer(pairs...)
}

// readWorkspaceFile reads one file of the checked-out repository.
func (x *run) readWorkspaceFile(ctx context.Context, name string) ([]byte, error) {
	if x.checkout == "" {
		return nil, errors.New("no repository")
	}
	rc, err := x.docker.CopyFrom(ctx, x.checkout, path.Join(workspace, path.Clean("/"+name)))
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	tr := tar.NewReader(rc)
	for {
		h, err := tr.Next()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if h.Typeflag == tar.TypeReg {
			return io.ReadAll(io.LimitReader(tr, maxCopiedFile))
		}
	}
}

var checksumPattern = regexp.MustCompile(`\$\{CHECKSUM:([^}]+)\}`)

// cacheKey fills in the variables of a cache key. The project is always part of
// the key, so projects never see each other's caches.
func (x *run) cacheKey(ctx context.Context, key string) string {
	key = checksumPattern.ReplaceAllStringFunc(key, func(m string) string {
		data, err := x.readWorkspaceFile(ctx, checksumPattern.FindStringSubmatch(m)[1])
		if err != nil {
			return "none"
		}
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:])
	})
	key = strings.NewReplacer("${BRANCH}", x.job.Branch, "${COMMIT}", x.job.Commit).Replace(key)
	return x.job.Project + "/" + key
}

// absolute resolves a path of the pipeline file against the workspace.
func absolute(p string) string {
	if path.IsAbs(p) {
		return path.Clean(p)
	}
	return path.Join(workspace, p)
}

func (x *run) restoreCache(ctx context.Context, id string, step parser.Step, key string) {
	for _, p := range step.Cache.Paths {
		archive, err := x.buildCache.OpenArchive(cache.GenerateKey(key, p))
		if err != nil || archive == nil {
			continue
		}
		err = x.copyInto(ctx, id, absolute(p), archive)
		archive.Close()
		if err != nil {
			x.log(step.Name, logpkg.StreamStderr, "cache not used: "+err.Error())
		} else {
			x.log(step.Name, logpkg.StreamStdout, "cache restored: "+p)
		}
	}
}

// copyInto unpacks an archive whose top entry is the base name of target. The
// names inside are extended to the full path below dir, so that missing parents
// are created. Files for the workspace are unpacked there, because it is a
// volume; everything else is unpacked from the root.
func (x *run) copyInto(ctx context.Context, id, target string, archive io.Reader) error {
	dir := "/"
	if strings.HasPrefix(target, workspace+"/") {
		dir = workspace
	}
	parent := strings.Trim(strings.TrimPrefix(path.Dir(target), dir), "/")

	pr, pw := io.Pipe()
	defer pr.Close()
	go func() {
		tr, tw := tar.NewReader(archive), tar.NewWriter(pw)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				pw.CloseWithError(tw.Close())
				return
			}
			if err == nil {
				h.Name = path.Join(parent, h.Name)
				if h.Typeflag == tar.TypeDir {
					h.Name += "/"
				}
				if h.Typeflag == tar.TypeLink {
					h.Linkname = path.Join(parent, h.Linkname)
				}
				if err = tw.WriteHeader(h); err == nil {
					_, err = io.Copy(tw, tr)
				}
			}
			if err != nil {
				pw.CloseWithError(err)
				return
			}
		}
	}()
	return x.docker.CopyTo(ctx, id, dir, pr)
}

func (x *run) saveCache(ctx context.Context, id string, step parser.Step, key string) {
	for _, p := range step.Cache.Paths {
		archive, err := x.docker.CopyFrom(ctx, id, absolute(p))
		if err == nil {
			err = x.buildCache.SaveArchive(cache.GenerateKey(key, p), []string{p}, archive)
			archive.Close()
		}
		if err != nil {
			x.log(step.Name, logpkg.StreamStderr, "cache not saved: "+err.Error())
		}
	}
}

// saveArtifact stores a file as it is and a directory as a tar archive.
func (x *run) saveArtifact(ctx context.Context, id, step, p string) error {
	rc, err := x.docker.CopyFrom(ctx, id, absolute(p))
	if err != nil {
		return fmt.Errorf("artifact %s: %w", p, err)
	}
	defer rc.Close()

	var seen bytes.Buffer
	tr := tar.NewReader(io.TeeReader(rc, &seen))
	first, err := tr.Next()
	if err != nil {
		return fmt.Errorf("artifact %s: %w", p, err)
	}
	name := path.Base(absolute(p))
	if first.Typeflag == tar.TypeReg {
		_, err = x.artifactStore.SaveReader(x.job.ID, step, name, tr)
	} else {
		_, err = x.artifactStore.SaveReader(x.job.ID, step, name+".tar", io.MultiReader(&seen, rc))
	}
	if err != nil {
		return fmt.Errorf("artifact %s: %w", p, err)
	}
	x.log(step, logpkg.StreamStdout, "artifact saved: "+p)
	return nil
}
