package remote

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kasidit-wansudon/nexusops/internal/pipeline/artifact"
	logpkg "github.com/kasidit-wansudon/nexusops/internal/pipeline/log"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/runner"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/docker/dockertest"
)

func newPair(t *testing.T) *Client { return newPairWith(t, 1000) }

func newPairWith(t *testing.T, lines int) *Client {
	store, err := artifact.NewStore(t.TempDir())
	require.NoError(t, err)
	logs := logpkg.NewStreamer(lines)
	local := Local{Runner: runner.NewRunner(dockertest.New(t).Client(), logs, store, nil), Store: store}
	server := httptest.NewServer(NewServer(local, logs, "secret", 1))
	t.Cleanup(server.Close)
	return &Client{URL: server.URL, Token: "secret", Logs: logpkg.NewStreamer(1000), Poll: 10 * time.Millisecond}
}

func testJob(id, command string) runner.Job {
	return runner.Job{ID: id, Project: "demo", Config: `
name: demo
stages:
  - name: test
    steps:
      - name: one
        image: alpine
        commands: ["` + command + `"]
        artifacts: [out.txt]
`}
}

func TestRemoteRun(t *testing.T) {
	c := newPair(t)
	var steps []string
	res := c.Execute(context.Background(), testJob("r1", "echo hello | tee out.txt"), func(s runner.StepResult) {
		steps = append(steps, s.StepName+" "+s.Status)
	})
	require.Equal(t, runner.StatusSuccess, res.Status, res.Error)
	assert.Equal(t, []string{"one running", "one success"}, steps)

	lines := c.Logs.GetLogs("r1")
	require.NotEmpty(t, lines)
	assert.Equal(t, "hello", lines[0].Line)

	list, err := c.Artifacts(context.Background(), "r1")
	require.NoError(t, err)
	require.Len(t, list, 1)
	rc, err := c.OpenArtifact(context.Background(), list[0].ID)
	require.NoError(t, err)
	defer rc.Close()
	data, _ := io.ReadAll(rc)
	assert.Equal(t, "hello\n", string(data))

	res = c.Execute(context.Background(), testJob("r1", "true"), nil)
	assert.Contains(t, res.Error, "exists already")
}

// The end of a long output, with the error in it, is what somebody looks for.
func TestOutputThatIsLongerThanTheMemoryOfTheRunner(t *testing.T) {
	c := newPairWith(t, 10)
	res := c.Execute(context.Background(), runner.Job{ID: "r1", Project: "demo", Config: `
name: demo
stages:
  - name: test
    steps:
      - {name: first, image: alpine, commands: ["seq 1 25"]}
      - {name: wait, image: alpine, commands: ["sleep 0.3"]}
      - {name: last, image: alpine, commands: ["echo the reason; exit 1"]}
`}, nil)
	require.Equal(t, runner.StatusFailed, res.Status)
	lines := c.Logs.GetLogs("r1")
	require.Greater(t, len(lines), 2)
	assert.Equal(t, "25", lines[len(lines)-3].Line)
	assert.Equal(t, "the reason", lines[len(lines)-2].Line)
}

func TestRemoteCancel(t *testing.T) {
	c := newPair(t)
	ctx, cancel := context.WithCancel(context.Background())
	res := c.Execute(ctx, testJob("r2", "exec sleep 20"), func(runner.StepResult) { cancel() })
	assert.Equal(t, runner.StatusCancelled, res.Status)
}

func TestTokenIsRequired(t *testing.T) {
	c := newPair(t)
	c.Token = "wrong"
	assert.Contains(t, c.Execute(context.Background(), testJob("r3", "true"), nil).Error, "401")

	// A runner without a token refuses everybody.
	open := httptest.NewServer(NewServer(Local{}, nil, "", 1))
	defer open.Close()
	resp, err := http.Post(open.URL+"/jobs", "application/json", nil)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}
