package runner

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kasidit-wansudon/nexusops/internal/pipeline/artifact"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/cache"
	logpkg "github.com/kasidit-wansudon/nexusops/internal/pipeline/log"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/parser"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/docker/dockertest"
)

type fixture struct {
	*Runner
	daemon *dockertest.Daemon
	logs   *logpkg.Streamer
	store  *artifact.Store
}

func newFixture(t *testing.T) *fixture {
	daemon := dockertest.New(t)
	logs := logpkg.NewStreamer(1000)
	store, err := artifact.NewStore(t.TempDir())
	require.NoError(t, err)
	buildCache, err := cache.NewCache(t.TempDir(), 1<<20)
	require.NoError(t, err)
	return &fixture{NewRunner(daemon.Client(), logs, store, buildCache), daemon, logs, store}
}

func (f *fixture) output(id string) string {
	var lines []string
	for _, e := range f.logs.GetLogs(id) {
		lines = append(lines, e.StepName+": "+e.Line)
	}
	return strings.Join(lines, "\n")
}

func statuses(res *PipelineResult) map[string]string {
	out := map[string]string{}
	for _, s := range res.Steps {
		out[s.StepName] = s.Status
	}
	return out
}

// repository creates a git repository with the given files.
func repository(t *testing.T, files map[string]string) string {
	dir := t.TempDir()
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"}, {"add", "."},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "first commit"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	return dir
}

func TestRunFromRepositoryToImage(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // the checkout writes a global git setting
	f := newFixture(t)
	repo := repository(t, map[string]string{
		"Dockerfile": "FROM scratch\n",
		"hello.txt":  "hello\n",
		"nexusops.yaml": `
name: demo
version: "1"
build:
  dockerfile: Dockerfile
pipeline:
  stages:
    - name: package
      steps:
        - name: pack
          image: alpine
          commands:
            - cat result.txt
          depends_on: [test]
    - name: test
      steps:
        - name: unit
          image: alpine
          commands:
            - cat hello.txt
            - echo "token is $TOKEN" >&2
            - echo done > result.txt
          artifacts:
            - result.txt
`,
	})

	var seen []string
	res := f.Execute(context.Background(), Job{
		ID: "run1", Project: "demo", Repository: repo, Branch: "main",
		Env: map[string]string{"TOKEN": "very-secret"},
	}, func(s StepResult) { seen = append(seen, s.StepName+" "+s.Status) })

	require.Equal(t, StatusSuccess, res.Status, res.Error+"\n"+f.output("run1"))
	assert.Equal(t, []string{
		"checkout running", "checkout success", "unit running", "unit success",
		"pack running", "pack success", "build-image running", "build-image success",
	}, seen)
	assert.Len(t, res.Commit, 40)
	assert.Equal(t, "first commit", res.CommitMessage)
	assert.Equal(t, "nexusops/demo:"+res.Commit[:12], res.Image)
	require.Len(t, f.daemon.Builds, 1)
	assert.Contains(t, f.daemon.Builds[0], "hello.txt")

	out := f.output("run1")
	assert.Contains(t, out, "unit: hello")
	assert.Contains(t, out, "unit: token is ***")
	assert.NotContains(t, out, "very-secret")
	assert.Contains(t, out, "pack: done", "steps share the workspace")

	artifacts, err := f.store.List("run1")
	require.NoError(t, err)
	require.Len(t, artifacts, 1)
	rc, err := f.store.Download(artifacts[0].ID)
	require.NoError(t, err)
	defer rc.Close()
	data, _ := io.ReadAll(rc)
	assert.Equal(t, "done\n", string(data))

	containers, volumes, networks := f.daemon.Leftovers()
	assert.Equal(t, [3]int{}, [3]int{containers, volumes, networks}, "nothing is left behind")
}

func TestFailureSkipsWhatDependsOnIt(t *testing.T) {
	f := newFixture(t)
	res := f.Execute(context.Background(), Job{ID: "run2", Project: "demo", Config: `
name: demo
stages:
  - name: test
    steps:
      - {name: bad, image: alpine, commands: ["exit 3"]}
      - {name: after, image: alpine, commands: ["true"]}
  - name: ship
    depends_on: [test]
    steps:
      - {name: ship, image: alpine, commands: ["true"]}
`}, nil)
	assert.Equal(t, StatusFailed, res.Status)
	assert.Contains(t, res.Error, "exited with code 3")
	assert.Equal(t, map[string]string{"bad": StatusFailed, "after": StatusSkipped, "ship": StatusSkipped}, statuses(res))
	assert.Equal(t, 3, res.Steps[0].ExitCode)
}

func TestAllowFailureRetryAndTimeout(t *testing.T) {
	f := newFixture(t)
	res := f.Execute(context.Background(), Job{ID: "run3", Project: "demo", Config: `
name: demo
stages:
  - name: test
    steps:
      - {name: optional, image: alpine, allow_failure: true, commands: ["false"]}
      - {name: flaky, image: alpine, retry: 1, commands: ["test -f tried || { touch tried; exit 1; }"]}
      - {name: slow, image: alpine, timeout: 300ms, commands: ["exec sleep 20"]}
`}, nil)
	assert.Equal(t, map[string]string{"optional": StatusFailed, "flaky": StatusSuccess, "slow": StatusFailed}, statuses(res))
	assert.Contains(t, res.Error, "took longer than 300ms")
}

func TestCancel(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	started := time.Now()
	res := f.Execute(ctx, Job{ID: "run4", Project: "demo", Config: `
name: demo
stages:
  - name: test
    steps:
      - {name: slow, image: alpine, commands: ["exec sleep 20"]}
`}, func(StepResult) { time.AfterFunc(200*time.Millisecond, cancel) })
	assert.Equal(t, StatusCancelled, res.Status)
	assert.Equal(t, StatusCancelled, res.Steps[0].Status)
	assert.Less(t, time.Since(started), 5*time.Second)
	containers, volumes, _ := f.daemon.Leftovers()
	assert.Zero(t, containers+volumes)
}

func TestCacheIsKeptBetweenRuns(t *testing.T) {
	f := newFixture(t)
	job := Job{ID: "run5", Project: "demo", Branch: "main", Config: `
name: demo
stages:
  - name: test
    steps:
      - name: install
        image: alpine
        commands: ["test -f deps/lib && echo from cache || { mkdir -p deps; echo fresh > deps/lib; }"]
        cache:
          key: deps-${BRANCH}
          paths: [deps]
`}
	require.Equal(t, StatusSuccess, f.Execute(context.Background(), job, nil).Status)
	assert.NotContains(t, f.output("run5"), "from cache")

	job.ID = "run6"
	require.Equal(t, StatusSuccess, f.Execute(context.Background(), job, nil).Status)
	assert.Contains(t, f.output("run6"), "from cache")

	job.ID, job.Project = "run7", "other"
	require.Equal(t, StatusSuccess, f.Execute(context.Background(), job, nil).Status)
	assert.NotContains(t, f.output("run7"), "from cache", "projects do not share caches")
}

func TestServicesAreRemoved(t *testing.T) {
	f := newFixture(t)
	res := f.Execute(context.Background(), Job{ID: "run8", Project: "demo", Config: `
name: demo
stages:
  - name: test
    steps:
      - name: with-db
        image: alpine
        commands: ["true"]
        services: [{name: db, image: "postgres:16"}]
`}, nil)
	assert.Equal(t, StatusSuccess, res.Status, res.Error)
	assert.Contains(t, f.daemon.Started, "postgres:16")
	containers, volumes, networks := f.daemon.Leftovers()
	assert.Zero(t, containers+volumes+networks)
}

func TestImageThatCannotBePulled(t *testing.T) {
	f := newFixture(t)
	res := f.Execute(context.Background(), Job{ID: "run9", Project: "demo", Config: `
name: demo
stages:
  - name: test
    steps:
      - {name: a, image: missing, commands: ["true"]}
`}, nil)
	assert.Equal(t, StatusFailed, res.Status)
	assert.Contains(t, res.Error, "pull access denied")
}

func TestInvalidPipelineFile(t *testing.T) {
	f := newFixture(t)
	res := f.Execute(context.Background(), Job{ID: "run10", Project: "demo", Config: "name: demo\nstages: []\n"}, nil)
	assert.Equal(t, StatusFailed, res.Status)
	assert.Contains(t, res.Error, "at least one stage")
}

func TestTrigger(t *testing.T) {
	push := Job{Event: "push", Branch: "main", DefaultBranch: "main"}
	feature := Job{Event: "push", Branch: "feature", DefaultBranch: "main"}
	pr := Job{Event: "pull_request", Branch: "feature", TargetBranch: "main", DefaultBranch: "main"}
	person := Job{Branch: "feature", DefaultBranch: "main"}
	none := parser.Trigger{}
	all := parser.Trigger{Branches: []string{"*"}, Events: []string{"push", "pull_request"}}
	release := parser.Trigger{Branches: []string{"release-*"}}
	for _, c := range []struct {
		name string
		t    parser.Trigger
		job  Job
		want bool
	}{
		{"default branch", none, push, true},
		{"other branch", none, feature, false},
		{"pull requests are opt-in", none, pr, false},
		{"started by a person", none, person, true},
		{"all, push", all, feature, true},
		{"all, pull request", all, pr, true},
		{"pattern misses", release, push, false},
		{"pattern hits", release, Job{Event: "push", Branch: "release-2"}, true},
	} {
		assert.Equal(t, c.want, triggered(c.t, c.job), c.name)
	}
}

func TestMaskSecrets(t *testing.T) {
	env := map[string]string{
		"SHORT": "abc123", "LONG": "abc123-and-more", "OTHER": "abc123-and",
		"KEY": "first line\nsecond line\n", "PORT": "8080",
	}
	for range 20 { // the order of a map changes
		mask := maskSecrets(env)
		assert.Equal(t, "a *** b *** c ***", mask.Replace("a abc123 b abc123-and-more c abc123-and"))
		assert.Equal(t, "***", mask.Replace("second line"), "output is masked line by line")
		assert.Equal(t, "port 8080", mask.Replace("port 8080"))
	}
}

func TestServicesOfStepsWithTheSameNameAreApart(t *testing.T) {
	f := newFixture(t)
	res := f.Execute(context.Background(), Job{ID: "r1", Project: "demo", Config: `
name: demo
stages:
  - name: api
    steps:
      - {name: test, image: alpine, commands: ["true"], services: [{name: db, image: "postgres:17"}]}
  - name: worker
    steps:
      - {name: test, image: alpine, commands: ["true"], services: [{name: db, image: "mysql:8"}]}
`}, nil)
	require.Equal(t, StatusSuccess, res.Status, res.Error)
	require.Len(t, f.daemon.Networks, 2)
	assert.NotEqual(t, f.daemon.Networks[0], f.daemon.Networks[1])
}

func TestOutputWithoutLineEnds(t *testing.T) {
	f := newFixture(t)
	res := f.Execute(context.Background(), Job{ID: "r1", Project: "demo", Env: map[string]string{"TOKEN": "s3cret-value"}, Config: `
name: demo
stages:
  - name: test
    steps:
      - {name: one, image: alpine, commands: ["head -c 16378 /dev/zero | tr '\\0' x", "printf %s $TOKEN", "head -c 1000000 /dev/zero | tr '\\0' y"]}
`}, nil)
	require.Equal(t, StatusSuccess, res.Status, res.Error)
	lines := f.logs.GetLogs("r1")
	require.Greater(t, len(lines), 60)
	all := ""
	for _, l := range lines {
		assert.LessOrEqual(t, len(l.Line), 16*1024)
		all += l.Line
	}
	assert.Contains(t, all, "x***y")
}
