package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fake is a server that answers with canned replies and remembers the requests.
type fake struct {
	*httptest.Server
	replies  map[string]string // "METHOD /path" -> body; "!" in front means status 400
	requests []string
	bodies   []map[string]any
}

func newServer(t *testing.T, replies map[string]string) *fake {
	f := &fake{replies: replies}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer key" {
			w.WriteHeader(401)
			io.WriteString(w, `{"error":"sign in or send a valid API key"}`)
			return
		}
		f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.bodies = append(f.bodies, body)
		reply, ok := f.replies[r.Method+" "+r.URL.Path]
		if !ok {
			w.WriteHeader(404)
			io.WriteString(w, `{"error":"not found"}`)
			return
		}
		if strings.HasPrefix(reply, "!") {
			w.WriteHeader(400)
			reply = reply[1:]
		}
		io.WriteString(w, reply)
	}))
	t.Cleanup(f.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("NEXUSOPS_URL", f.URL)
	t.Setenv("NEXUSOPS_API_KEY", "key")
	inDirectory(t, t.TempDir())
	return f
}

func inDirectory(t *testing.T, dir string) {
	old, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(old) })
}

func run(input string, args ...string) (string, error) {
	var out bytes.Buffer
	root := NewRootCmd("test")
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetIn(strings.NewReader(input))
	err := root.ExecuteContext(context.Background())
	return out.String(), err
}

func TestTemplatesAreValid(t *testing.T) {
	for name := range templates {
		inDirectory(t, t.TempDir())
		out, err := run("", "init", "my-shop", "--template", name)
		require.NoError(t, err, out)
		out, err = run("", "validate")
		require.NoError(t, err, "%s: %s", name, out)
		assert.Contains(t, out, "project my-shop")
		_, err = run("", "init", "my-shop")
		assert.ErrorContains(t, err, "exists already")
	}
	_, err := run("", "init", "Not Valid", "--force")
	assert.ErrorContains(t, err, "not a valid name")
	assert.Equal(t, "my-shop", projectName("My_Shop!"))
}

func TestDeployUsesTheProjectFileAndWaits(t *testing.T) {
	f := newServer(t, map[string]string{
		"POST /api/v1/projects/shop/deploy": `{"id":"d1","project_id":"shop","environment":"staging","version":4,"status":"deploying","image":"shop:2","spec":{"strategy":"rolling","replicas":3}}`,
		"GET /api/v1/deployments/d1":        `{"id":"d1","version":4,"status":"active","url":"http://shop.example.com"}`,
	})
	_, err := run("", "init", "shop")
	require.NoError(t, err)
	out, err := run("", "deploy", "--image", "shop:2", "--env", "staging", "--replicas", "3")
	require.NoError(t, err)
	assert.Contains(t, out, "v4 is running: http://shop.example.com")
	body := f.bodies[0]
	assert.Equal(t, "/health", body["health_path"])
	assert.Equal(t, float64(3), body["replicas"])
	assert.Equal(t, "staging", body["environment"])
	assert.Equal(t, true, body["use_spec_as_is"])

	f.replies["GET /api/v1/deployments/d1"] = `{"id":"d1","version":4,"status":"failed","error":"replica 1 is not healthy"}`
	_, err = run("", "deploy", "--image", "shop:2")
	assert.ErrorContains(t, err, "replica 1 is not healthy")

	f.replies["GET /api/v1/deployments/d1"] = `{"id":"d1","version":4,"status":"active","error":"no space left on device"}`
	_, err = run("", "deploy", "--image", "shop:2")
	assert.ErrorContains(t, err, "not as it should: no space left on device")
}

func TestErrorsOfTheServerAreShown(t *testing.T) {
	newServer(t, map[string]string{"DELETE /api/v1/projects/shop": `!{"error":"a pipeline is running"}`})
	out, err := run("", "project", "delete", "shop", "--force")
	assert.ErrorContains(t, err, "a pipeline is running")
	assert.NotContains(t, out, "Deleted")

	t.Setenv("NEXUSOPS_API_KEY", "wrong")
	_, err = run("", "project", "list")
	assert.ErrorContains(t, err, "valid API key")
	t.Setenv("NEXUSOPS_API_KEY", "")
	_, err = run("", "project", "list")
	assert.ErrorContains(t, err, "nexusctl login")
}

func TestQuestionsBeforeDestructiveCommands(t *testing.T) {
	f := newServer(t, map[string]string{
		"DELETE /api/v1/projects/shop":                         "",
		"DELETE /api/v1/projects/shop/environments/production": "",
	})
	for _, args := range [][]string{{"project", "delete", "shop"}, {"stop", "-p", "shop"}} {
		out, err := run("n\n", args...)
		require.NoError(t, err)
		assert.Contains(t, out, "Nothing done.")
		assert.Empty(t, f.requests)
	}
	_, err := run("y\n", "stop", "-p", "shop")
	require.NoError(t, err)
	assert.Equal(t, []string{"DELETE /api/v1/projects/shop/environments/production"}, f.requests)
}

func TestLoginKeepsTheKeyForItsServerOnly(t *testing.T) {
	f := newServer(t, map[string]string{"GET /api/v1/me": `{"user":{"name":"Administrator","role":"owner"}}`, "GET /api/v1/projects": "[]"})
	t.Setenv("NEXUSOPS_API_KEY", "")
	t.Setenv("NEXUSOPS_URL", "")
	out, err := run("key\n", "login", f.URL)
	require.NoError(t, err)
	assert.Contains(t, out, "as Administrator (owner)")
	_, err = run("", "project", "list")
	require.NoError(t, err)
	_, err = run("", "project", "list", "--api-url", "http://other.example.com")
	assert.ErrorContains(t, err, "no API key", "the saved key is not sent to another server")
	info, err := os.Stat(os.Getenv("HOME") + "/.nexusops/config.json")
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestPipelineTriggerFollows(t *testing.T) {
	f := newServer(t, map[string]string{
		"POST /api/v1/projects/shop/pipelines": `{"id":"r1","number":7}`,
		"GET /api/v1/pipelines/r1/logs/stream": "data: {\"step_name\":\"unit\",\"line\":\"ok\"}\n\n: still here\n\nevent: end\ndata: {\"status\":\"success\"}\n\n",
	})
	out, err := run("", "pipeline", "trigger", "-p", "shop", "--follow")
	require.NoError(t, err)
	assert.Contains(t, out, "unit | ok")
	assert.Contains(t, out, "Pipeline: success")

	f.replies["GET /api/v1/pipelines/r1/logs/stream"] = "event: end\ndata: {\"status\":\"failed\"}\n\n"
	_, err = run("", "pipeline", "logs", "r1")
	assert.ErrorContains(t, err, "failed", "a script can rely on the exit code")
}

func TestEnvFile(t *testing.T) {
	values, err := parseEnvFile("# comment\nA=1\nexport B = \"two \\\"words\\\"\" # note\nC='it # stays'\nD=x=y # note\nE=\n")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"A": "1", "B": `two "words"`, "C": "it # stays", "D": "x=y", "E": ""}, values)
	again, err := parseEnvFile(formatEnvFile(map[string]string{"X": "a\nb \"c\" \\ '#"}))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"X": "a\nb \"c\" \\ '#"}, again)
	for _, bad := range []string{"A", `A="open`, "A='open"} {
		_, err := parseEnvFile(bad)
		assert.Error(t, err, bad)
	}
}

func TestStatusAndLogs(t *testing.T) {
	newServer(t, map[string]string{
		"GET /api/v1/projects/shop/status": `{"latest":{"id":"b","version":3,"image":"shop:3","status":"failed","error":"boom"},"active":{"id":"a","project_id":"shop","environment":"production","version":2,"image":"shop:2","spec":{"replicas":2},"health":{"status":"degraded","ready":1,"message":"shop-2: timeout"}}}`,
		"GET /api/v1/projects/shop/logs":   `[{"timestamp":"2026-01-02T03:04:05Z","level":"error","message":"no database","labels":{"replica":"shop-1"}}]`,
	})
	out, err := run("", "status", "-p", "shop")
	require.NoError(t, err)
	for _, want := range []string{"v2 is degraded, 1 of 2", "shop-2: timeout", "v3 of shop:3, failed", "boom"} {
		assert.Contains(t, out, want)
	}
	out, err = run("", "logs", "-p", "shop")
	require.NoError(t, err)
	assert.Contains(t, out, "error shop-1 | no database")
}

// The example in the documentation and the example projects have to be valid too.
func TestDocumentedFilesAreValid(t *testing.T) {
	doc, err := os.ReadFile("../../docs/pipeline-spec.md")
	require.NoError(t, err)
	_, rest, ok := strings.Cut(string(doc), "```yaml\n")
	require.True(t, ok)
	example, _, _ := strings.Cut(rest, "```")
	files := map[string]string{"docs/pipeline-spec.md": example}
	for _, name := range []string{"go-app", "node-app"} {
		data, err := os.ReadFile("../../examples/" + name + "/nexusops.yaml")
		require.NoError(t, err)
		files[name] = string(data)
	}
	for name, content := range files {
		inDirectory(t, t.TempDir())
		require.NoError(t, os.WriteFile(projectFile, []byte(content), 0o644))
		_, err := run("", "validate")
		assert.NoError(t, err, name)
	}
}
