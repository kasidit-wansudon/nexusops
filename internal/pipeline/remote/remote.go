// Package remote lets the API server hand pipeline runs to a runner that is a
// separate process. Server is the side of the runner, Client the side of the
// API server.
package remote

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kasidit-wansudon/nexusops/internal/pipeline/artifact"
	logpkg "github.com/kasidit-wansudon/nexusops/internal/pipeline/log"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/runner"
)

// Executor runs pipelines.
type Executor interface {
	Execute(ctx context.Context, job runner.Job, onStep func(runner.StepResult)) *runner.PipelineResult
	Artifacts(ctx context.Context, runID string) ([]*artifact.Artifact, error)
	OpenArtifact(ctx context.Context, id string) (io.ReadCloser, error)
}

// Local executes pipelines in this process.
type Local struct {
	*runner.Runner
	Store *artifact.Store
}

// Artifacts lists what a run has saved.
func (l Local) Artifacts(_ context.Context, runID string) ([]*artifact.Artifact, error) {
	return l.Store.List(runID)
}

// OpenArtifact opens the content of an artifact.
func (l Local) OpenArtifact(_ context.Context, id string) (io.ReadCloser, error) {
	return l.Store.Download(id)
}

// keep is how long a finished job can still be asked for.
const keep = time.Hour

// Server executes jobs that arrive over HTTP.
type Server struct {
	executor Local
	logs     *logpkg.Streamer
	token    string
	slots    chan struct{}

	mu   sync.Mutex
	jobs map[string]*job
}

type job struct {
	cancel context.CancelFunc
	steps  []runner.StepResult
	result *runner.PipelineResult
}

// NewServer creates a Server that runs up to maxJobs jobs at the same time; more
// jobs wait. Every request needs the token.
func NewServer(executor Local, logs *logpkg.Streamer, token string, maxJobs int) *Server {
	return &Server{
		executor: executor, logs: logs, token: token,
		slots: make(chan struct{}, maxJobs), jobs: map[string]*job{},
	}
}

// Active returns the number of jobs that have not ended.
func (s *Server) Active() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, j := range s.jobs {
		if j.result == nil {
			n++
		}
	}
	return n
}

// Shutdown cancels all jobs and waits until they have cleaned up.
func (s *Server) Shutdown(ctx context.Context) {
	s.mu.Lock()
	for _, j := range s.jobs {
		j.cancel()
	}
	s.mu.Unlock()
	for s.Active() > 0 && ctx.Err() == nil {
		time.Sleep(50 * time.Millisecond)
	}
}

type progress struct {
	Steps  []runner.StepResult    `json:"steps"`
	Lines  []*logpkg.LogEntry     `json:"lines"`
	Next   int                    `json:"next"`
	Result *runner.PipelineResult `json:"result,omitempty"`
}

// ServeHTTP implements the protocol between API server and runner.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if s.token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(s.token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodPost && len(parts) == 1 && parts[0] == "jobs":
		var req runner.Job
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil || req.ID == "" {
			http.Error(w, "invalid job", http.StatusBadRequest)
			return
		}
		if !s.start(req) {
			http.Error(w, "this job exists already", http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "jobs":
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		s.mu.Lock()
		j := s.jobs[parts[1]]
		var p progress
		if j != nil {
			p.Steps, p.Result = append(p.Steps, j.steps...), j.result
		}
		s.mu.Unlock()
		if j == nil {
			http.Error(w, "job not found", http.StatusNotFound)
			return
		}
		lines := s.logs.GetLogs(parts[1])
		p.Next = len(lines)
		if after >= 0 && after < len(lines) {
			p.Lines = lines[after:]
		}
		writeJSON(w, p)
	case r.Method == http.MethodPost && len(parts) == 3 && parts[0] == "jobs" && parts[2] == "cancel":
		s.mu.Lock()
		j := s.jobs[parts[1]]
		s.mu.Unlock()
		if j == nil {
			http.Error(w, "job not found", http.StatusNotFound)
			return
		}
		j.cancel()
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "jobs" && parts[2] == "artifacts":
		list, err := s.executor.Store.List(parts[1])
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, list)
	case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "artifacts":
		rc, err := s.executor.Store.Download(parts[1])
		if err != nil {
			http.Error(w, "artifact not found", http.StatusNotFound)
			return
		}
		defer rc.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.Copy(w, rc)
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) start(req runner.Job) bool {
	ctx, cancel := context.WithCancel(context.Background())
	j := &job{cancel: cancel}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.jobs[req.ID] != nil {
		cancel()
		return false
	}
	s.jobs[req.ID] = j

	go func() {
		defer cancel()
		result := &runner.PipelineResult{PipelineID: req.ID, Status: runner.StatusCancelled}
		select {
		case s.slots <- struct{}{}:
			result = s.executor.Execute(ctx, req, func(step runner.StepResult) {
				s.mu.Lock()
				defer s.mu.Unlock()
				j.steps = append(j.steps, step)
			})
			<-s.slots
		case <-ctx.Done():
		}
		s.mu.Lock()
		j.result = result
		s.mu.Unlock()
		time.AfterFunc(keep, func() {
			s.mu.Lock()
			delete(s.jobs, req.ID)
			s.mu.Unlock()
			s.logs.Flush(req.ID)
		})
	}()
	return true
}

// Client is an Executor that uses a runner on another machine or in another
// container.
type Client struct {
	URL   string
	Token string
	Logs  *logpkg.Streamer
	Poll  time.Duration // default one second
}

func (c *Client) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, payload)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("runner: %w", err)
	}
	if resp.StatusCode >= 300 {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		resp.Body.Close()
		return nil, fmt.Errorf("runner: status %d: %s", resp.StatusCode, strings.TrimSpace(string(message)))
	}
	return resp, nil
}

func (c *Client) get(ctx context.Context, path string, into any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(into)
}

// Execute sends the job and follows it until it ends. A runner that does not
// answer for a minute counts as lost.
func (c *Client) Execute(ctx context.Context, j runner.Job, onStep func(runner.StepResult)) *runner.PipelineResult {
	failed := func(status string, err error) *runner.PipelineResult {
		return &runner.PipelineResult{PipelineID: j.ID, Status: status, Error: err.Error()}
	}
	resp, err := c.do(ctx, http.MethodPost, "/jobs", j)
	if err != nil {
		return failed(runner.StatusFailed, err)
	}
	resp.Body.Close()

	poll := c.Poll
	if poll <= 0 {
		poll = time.Second
	}
	path := "/jobs/" + url.PathEscape(j.ID)
	background := context.WithoutCancel(ctx)
	cancelled := ctx.Done()
	seenSteps, seenLines := 0, 0
	lastAnswer := time.Now()
	for {
		select {
		case <-cancelled:
			cancelled = nil // tell the runner once, then wait for its result
			if resp, err := c.do(background, http.MethodPost, path+"/cancel", nil); err == nil {
				resp.Body.Close()
			}
		case <-time.After(poll):
		}

		var p progress
		if err := c.get(background, path+"?after="+strconv.Itoa(seenLines), &p); err != nil {
			if time.Since(lastAnswer) > time.Minute {
				return failed(runner.StatusFailed, fmt.Errorf("lost the connection: %w", err))
			}
			continue
		}
		lastAnswer = time.Now()
		for _, line := range p.Lines {
			c.Logs.Write(line)
		}
		seenLines = p.Next
		if onStep != nil && seenSteps < len(p.Steps) {
			for _, step := range p.Steps[seenSteps:] {
				onStep(step)
			}
		}
		seenSteps = len(p.Steps)
		if p.Result != nil {
			return p.Result
		}
	}
}

// Artifacts lists what a run has saved on the runner.
func (c *Client) Artifacts(ctx context.Context, runID string) ([]*artifact.Artifact, error) {
	var list []*artifact.Artifact
	err := c.get(ctx, "/jobs/"+url.PathEscape(runID)+"/artifacts", &list)
	return list, err
}

// OpenArtifact opens an artifact on the runner.
func (c *Client) OpenArtifact(ctx context.Context, id string) (io.ReadCloser, error) {
	if id == "" || strings.ContainsAny(id, "/?#") {
		return nil, errors.New("invalid artifact id")
	}
	resp, err := c.do(ctx, http.MethodGet, "/artifacts/"+id, nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}
