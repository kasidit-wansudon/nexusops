package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kasidit-wansudon/nexusops/internal/pipeline/artifact"
	pipelinelog "github.com/kasidit-wansudon/nexusops/internal/pipeline/log"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/remote"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/runner"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/config"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/docker/dockertest"
	"github.com/kasidit-wansudon/nexusops/internal/platform"
	"github.com/kasidit-wansudon/nexusops/internal/proxy/admin"
	"github.com/kasidit-wansudon/nexusops/internal/proxy/router"
)

const adminKey = "test-admin-key-0123456789abcdef"

// installation is a complete NexusOps: API server, proxy and a stand-in for
// Docker.
type installation struct {
	t       *testing.T
	cfg     *config.AppConfig
	service *platform.Service
	server  *httptest.Server
	proxy   *httptest.Server
	admin   *httptest.Server
	docker  *dockertest.Daemon
}

func install(t *testing.T) *installation {
	i := &installation{t: t, docker: dockertest.New(t)}
	routes := router.NewRouter("")
	routes.BaseDomain = "test.local"
	i.proxy = httptest.NewServer(routes)
	i.admin = httptest.NewServer(admin.Handler(routes, "proxy-token", "test"))
	t.Cleanup(i.proxy.Close)
	t.Cleanup(i.admin.Close)
	i.cfg = &config.AppConfig{
		DataDir: t.TempDir(), AdminKey: "nxo_" + adminKey, SessionTTL: time.Hour, MaxRuns: 2, Provider: "docker",
		PublicURL: "http://api.test.local", FrontendURL: "http://app.test.local", WebhookSecret: "hook-secret",
		ProxyURL: i.admin.URL, ProxyToken: "proxy-token", BaseDomain: "test.local", BaseScheme: "http",
		GitLabURL: "https://gitlab.com", CanaryInterval: time.Millisecond, PreviewTTL: time.Hour,
		AllowedUsers: map[string]string{"github:dev": "developer", "github:guest": "viewer"},
	}
	i.start()
	t.Cleanup(i.stop)
	return i
}

func (i *installation) start() {
	logs := pipelinelog.NewStreamer(1000)
	store, err := artifact.NewStore(filepath.Join(i.cfg.DataDir, "artifacts"))
	require.NoError(i.t, err)
	client := i.docker.Client()
	i.service, _, err = platform.New(i.cfg, platform.Options{
		Docker: client, RunLogs: logs,
		Exec:  remote.Local{Runner: runner.NewRunner(client, logs, store, nil), Store: store},
		Proxy: &platform.ProxyClient{URL: i.admin.URL, Token: "proxy-token"},
	})
	require.NoError(i.t, err)
	i.service.Start()
	i.server = httptest.NewServer(New(i.service, "test"))
}

func (i *installation) stop() {
	i.server.CloseClientConnections()
	i.server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	i.service.Close(ctx)
}

// call sends a request and decodes the answer into out, which may be nil.
func (i *installation) call(token, method, path string, body, out any) int {
	i.t.Helper()
	var payload io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, i.server.URL+path, payload)
	require.NoError(i.t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(i.t, err)
	defer resp.Body.Close()
	if out != nil {
		require.NoError(i.t, json.NewDecoder(resp.Body).Decode(out))
	}
	return resp.StatusCode
}

func (i *installation) admins(method, path string, body, out any) int {
	i.t.Helper()
	return i.call("nxo_"+adminKey, method, path, body, out)
}

func (i *installation) session(user string) string {
	s, err := i.service.Sessions.Create(user, nil)
	require.NoError(i.t, err)
	return s.Token
}

// visit asks the proxy for a service.
func (i *installation) visit(host string) (int, string) {
	req, _ := http.NewRequest(http.MethodGet, i.proxy.URL, nil)
	req.Host = host
	resp, err := http.DefaultClient.Do(req)
	require.NoError(i.t, err)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(body))
}

func (i *installation) project(name string) {
	i.t.Helper()
	require.Equal(i.t, http.StatusCreated, i.admins("POST", "/api/v1/projects", map[string]string{
		"name": name, "repository": "https://github.com/acme/" + name + ".git",
	}, nil))
}

var spec = map[string]any{"replicas": 2, "port": 8080, "health_path": "/health", "health_interval": "100ms", "health_retries": 5}

func with(base map[string]any, more ...any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for n := 0; n < len(more); n += 2 {
		out[more[n].(string)] = more[n+1]
	}
	return out
}

// deploy starts a deployment and waits for its end.
func (i *installation) deploy(project string, body map[string]any) platform.Deployment {
	i.t.Helper()
	var d platform.Deployment
	require.Equal(i.t, http.StatusAccepted, i.admins("POST", "/api/v1/projects/"+project+"/deploy", body, &d))
	return i.settled(d.ID)
}

func (i *installation) settled(id string) platform.Deployment {
	i.t.Helper()
	var d platform.Deployment
	require.Eventually(i.t, func() bool {
		d = platform.Deployment{}
		i.admins("GET", "/api/v1/deployments/"+id, nil, &d)
		return d.FinishedAt != nil
	}, 15*time.Second, 20*time.Millisecond)
	return d
}

func TestDeployRollbackScaleStop(t *testing.T) {
	i := install(t)
	i.project("shop")

	d := i.deploy("shop", with(spec, "image", "app:1"))
	require.Equal(t, platform.DeployActive, d.Status, d.Error)
	assert.Equal(t, "http://shop.test.local", d.URL)
	status, body := i.visit("shop.test.local")
	assert.Equal(t, 200, status)
	assert.Equal(t, "hello from app:1", body)

	// Settings that are left out come from the running version.
	d = i.deploy("shop", map[string]any{"image": "app:2", "strategy": "canary"})
	require.Equal(t, platform.DeployActive, d.Status, d.Error)
	assert.Equal(t, 2, d.Spec.Replicas)
	assert.Equal(t, []string{"app:2", "app:2"}, i.docker.Containers())

	// A version that fails its health check never gets traffic.
	d = i.deploy("shop", map[string]any{"image": "broken:3", "strategy": "blue-green"})
	assert.Equal(t, platform.DeployFailed, d.Status)
	assert.Contains(t, d.Error, "status 500")
	_, body = i.visit("shop.test.local")
	assert.Equal(t, "hello from app:2", body)

	var rolled platform.Deployment
	require.Equal(t, http.StatusAccepted, i.admins("POST", "/api/v1/projects/shop/rollback", nil, &rolled))
	d = i.settled(rolled.ID)
	require.Equal(t, platform.DeployActive, d.Status, d.Error)
	assert.Equal(t, "app:1", d.Image)
	assert.Equal(t, 4, d.Version)
	_, body = i.visit("shop.test.local")
	assert.Equal(t, "hello from app:1", body)

	// There is nothing before version 1, and going back must not return to 2.
	assert.Equal(t, http.StatusConflict, i.admins("POST", "/api/v1/projects/shop/rollback", nil, nil))
	require.Equal(t, http.StatusAccepted, i.admins("POST", "/api/v1/projects/shop/rollback", map[string]int{"version": 2}, &rolled))
	assert.Equal(t, "app:2", i.settled(rolled.ID).Image)
	assert.Equal(t, http.StatusNotFound, i.admins("POST", "/api/v1/projects/shop/rollback", map[string]int{"version": 3}, nil), "version 3 never worked")

	var scaled platform.Deployment
	require.Equal(t, http.StatusOK, i.admins("POST", "/api/v1/projects/shop/environments/production/scale", map[string]int{"replicas": 4}, &scaled))
	assert.Len(t, scaled.Replicas, 4)
	require.Equal(t, http.StatusOK, i.admins("POST", "/api/v1/projects/shop/environments/production/scale", map[string]int{"replicas": 1}, &scaled))
	assert.Len(t, i.docker.Containers(), 1)

	require.Equal(t, http.StatusNoContent, i.admins("DELETE", "/api/v1/projects/shop/environments/production", nil, nil))
	assert.Empty(t, i.docker.Containers())
	status, _ = i.visit("shop.test.local")
	assert.Equal(t, http.StatusBadGateway, status)
}

func TestRestartKeepsEverything(t *testing.T) {
	i := install(t)
	i.project("shop")
	require.Equal(t, http.StatusNoContent, i.admins("PUT", "/api/v1/projects/shop/env", map[string]any{
		"variables": map[string]string{"TOKEN": "a-secret-token"},
	}, nil))
	d := i.deploy("shop", with(spec, "image", "app:1"))
	require.Equal(t, platform.DeployActive, d.Status, d.Error)
	assert.Contains(t, i.docker.Env("app:1"), "TOKEN=a-secret-token")

	state, err := os.ReadFile(filepath.Join(i.cfg.DataDir, "state.json"))
	require.NoError(t, err)
	assert.NotContains(t, string(state), "a-secret-token")
	assert.NotContains(t, string(state), adminKey)

	i.stop()
	assert.Len(t, i.docker.Containers(), 2, "services go on without the API server")
	i.start()

	var value map[string]string
	require.Equal(t, http.StatusOK, i.admins("GET", "/api/v1/projects/shop/env/TOKEN", nil, &value))
	assert.Equal(t, "a-secret-token", value["value"])
	d = i.deploy("shop", map[string]any{"image": "app:2"})
	assert.Equal(t, platform.DeployActive, d.Status, d.Error)
	assert.Equal(t, 2, d.Version)
	assert.Equal(t, []string{"app:2", "app:2"}, i.docker.Containers(), "the containers of before the restart are replaced")
}

func TestHealthAlertsAndLogs(t *testing.T) {
	i := install(t)
	i.project("shop")
	d := i.deploy("shop", with(spec, "image", "app:1"))
	require.Equal(t, platform.DeployActive, d.Status, d.Error)

	var lines []map[string]any
	require.Eventually(t, func() bool {
		lines = nil
		i.admins("GET", "/api/v1/projects/shop/logs?level=error", nil, &lines)
		return len(lines) == 2
	}, 5*time.Second, 20*time.Millisecond, "one error line of each replica")
	assert.Equal(t, "ERROR first request failed", lines[0]["message"])
	assert.Equal(t, http.StatusBadRequest, i.admins("GET", "/api/v1/projects/shop/logs?since=yesterday", nil, nil))

	i.service.Check(context.Background())
	assert.Equal(t, platform.HealthHealthy, i.settled(d.ID).Health.Status)
	assert.InDelta(t, 0.4, i.settled(d.ID).Health.CPU, 0.001)

	i.docker.Crash("app:1")
	i.service.Check(context.Background())
	got := i.settled(d.ID).Health
	assert.Equal(t, platform.HealthDown, got.Status)
	assert.Contains(t, got.Message, "ended with exit code 1")
}

// Every address of the API with the lowest role that may use it.
func TestPermissions(t *testing.T) {
	i := install(t)
	i.project("shop")
	guest, dev := i.session("github:guest"), i.session("github:dev")
	for _, c := range []struct {
		method, path string
		guest, dev   int
	}{
		{"GET", "/api/v1/projects/shop", 200, 200},
		{"GET", "/api/v1/projects/shop/env", 200, 200},
		{"GET", "/api/v1/projects/shop/env/TOKEN", 403, 403},
		{"GET", "/api/v1/projects/shop/env-export", 403, 403},
		{"PUT", "/api/v1/projects/shop/env", 403, 403},
		{"POST", "/api/v1/projects", 403, 400},
		{"PATCH", "/api/v1/projects/shop", 403, 200},
		{"DELETE", "/api/v1/projects/shop", 403, 403},
		{"POST", "/api/v1/projects/shop/deploy", 403, 400},
		{"POST", "/api/v1/projects/shop/rollback", 403, 403},
		{"DELETE", "/api/v1/projects/shop/environments/production", 403, 403},
		{"PUT", "/api/v1/projects/shop/members/github:guest", 403, 403},
		{"GET", "/api/v1/users", 200, 200},
		{"POST", "/api/v1/users", 403, 403},
		{"PATCH", "/api/v1/users/github:guest", 403, 403},
		{"DELETE", "/api/v1/users/github:guest", 403, 403},
		{"POST", "/api/v1/teams", 403, 403},
		{"PUT", "/api/v1/notifications", 403, 403},
	} {
		assert.Equal(t, 401, i.call("", c.method, c.path, nil, nil), "nobody: %s %s", c.method, c.path)
		assert.Equal(t, 401, i.call("nxo_wrong", c.method, c.path, nil, nil), "wrong key: %s %s", c.method, c.path)
		assert.Equal(t, c.guest, i.call(guest, c.method, c.path, nil, nil), "viewer: %s %s", c.method, c.path)
		assert.Equal(t, c.dev, i.call(dev, c.method, c.path, nil, nil), "developer: %s %s", c.method, c.path)
	}
	assert.Equal(t, 403, i.call(dev, "POST", "/api/v1/projects/shop/pipelines", map[string]string{"config": "name: x\nstages: [{name: a, steps: [{name: b, image: c, commands: [d]}]}]"}, nil),
		"a developer runs the pipeline of the repository, not another one")
}

func TestLimitedKeysAndRemovedUsers(t *testing.T) {
	i := install(t)
	i.project("shop")
	i.project("blog")
	var key struct{ ID, Key string }
	require.Equal(t, 201, i.admins("POST", "/api/v1/api-keys", map[string]any{
		"name": "ci", "project_id": "shop", "permissions": []string{"project.read", "deploy.create"},
	}, &key))
	assert.Equal(t, 200, i.call(key.Key, "GET", "/api/v1/projects/shop", nil, nil))
	assert.Equal(t, 404, i.call(key.Key, "GET", "/api/v1/projects/blog", nil, nil))
	assert.Equal(t, 403, i.call(key.Key, "GET", "/api/v1/projects/shop/env", nil, nil))
	assert.Equal(t, 403, i.call(key.Key, "POST", "/api/v1/api-keys", map[string]string{"name": "more"}, nil))
	assert.Equal(t, 403, i.call(key.Key, "GET", "/api/v1/users", nil, nil))
	assert.Equal(t, 401, i.call(key.Key, "GET", "/ws", nil, nil))
	require.Equal(t, 204, i.admins("DELETE", "/api/v1/api-keys/"+key.ID, nil, nil))
	assert.Equal(t, 401, i.call(key.Key, "GET", "/api/v1/projects/shop", nil, nil))

	dev := i.session("github:dev")
	require.Equal(t, 201, i.call(dev, "POST", "/api/v1/api-keys", map[string]string{"name": "laptop"}, &key))
	require.Equal(t, 204, i.admins("DELETE", "/api/v1/users/github:dev", nil, nil))
	assert.Equal(t, 401, i.call(dev, "GET", "/api/v1/projects", nil, nil))
	assert.Equal(t, 401, i.call(key.Key, "GET", "/api/v1/projects", nil, nil))
	assert.Equal(t, 400, i.admins("DELETE", "/api/v1/users/admin", nil, nil))
}

func TestTeamsAndProjectRoles(t *testing.T) {
	i := install(t)
	i.project("shop")
	guest := i.session("github:guest")
	write := func() int {
		return i.call(guest, "PATCH", "/api/v1/projects/shop", map[string]string{"description": "x"}, nil)
	}
	assert.Equal(t, 403, write())

	require.Equal(t, 200, i.admins("PUT", "/api/v1/projects/shop/members/github:guest", map[string]string{"role": "developer"}, nil))
	assert.Equal(t, 200, write())
	assert.Equal(t, 403, i.call(guest, "PATCH", "/api/v1/projects/shop", map[string]string{"team_id": ""}, nil))
	require.Equal(t, 200, i.admins("DELETE", "/api/v1/projects/shop/members/github:guest", nil, nil))
	assert.Equal(t, 403, write())

	var team struct{ ID string }
	require.Equal(t, 201, i.admins("POST", "/api/v1/teams", map[string]string{"name": "web"}, &team))
	require.Equal(t, 201, i.admins("POST", "/api/v1/teams/"+team.ID+"/members", map[string]string{"user_id": "github:guest", "role": "developer"}, nil))
	assert.Equal(t, 403, write())
	require.Equal(t, 200, i.admins("PATCH", "/api/v1/projects/shop", map[string]string{"team_id": team.ID}, nil))
	assert.Equal(t, 200, write())
}

func TestBadRequests(t *testing.T) {
	i := install(t)
	i.project("shop")
	post := func(path string, body any) int { return i.admins("POST", path, body, nil) }
	assert.Equal(t, 409, post("/api/v1/projects", map[string]string{"name": "shop", "repository": "https://github.com/a/b"}))
	assert.Equal(t, 400, post("/api/v1/projects", map[string]string{"name": "../etc", "repository": "https://github.com/a/b"}))
	assert.Equal(t, 400, post("/api/v1/projects", map[string]string{"name": "x", "repository": "--upload-pack=sh"}))
	assert.Equal(t, 404, post("/api/v1/projects/none/deploy", map[string]string{"image": "a"}))
	for name, body := range map[string]map[string]any{
		"no image": {}, "port": {"image": "a", "port": 70000}, "replicas": {"image": "a", "replicas": 1000},
		"strategy": {"image": "a", "strategy": "hope"}, "environment": {"image": "a", "environment": "A B"},
		"memory": {"image": "a", "memory": "lots"}, "cpu": {"image": "a", "cpu": "-1"},
		"provider": {"image": "a", "provider": "kubernetes"}, "interval": {"image": "a", "health_interval": "often"},
		"unknown variable": {"image": "a", "env": map[string]string{"X": "${NOT_SET}"}},
	} {
		assert.Equal(t, 400, post("/api/v1/projects/shop/deploy", body), name)
	}
	assert.Equal(t, 400, post("/api/v1/projects/shop/pipelines", map[string]string{"branch": "--help"}))
	assert.Equal(t, 400, i.admins("PUT", "/api/v1/projects/shop/env", map[string]any{"variables": map[string]string{"A B": "x"}}, nil))
	assert.Equal(t, 404, i.admins("GET", "/api/v1/nothing", nil, nil))

	// "shop" in "eu" would be published under the same name.
	i.project("shop-eu")
	require.Equal(t, platform.DeployActive, i.deploy("shop-eu", with(spec, "image", "app:1")).Status)
	assert.Equal(t, 409, post("/api/v1/projects/shop/deploy", with(spec, "image", "app:1", "environment", "eu")))
}

// repository creates a git repository with a pipeline that builds and deploys.
func repository(t *testing.T) (dir, commit string) {
	t.Setenv("HOME", t.TempDir()) // the checkout writes a global git setting
	dir = t.TempDir()
	for name, content := range map[string]string{
		"Dockerfile": "FROM scratch\n",
		"nexusops.yaml": `
name: shop
version: "1"
build:
  dockerfile: Dockerfile
pipeline:
  trigger:
    events: [push, pull_request]
  stages:
    - name: test
      steps:
        - name: unit
          image: alpine
          commands: ["echo testing", "echo report > report.txt"]
          artifacts: [report.txt]
deploy:
  on_success: staging
  port: 8080
  health_check: {path: /health, interval: 100ms, retries: 5}
`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	for _, args := range []string{"init -q -b main", "add .", "-c user.name=t -c user.email=t@example.com commit -q -m first", "branch feature"} {
		cmd := exec.Command("git", strings.Fields(args)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	return dir, strings.TrimSpace(string(out))
}

func (i *installation) hook(event, secret string, payload any) int {
	body, _ := json.Marshal(payload)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	req, _ := http.NewRequest("POST", i.server.URL+"/api/v1/webhooks/github", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(i.t, err)
	resp.Body.Close()
	return resp.StatusCode
}

func (i *installation) lastRun() platform.Run {
	i.t.Helper()
	var run platform.Run
	require.Eventually(i.t, func() bool {
		var runs []platform.Run
		i.admins("GET", "/api/v1/pipelines?project=shop&limit=1", nil, &runs)
		if len(runs) == 0 || !runs[0].Ended() {
			return false
		}
		run = platform.Run{}
		i.admins("GET", "/api/v1/pipelines/"+runs[0].ID, nil, &run)
		return true
	}, 20*time.Second, 20*time.Millisecond)
	return run
}

func TestFromPushToRunningService(t *testing.T) {
	i := install(t)
	dir, commit := repository(t)
	i.project("shop")
	// The webhook names acme/shop; the clone comes from the local directory.
	cmd := exec.Command("git", "config", "--global", "url."+dir+".insteadOf", "https://github.com/acme/shop.git")
	require.NoError(t, cmd.Run())

	push := map[string]any{
		"ref": "refs/heads/main", "repository": map[string]string{"full_name": "acme/shop"},
		"head_commit": map[string]any{"id": commit, "message": "first"},
	}
	assert.Equal(t, 401, i.hook("push", "wrong", push))
	assert.Equal(t, 200, i.hook("ping", "hook-secret", map[string]string{"zen": "x"}))
	require.Equal(t, 200, i.hook("push", "hook-secret", push))

	run := i.lastRun()
	require.Equal(t, runner.StatusSuccess, run.Status, run.Error)
	assert.Equal(t, "push", run.Event)
	assert.Equal(t, commit, run.Commit)
	assert.Equal(t, "nexusops/shop:"+commit[:12], run.Image)

	require.Eventually(t, func() bool {
		status, body := i.visit("shop-staging.test.local")
		return status == 200 && body == "hello from "+run.Image
	}, 10*time.Second, 50*time.Millisecond)

	var lines []map[string]any
	require.Equal(t, 200, i.admins("GET", "/api/v1/pipelines/"+run.ID+"/logs?step=unit", nil, &lines))
	assert.Equal(t, "testing", lines[0]["line"])
	var artifacts []struct{ ID string }
	require.Equal(t, 200, i.admins("GET", "/api/v1/pipelines/"+run.ID+"/artifacts", nil, &artifacts))
	require.Len(t, artifacts, 1)
	assert.Equal(t, 200, i.admins("GET", "/api/v1/pipelines/"+run.ID+"/artifacts/"+artifacts[0].ID, nil, nil))

	// A pull request gets an environment of its own until it is closed.
	pr := func(action, from string) map[string]any {
		return map[string]any{
			"action": action, "repository": map[string]string{"full_name": "acme/shop"},
			"pull_request": map[string]any{
				"number": 7, "base": map[string]string{"ref": "main"},
				"head": map[string]any{"ref": "feature", "sha": commit, "repo": map[string]string{"full_name": from}},
			},
		}
	}
	require.Equal(t, 200, i.hook("pull_request", "hook-secret", pr("opened", "stranger/shop")))
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, 1, i.lastRun().Number, "a fork is not built")
	require.Equal(t, 200, i.hook("pull_request", "hook-secret", pr("opened", "acme/shop")))
	require.Eventually(t, func() bool {
		status, _ := i.visit("shop-pr-7.test.local")
		return status == 200
	}, 15*time.Second, 50*time.Millisecond)
	require.Equal(t, 200, i.hook("pull_request", "hook-secret", pr("closed", "acme/shop")))
	require.Eventually(t, func() bool {
		status, _ := i.visit("shop-pr-7.test.local")
		return status == http.StatusBadGateway
	}, 15*time.Second, 50*time.Millisecond)

	// The image that runs in staging goes to production.
	var d platform.Deployment
	require.Equal(t, 202, i.admins("POST", "/api/v1/projects/shop/promote", map[string]string{"from": "staging", "to": "production"}, &d))
	d = i.settled(d.ID)
	assert.Equal(t, platform.DeployActive, d.Status, d.Error)
	assert.Equal(t, run.Image, d.Image)

	require.Equal(t, 204, i.admins("DELETE", "/api/v1/projects/shop", nil, nil))
	assert.Empty(t, i.docker.Containers())
}

func TestCancelAndStreamOfARun(t *testing.T) {
	i := install(t)
	dir, _ := repository(t)
	i.project("shop")
	require.NoError(t, exec.Command("git", "config", "--global", "url."+dir+".insteadOf", "https://github.com/acme/shop.git").Run())
	var run platform.Run
	require.Equal(t, 202, i.admins("POST", "/api/v1/projects/shop/pipelines", map[string]string{"config": `
name: shop
stages:
  - name: test
    steps:
      - {name: first, image: alpine, commands: ["echo one"]}
      - {name: slow, image: alpine, commands: ["exec sleep 30"]}
`}, &run))

	req, _ := http.NewRequest("GET", i.server.URL+"/api/v1/pipelines/"+run.ID+"/logs/stream", nil)
	req.Header.Set("Authorization", "Bearer nxo_"+adminKey)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	scanner := bufio.NewScanner(resp.Body)
	var received []string
	cancelled := false
	for scanner.Scan() {
		received = append(received, scanner.Text())
		if strings.Contains(scanner.Text(), `"line":"one"`) && !cancelled {
			cancelled = true
			assert.Equal(t, 202, i.admins("POST", "/api/v1/pipelines/"+run.ID+"/cancel", nil, nil))
		}
	}
	all := strings.Join(received, "\n")
	assert.Contains(t, all, "event: end\ndata: {\"status\":\"cancelled\"}")
	assert.Equal(t, runner.StatusCancelled, i.lastRun().Status)
	assert.Equal(t, 409, i.admins("POST", "/api/v1/pipelines/"+run.ID+"/cancel", nil, nil))
	assert.Equal(t, 202, i.admins("POST", "/api/v1/pipelines/"+run.ID+"/retry", nil, nil))
}

func TestLiveConnection(t *testing.T) {
	i := install(t)
	address := "ws" + strings.TrimPrefix(i.server.URL, "http") + "/ws"
	_, resp, err := websocket.DefaultDialer.Dial(address, nil)
	require.Error(t, err)
	assert.Equal(t, 401, resp.StatusCode)

	dialer := websocket.Dialer{Subprotocols: []string{"nexusops", i.session("github:guest")}}
	conn, _, err := dialer.Dial(address, nil)
	require.NoError(t, err)
	defer conn.Close()
	assert.Equal(t, "nexusops", conn.Subprotocol(), "the token is not sent back")
	require.NoError(t, conn.WriteJSON(map[string]string{"action": "join", "room": "all"}))
	require.Eventually(t, func() bool { return i.service.Hub.RoomSize("all") == 1 }, 2*time.Second, 10*time.Millisecond)

	i.project("shop")
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var msg struct {
		Type    string
		Payload map[string]string
	}
	require.NoError(t, conn.ReadJSON(&msg))
	assert.Equal(t, map[string]string{"kind": "project.created", "project_id": "shop"}, msg.Payload)
}

func TestOAuthSignIn(t *testing.T) {
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/oauth/token"):
			fmt.Fprint(w, `{"access_token":"`+r.PostFormValue("code")+`t"}`)
		case strings.HasSuffix(r.URL.Path, "/user"):
			fmt.Fprint(w, `{"id":42,"username":"Dev","name":"Dev Eloper","email":"dev@example.com","state":"active"}`)
		}
	}))
	defer github.Close()
	i := install(t)
	i.cfg.GitLabURL, i.cfg.GitLabClientID, i.cfg.GitLabSecret = github.URL, "id", "secret"
	i.server.Config.Handler = New(i.service, "test")

	browser := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := browser.Get(i.server.URL + "/auth/gitlab")
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusFound, resp.StatusCode)
	target, err := resp.Location()
	require.NoError(t, err)
	state := target.Query().Get("state")
	require.NotEmpty(t, state)
	cookie := resp.Cookies()[0]
	assert.True(t, cookie.HttpOnly)

	back := func(state string, cookie *http.Cookie) string {
		req, _ := http.NewRequest("GET", i.server.URL+"/auth/gitlab/callback?code=c&state="+state, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := browser.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		location, _ := resp.Location()
		require.Equal(t, "app.test.local", location.Host)
		return location.Fragment
	}
	assert.Contains(t, back("forged", cookie), "error=")
	assert.Contains(t, back(state, nil), "error=")
	assert.Contains(t, back(state, cookie), "gitlab:dev+has+no+access", "only known users get in")

	require.Equal(t, 201, i.admins("POST", "/api/v1/users", map[string]string{"provider": "gitlab", "login": "dev"}, nil))
	fragment := back(state, cookie)
	require.True(t, strings.HasPrefix(fragment, "token="), fragment)
	var me struct{ User platform.User }
	require.Equal(t, 200, i.call(strings.TrimPrefix(fragment, "token="), "GET", "/api/v1/me", nil, &me))
	assert.Equal(t, "Dev Eloper", me.User.Name)
}

func TestOnlyTheDashboardMayReadFromABrowser(t *testing.T) {
	i := install(t)
	for origin, want := range map[string]string{"http://app.test.local": "http://app.test.local", "http://evil.example": ""} {
		req, _ := http.NewRequest("OPTIONS", i.server.URL+"/api/v1/projects", nil)
		req.Header.Set("Origin", origin)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, want, resp.Header.Get("Access-Control-Allow-Origin"))
	}
}

func TestHealthAndReady(t *testing.T) {
	i := install(t)
	assert.Equal(t, 200, i.call("", "GET", "/health", nil, nil))
	assert.Equal(t, 200, i.call("", "GET", "/ready", nil, nil))
}

// Whoever has no other way to sign in must not be locked out after a year.
func TestAdminKeyOfTheSettingsDoesNotExpire(t *testing.T) {
	i := install(t)
	i.stop()
	path := filepath.Join(i.cfg.DataDir, "state.json")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	old := regexp.MustCompile(`"expires_at": "[^"]*"`).ReplaceAll(data, []byte(`"expires_at": "2020-01-01T00:00:00Z"`))
	require.NotEqual(t, string(data), string(old))
	require.NoError(t, os.WriteFile(path, old, 0o600))
	i.start()
	assert.Equal(t, 200, i.admins("GET", "/api/v1/me", nil, nil))
}

func (i *installation) metrics(name string) []string {
	resp, err := http.Get(i.server.URL + "/metrics")
	require.NoError(i.t, err)
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var found []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, name) {
			found = append(found, strings.TrimPrefix(line, name))
		}
	}
	return found
}

func TestMetricsShowWhatThereIs(t *testing.T) {
	const status, memory, active = "nexusops_deployment_status", "nexusops_container_memory_usage_bytes", "nexusops_deployments_active_total"
	i := install(t)
	i.project("shop")
	one := with(spec, "replicas", 1)
	require.Equal(t, platform.DeployActive, i.deploy("shop", with(one, "image", "app:1")).Status)
	i.service.Check(context.Background())
	require.Equal(t, platform.DeployFailed, i.deploy("shop", with(one, "image", "broken:2")).Status)
	assert.Equal(t, []string{`{environment="production",project="shop",status="failed"} -1`}, i.metrics(status))
	require.Equal(t, platform.DeployActive, i.deploy("shop", with(one, "image", "app:3")).Status)
	assert.Equal(t, []string{`{environment="production",project="shop",status="running"} 1`}, i.metrics(status))
	i.service.Check(context.Background())
	assert.Equal(t, []string{`{container_id="nexusops-shop-v3-1"} 1.048576e+06`}, i.metrics(memory))
	i.docker.Crash("app:3")
	i.service.Check(context.Background())
	assert.Empty(t, i.metrics(memory))
	i.docker.Restart("app:3")

	i.stop()
	i.start()
	assert.Equal(t, []string{" 1"}, i.metrics(active))
	assert.Len(t, i.metrics(status), 1)

	require.Equal(t, 204, i.admins("DELETE", "/api/v1/projects/shop/environments/production", nil, nil))
	assert.Equal(t, []string{" 0"}, i.metrics(active))
	assert.Empty(t, i.metrics(memory))
	assert.Equal(t, []string{`{environment="production",project="shop",status="stopped"} 0`}, i.metrics(status))
	require.Equal(t, 204, i.admins("DELETE", "/api/v1/projects/shop", nil, nil))
	assert.Empty(t, i.metrics(status))

	for n := range 20 {
		req, _ := http.NewRequest(fmt.Sprintf("X%d", n), i.server.URL+"/", nil)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
	}
	assert.Equal(t, []string{`{method="other",path="unknown",status="404"} 20`}, i.metrics("nexusops_http_requests_total")[len(i.metrics("nexusops_http_requests_total"))-1:])
}
