package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kasidit-wansudon/nexusops/internal/pipeline/runner"
	"github.com/kasidit-wansudon/nexusops/internal/platform"
)

func (i *installation) scale(project string, replicas int) (d platform.Deployment, status int) {
	i.t.Helper()
	status = i.admins("POST", "/api/v1/projects/"+project+"/environments/production/scale", map[string]int{"replicas": replicas}, &d)
	return d, status
}

func (i *installation) running(project, environment string) *platform.Deployment {
	i.t.Helper()
	var s struct{ Active *platform.Deployment }
	i.admins("GET", "/api/v1/projects/"+project+"/status?environment="+environment, nil, &s)
	return s.Active
}

// A check that has started before a change of the replicas must not write the old
// ones back.
func TestScaleDuringACheck(t *testing.T) {
	for _, replicas := range []int{1, 4} {
		i := install(t)
		i.project("shop")
		d := i.deploy("shop", with(spec, "image", "app:1"))
		require.Equal(t, platform.DeployActive, d.Status, d.Error)

		asked, goOn := make(chan struct{}), make(chan struct{})
		var once sync.Once
		i.docker.Before(func(action, _ string) error {
			if action == "stats" {
				once.Do(func() { close(asked) })
				<-goOn
			}
			return nil
		})
		checked := make(chan struct{})
		go func() { i.service.Check(context.Background()); close(checked) }()
		<-asked
		_, status := i.scale("shop", replicas)
		require.Equal(t, http.StatusOK, status)
		close(goOn)
		<-checked

		active := i.running("shop", "production")
		assert.Len(t, active.Replicas, replicas)
		assert.Len(t, i.docker.Containers(), replicas)
		i.service.Check(context.Background())
		active = i.running("shop", "production")
		assert.Equal(t, platform.HealthHealthy, active.Health.Status)
		assert.Equal(t, replicas, active.Health.Ready)
		require.Equal(t, http.StatusNoContent, i.admins("DELETE", "/api/v1/projects/shop/environments/production", nil, nil))
		assert.Empty(t, i.docker.Containers(), "a container has been forgotten")
	}
}

func TestAVariableThatOnlyTheOldVersionUses(t *testing.T) {
	i := install(t)
	i.project("shop")
	set := func(name string) {
		require.Equal(t, http.StatusNoContent, i.admins("PUT", "/api/v1/projects/shop/env", map[string]any{"variables": map[string]string{name: "x"}}, nil))
	}
	set("OLD")
	d := i.deploy("shop", with(spec, "image", "app:1", "env", map[string]string{"DB": "${OLD}"}))
	require.Equal(t, platform.DeployActive, d.Status, d.Error)
	set("NEW")
	require.Equal(t, http.StatusNoContent, i.admins("DELETE", "/api/v1/projects/shop/env/OLD", nil, nil))

	_, status := i.scale("shop", 1)
	assert.Equal(t, http.StatusOK, status, "less replicas need no variables")
	var answer struct{ Error string }
	assert.Equal(t, http.StatusBadRequest, i.admins("POST", "/api/v1/projects/shop/environments/production/scale", map[string]int{"replicas": 3}, &answer))
	assert.Contains(t, answer.Error, "the running version uses the variables OLD")

	d = i.deploy("shop", with(spec, "image", "app:2", "env", map[string]string{"DB": "${NEW}"}))
	assert.Equal(t, platform.DeployActive, d.Status, d.Error)
	assert.Contains(t, i.docker.Env("app:2"), "DB=x")
}

func TestOnlyNamesInBracesAreVariables(t *testing.T) {
	i := install(t)
	i.project("shop")
	d := i.deploy("shop", with(spec, "image", "app:1", "env", map[string]string{"PRICE": "costs $5", "HASH": "$2a$10$abc"}))
	require.Equal(t, platform.DeployActive, d.Status, d.Error)
	assert.Subset(t, i.docker.Env("app:1"), []string{"PRICE=costs $5", "HASH=$2a$10$abc"})
}

// When neither the new nor the old version can be started any more, what is
// still healthy goes on serving, and other projects do not notice.
func TestDockerIsFullDuringARollout(t *testing.T) {
	i := install(t)
	i.project("shop")
	i.project("blog")
	require.Equal(t, platform.DeployActive, i.deploy("blog", with(spec, "image", "blog:1")).Status)
	require.Equal(t, platform.DeployActive, i.deploy("shop", with(spec, "image", "app:1", "replicas", 1)).Status)

	var created atomic.Int32
	i.docker.Before(func(action, _ string) error {
		if action == "create" && created.Add(1) > 1 {
			return errors.New("no space left on device")
		}
		return nil
	})
	d := i.deploy("shop", with(spec, "image", "app:2", "replicas", 2))
	assert.Contains(t, d.Error, "no space left on device")
	assert.Equal(t, platform.DeployActive, d.Status, "nothing else is left to serve")
	assert.Equal(t, platform.HealthDegraded, d.Health.Status)

	i.service.Check(context.Background())
	status, body := i.visit("shop.test.local")
	assert.Equal(t, 200, status)
	assert.Equal(t, "hello from app:2", body)

	// The proxy gets all routes again after it has lost them.
	require.NoError(t, (&platform.ProxyClient{URL: i.admin.URL, Token: "proxy-token"}).SetAll(context.Background(), []platform.Route{}))
	i.service.Check(context.Background())
	status, _ = i.visit("blog.test.local")
	assert.Equal(t, 200, status)

	i.docker.Before(func(string, string) error { return nil })
	scaled, code := i.scale("shop", 2)
	require.Equal(t, http.StatusOK, code)
	assert.Len(t, scaled.Replicas, 2)
	assert.Equal(t, []string{"app:2", "app:2", "blog:1", "blog:1"}, i.docker.Containers())
}

// kill leaves the API server as a crash does: the state file is the one of the
// moment, and nothing is cleaned up.
func (i *installation) kill() {
	state, err := os.ReadFile(filepath.Join(i.cfg.DataDir, "state.json"))
	require.NoError(i.t, err)
	dir, next := i.cfg.DataDir, *i.cfg
	next.DataDir = i.t.TempDir() // the old process still writes, but nobody reads it
	i.cfg = &next
	require.NoError(i.t, os.WriteFile(filepath.Join(i.cfg.DataDir, "state.json"), state, 0o600))
	key, err := os.ReadFile(filepath.Join(dir, "secret.key"))
	require.NoError(i.t, err)
	require.NoError(i.t, os.WriteFile(filepath.Join(i.cfg.DataDir, "secret.key"), key, 0o600))
}

func TestCrashDuringARollout(t *testing.T) {
	i := install(t)
	i.project("shop")
	require.Equal(t, platform.DeployActive, i.deploy("shop", with(spec, "image", "app:1", "replicas", 3)).Status)

	// The server dies when two of three replicas have been replaced: from then on
	// Docker does nothing for it.
	reached, dead := make(chan struct{}), make(chan struct{})
	var created atomic.Int32
	i.docker.Before(func(action, image string) error {
		if action == "create" && image == "app:2" && created.Add(1) == 3 {
			close(reached)
			<-dead
			return errors.New("the server is dead")
		}
		select {
		case <-reached:
			return errors.New("the server is dead")
		default:
			return nil
		}
	})
	require.Equal(t, http.StatusAccepted, i.admins("POST", "/api/v1/projects/shop/deploy", with(spec, "image", "app:2", "replicas", 3), nil))
	<-reached
	require.Equal(t, []string{"app:1", "app:2", "app:2"}, i.docker.Containers())
	i.kill()
	close(dead)
	i.stop()

	// Docker is not ready yet when the server starts.
	i.docker.Before(func(action, _ string) error {
		if action == "create" {
			return errors.New("not ready yet")
		}
		return nil
	})
	i.start()
	time.Sleep(200 * time.Millisecond)
	i.docker.Before(func(string, string) error { return nil })
	require.Eventually(t, func() bool {
		i.service.Check(context.Background())
		return strings.Join(i.docker.Containers(), " ") == "app:1 app:1 app:1"
	}, 10*time.Second, 50*time.Millisecond, "the active version in full size and nothing else: %v", i.docker.Names())
	active := i.running("shop", "production")
	assert.Equal(t, 1, active.Version)
	assert.Equal(t, platform.HealthHealthy, active.Health.Status)
}

// Docker takes seconds to stop a container. When the server dies in that time, the
// old container has ended but still exists, and nobody but NexusOps starts it
// again.
func TestCrashWhileAnOldReplicaIsStopped(t *testing.T) {
	for _, name := range []string{"it has stopped", "it is still stopping", "the server dies twice"} {
		t.Run(name, func(t *testing.T) {
			stopsLater := name == "it is still stopping"
			i := install(t)
			i.project("shop")
			require.Equal(t, platform.DeployActive, i.deploy("shop", with(spec, "image", "app:1", "replicas", 1)).Status)

			reached, dead, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
			i.docker.Before(func(action, image string) error {
				select {
				case <-dead:
					return errors.New("the server is dead")
				default:
				}
				if image == "app:1" && (action == "remove" || (stopsLater && action == "stop")) {
					close(reached)
					<-dead
					if stopsLater {
						<-stopped // Docker goes on with what it was asked for
						return nil
					}
					return errors.New("the server is dead")
				}
				return nil
			})
			require.Equal(t, http.StatusAccepted, i.admins("POST", "/api/v1/projects/shop/deploy", with(spec, "image", "app:2", "replicas", 1), nil))
			<-reached
			i.kill()
			close(dead)
			old := *i
			ended := make(chan struct{})
			go func() { old.stop(); close(ended) }()
			if !stopsLater {
				<-ended
			}
			i.docker.Before(func(action, image string) error {
				if image == "app:1" && (action == "remove" || action == "start") {
					return errors.New("not now")
				}
				return nil
			})
			if name == "the server dies twice" {
				i.start()
				i.kill()
				i.stop()
			}
			i.docker.Before(func(action, image string) error {
				if image == "app:1" && action == "remove" {
					return errors.New("only the dead server wants that")
				}
				return nil
			})
			i.start()
			if stopsLater {
				i.service.Check(context.Background())
				close(stopped)
				<-ended
			}
			require.Eventually(t, func() bool {
				i.service.Check(context.Background())
				status, body := i.visit("shop.test.local")
				return status == http.StatusOK && body == "hello from app:1" &&
					strings.Join(i.docker.Containers(), " ") == "app:1"
			}, 10*time.Second, 50*time.Millisecond, "the active version serves again: %v", i.docker.Names())
		})
	}
}

// A stopped container is not a replica that serves.
func TestScaleStartsStoppedReplicasAgain(t *testing.T) {
	i := install(t)
	i.project("shop")
	require.Equal(t, platform.DeployActive, i.deploy("shop", with(spec, "image", "app:1")).Status)
	i.docker.Crash("app:1")
	i.service.Check(context.Background())
	require.Equal(t, platform.HealthDown, i.running("shop", "production").Health.Status)
	d, status := i.scale("shop", 2)
	require.Equal(t, http.StatusOK, status)
	assert.Len(t, d.Replicas, 2)
	assert.Equal(t, []string{"app:1", "app:1"}, i.docker.Containers())
	status, _ = i.visit("shop.test.local")
	assert.Equal(t, http.StatusOK, status)
}

func TestAContainerThatCouldNotBeRemovedIsTriedAgain(t *testing.T) {
	i := install(t)
	i.project("shop")
	require.Equal(t, platform.DeployActive, i.deploy("shop", with(spec, "image", "app:1")).Status)
	i.docker.Before(func(action, image string) error {
		if image == "app:1" && (action == "stop" || action == "remove") {
			return errors.New("device or resource busy")
		}
		return nil
	})
	require.Equal(t, platform.DeployActive, i.deploy("shop", with(spec, "image", "app:2")).Status)
	require.Len(t, i.docker.Containers(), 4)
	i.docker.Before(func(string, string) error { return nil })
	i.service.Check(context.Background())
	assert.Equal(t, []string{"app:2", "app:2"}, i.docker.Containers())
}

func TestActiveDeploymentsAreAlwaysListed(t *testing.T) {
	i := install(t)
	i.project("shop")
	one := with(spec, "image", "app:1", "replicas", 1, "health_interval", "20ms")
	require.Equal(t, platform.DeployActive, i.deploy("shop", one).Status)
	for range 4 {
		require.Equal(t, platform.DeployActive, i.deploy("shop", with(one, "environment", "staging")).Status)
	}
	var list []platform.Deployment
	i.admins("GET", "/api/v1/deployments?project=shop&limit=2", nil, &list)
	var got []string
	for _, d := range list {
		got = append(got, d.Environment+" "+d.Status)
	}
	assert.Equal(t, []string{"staging active", "staging superseded", "production active"}, got)
}

// shopRepository is a repository whose pipeline waits as long as the file "wait"
// says, and a project for it.
func (i *installation) shopRepository() (commit func(name, wait string) string) {
	t := i.t
	dir, _ := repository(t)
	i.project("shop")
	require.NoError(t, exec.Command("git", "config", "--global", "url."+dir+".insteadOf", "https://github.com/acme/shop.git").Run())
	data, err := os.ReadFile(filepath.Join(dir, "nexusops.yaml"))
	require.NoError(t, err)
	config := strings.Replace(string(data), `"echo testing"`, `"sleep $(cat wait)"`, 1)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "nexusops.yaml"), []byte(config), 0o644))
	return func(name, wait string) string {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "wait"), []byte(wait), 0o644))
		for _, args := range [][]string{
			{"-C", dir, "add", "."},
			{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", name},
		} {
			out, err := exec.Command("git", args...).CombinedOutput()
			require.NoError(t, err, string(out))
		}
		out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
		require.NoError(t, err)
		return strings.TrimSpace(string(out))
	}
}

func (i *installation) push(commit string) {
	i.t.Helper()
	require.Equal(i.t, 200, i.hook("push", "hook-secret", map[string]any{
		"ref": "refs/heads/main", "repository": map[string]string{"full_name": "acme/shop"},
		"head_commit": map[string]any{"id": commit, "message": "x"},
	}))
}

func (i *installation) pullRequest(action, commit string) {
	i.t.Helper()
	require.Equal(i.t, 200, i.hook("pull_request", "hook-secret", map[string]any{
		"action": action, "repository": map[string]string{"full_name": "acme/shop"},
		"pull_request": map[string]any{
			"number": 7, "base": map[string]string{"ref": "main"},
			"head": map[string]any{"ref": "main", "sha": commit, "repo": map[string]string{"full_name": "acme/shop"}},
		},
	}))
}

func (i *installation) runs() []platform.Run {
	var runs []platform.Run
	i.admins("GET", "/api/v1/pipelines?project=shop", nil, &runs)
	return runs
}

// quiet waits until no run and no deployment is in progress.
func (i *installation) quiet() {
	i.t.Helper()
	calm := 0
	require.Eventually(i.t, func() bool {
		calm++
		for _, r := range i.runs() {
			if !r.Ended() {
				calm = 0
			}
		}
		var list []platform.Deployment
		i.admins("GET", "/api/v1/deployments", nil, &list)
		for _, d := range list {
			if d.Status == platform.DeployRunning {
				calm = 0
			}
		}
		return calm > 10
	}, 30*time.Second, 20*time.Millisecond)
}

func TestTheNewestPushWins(t *testing.T) {
	i := install(t)
	commit := i.shopRepository()
	i.push(commit("slow", "2"))
	newest := commit("quick", "0")
	i.push(newest)
	i.quiet()
	active := i.running("shop", "staging")
	assert.Equal(t, runner.ImageName("shop")+":"+newest[:12], active.Image)
	runs := i.runs()
	require.Len(t, runs, 2)
	assert.Equal(t, runner.StatusSuccess, runs[1].Status)
	assert.Contains(t, runs[1].Error, "a newer build")

	// Whoever wants the older commit after all can run it again.
	require.Equal(t, 202, i.admins("POST", "/api/v1/pipelines/"+runs[1].ID+"/retry", nil, nil))
	i.quiet()
	assert.NotEqual(t, active.Image, i.running("shop", "staging").Image)
}

func TestAPushDuringARollout(t *testing.T) {
	i := install(t)
	commit := i.shopRepository()
	first := commit("first", "0")
	reached, goOn := make(chan struct{}), make(chan struct{})
	i.docker.Before(func(action, image string) error {
		if action == "start" && strings.HasSuffix(image, first[:12]) {
			close(reached)
			<-goOn
		}
		return nil
	})
	i.push(first)
	<-reached
	i.push(commit("second", "0"))
	require.Eventually(t, func() bool { r := i.runs(); return len(r) == 2 && r[0].Ended() }, 10*time.Second, 20*time.Millisecond)
	third := commit("third", "0")
	i.push(third)
	require.Eventually(t, func() bool { r := i.runs(); return len(r) == 3 && r[0].Ended() && r[0].WaitsFor == "staging" }, 10*time.Second, 20*time.Millisecond)
	close(goOn)
	i.quiet()
	active := i.running("shop", "staging")
	assert.Equal(t, runner.ImageName("shop")+":"+third[:12], active.Image)
	assert.Equal(t, 2, active.Version, "the second commit is skipped")
	runs := i.runs()
	assert.Equal(t, active.ID, runs[0].DeploymentID)
	assert.Empty(t, runs[0].Error)
	assert.Empty(t, runs[0].WaitsFor)
	assert.Contains(t, runs[1].Error, "a newer build")
}

func TestStopOfTheServerWhileABuildWaits(t *testing.T) {
	i := install(t)
	commit := i.shopRepository()
	reached, goOn := make(chan struct{}), make(chan struct{})
	var once sync.Once
	i.docker.Before(func(action, image string) error {
		if action == "start" && strings.HasPrefix(image, "nexusops/") {
			once.Do(func() { close(reached) })
			<-goOn
		}
		return nil
	})
	i.push(commit("first", "0"))
	<-reached
	i.push(commit("second", "0"))
	require.Eventually(t, func() bool { return i.runs()[0].WaitsFor == "staging" }, 10*time.Second, 20*time.Millisecond)
	time.AfterFunc(200*time.Millisecond, func() { close(goOn) })
	i.stop()
	i.start()
	assert.Empty(t, i.runs()[0].WaitsFor)
	assert.Contains(t, i.runs()[0].Error, "not deployed: the server was stopped")
}

func TestPullRequestClosedWhileItIsBuilt(t *testing.T) {
	i := install(t)
	commit := i.shopRepository()
	c := commit("change", "1")
	i.pullRequest("opened", c)
	require.Eventually(t, func() bool { r := i.runs(); return len(r) == 1 && r[0].Status == runner.StatusRunning }, 5*time.Second, 10*time.Millisecond)
	i.pullRequest("closed", c)
	i.quiet()
	assert.Equal(t, runner.StatusCancelled, i.runs()[0].Status)
	assert.Empty(t, i.docker.Containers())

	i.pullRequest("reopened", c)
	i.quiet()
	assert.NotNil(t, i.running("shop", "pr-7"))
}

func TestPullRequestClosedWhileItIsDeployed(t *testing.T) {
	i := install(t)
	c := i.shopRepository()("change", "0")
	reached, goOn := make(chan struct{}), make(chan struct{})
	i.docker.Before(func(action, image string) error {
		if action == "start" && strings.HasPrefix(image, "nexusops/") {
			close(reached)
			<-goOn
		}
		return nil
	})
	i.pullRequest("opened", c)
	<-reached
	i.pullRequest("closed", c)
	close(goOn)
	require.Eventually(t, func() bool {
		return i.running("shop", "pr-7") == nil && len(i.docker.Containers()) == 0
	}, 10*time.Second, 50*time.Millisecond)
}

// messages returns the output of the service in production.
func (i *installation) messages() []string {
	var lines []struct {
		Message   string
		Timestamp time.Time
	}
	i.admins("GET", "/api/v1/projects/shop/logs", nil, &lines)
	out := []string{}
	for n, l := range lines {
		out = append(out, l.Message)
		if n > 0 && l.Timestamp.Before(lines[n-1].Timestamp) {
			i.t.Error("the lines are not in order")
		}
	}
	return out
}

func TestEveryLineOfACrashingServiceIsLoggedOnce(t *testing.T) {
	i := install(t)
	i.project("shop")
	require.Equal(t, platform.DeployActive, i.deploy("shop", with(spec, "image", "app:1", "replicas", 1)).Status)
	start := []string{"INFO listening", "ERROR first request failed"}
	require.Eventually(t, func() bool { return len(i.messages()) == 2 }, 5*time.Second, 10*time.Millisecond)

	i.docker.Crash("app:1")
	for range 5 {
		i.service.Check(context.Background())
		time.Sleep(30 * time.Millisecond)
	}
	assert.Equal(t, start, i.messages())

	i.docker.Restart("app:1")
	i.service.Check(context.Background())
	require.Eventually(t, func() bool { return len(i.messages()) >= 4 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, append(start, start...), i.messages())
}

func TestALongLineOfAService(t *testing.T) {
	i := install(t)
	i.project("shop")
	require.Equal(t, platform.DeployActive, i.deploy("shop", with(spec, "image", "wordy:1", "replicas", 1)).Status)
	require.Eventually(t, func() bool { return len(i.messages()) >= 5 }, 5*time.Second, 10*time.Millisecond)
	pieces := i.messages()[2:]
	assert.Len(t, pieces, 3)
	assert.Equal(t, strings.Repeat("x", 40_000), strings.Join(pieces, ""), "the times Docker writes in between are not part of the text")
}

// The memory of the test installation holds 1000 lines per run.
func TestTheEndOfALongOutput(t *testing.T) {
	i := install(t)
	i.shopRepository()
	var run platform.Run
	require.Equal(t, 202, i.admins("POST", "/api/v1/projects/shop/pipelines", map[string]string{"config": `
name: shop
stages:
  - name: test
    steps:
      - {name: first, image: alpine, commands: ["seq 1 1500"]}
      - {name: wait, image: alpine, commands: ["sleep 1"]}
      - {name: last, image: alpine, commands: ["echo the reason; exit 1"]}
`}, &run))
	req, _ := http.NewRequest("GET", i.server.URL+"/api/v1/pipelines/"+run.ID+"/logs/stream", nil)
	req.Header.Set("Authorization", "Bearer nxo_"+adminKey)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(data), `"line":"1500"`))
	assert.Equal(t, 1, strings.Count(string(data), `"line":"the reason"`))
	assert.Contains(t, string(data), `event: end`)
}
