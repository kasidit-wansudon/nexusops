package platform

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kasidit-wansudon/nexusops/internal/auth/apikey"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/runner"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/crypto"
	"github.com/kasidit-wansudon/nexusops/internal/project/env"
	"github.com/kasidit-wansudon/nexusops/internal/team/activity"
	"github.com/kasidit-wansudon/nexusops/internal/team/member"
)

const (
	stateFile = "state.json"
	keyFile   = "secret.key"

	// How much history is kept per project.
	maxRuns        = 100
	maxDeployments = 100
	maxEvents      = 1000
)

// state is everything that survives a restart.
type state struct {
	Users       map[string]*User        `json:"users"`
	Projects    map[string]*Project     `json:"projects"`
	Deployments []*Deployment           `json:"deployments"` // oldest first
	Runs        []*Run                  `json:"runs"`        // oldest first
	Notify      NotifySettings          `json:"notify"`
	Variables   map[string][]env.EnvVar `json:"variables"` // values are encrypted
	APIKeys     []apikey.StoredKey      `json:"api_keys"`  // hashes only
	Teams       []*member.Team          `json:"teams"`
	Events      []*activity.Event       `json:"events"`
	AdminKeyID  string                  `json:"admin_key_id"`
}

// secretKey returns the key for variables and API keys: from the settings, else
// from the data directory, where it is created at the first start.
func secretKey(configured, dir string) ([]byte, error) {
	if configured != "" {
		sum := sha256.Sum256([]byte(configured))
		return sum[:], nil
	}
	path := filepath.Join(dir, keyFile)
	data, err := os.ReadFile(path)
	if err == nil {
		key, err := hex.DecodeString(strings.TrimSpace(string(data)))
		if err != nil || len(key) != 32 {
			return nil, fmt.Errorf("%s is damaged", path)
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		return nil, err
	}
	return key, os.WriteFile(path, []byte(hex.EncodeToString(key)+"\n"), 0o600)
}

// load reads the state file and repairs what a stop in the middle has left.
func (s *Service) load() error {
	s.state = state{
		Users: map[string]*User{}, Projects: map[string]*Project{},
		Notify: NotifySettings{DeploySuccess: true, DeployFailure: true, PipelineFailure: true},
	}
	data, err := os.ReadFile(filepath.Join(s.cfg.DataDir, stateFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &s.state); err != nil {
		return fmt.Errorf("%s is damaged: %w", stateFile, err)
	}

	s.vars.Restore(s.state.Variables)
	s.keys.Restore(s.state.APIKeys)
	s.teams.Restore(s.state.Teams)
	s.events.Restore(s.state.Events)

	now := time.Now()
	for _, r := range s.state.Runs {
		if !r.Ended() {
			r.Status, r.Error, r.FinishedAt = runner.StatusFailed, "the server was stopped during this run", &now
		}
		if r.WaitsFor != "" {
			r.WaitsFor, r.Error = "", "the image was built but not deployed: the server was stopped before"
		}
	}
	for _, d := range s.state.Deployments {
		if d.Status == DeployRunning {
			d.Status, d.Error, d.FinishedAt = DeployFailed, "the server was stopped during this deployment", &now
			if active := s.active(d.ProjectID, d.Environment); active != nil {
				active.Interrupted = true
			}
		}
	}
	for _, d := range s.state.Deployments {
		if d.Status == DeployActive && d.Interrupted {
			s.halted = append(s.halted, &unfinished{d: d})
		}
	}
	return nil
}

// save writes the state file. The caller holds s.mu.
func (s *Service) save() {
	s.state.Variables = s.vars.Snapshot()
	s.state.APIKeys = s.keys.Snapshot()
	s.state.Teams = s.teams.Snapshot()
	s.state.Events = s.events.Recent(maxEvents)
	s.trim()

	data, err := json.MarshalIndent(&s.state, "", " ")
	if err == nil {
		err = writeFile(filepath.Join(s.cfg.DataDir, stateFile), data)
	}
	if err != nil {
		s.logf("the state could not be saved: %v", err)
	}
	s.saveErr = err
}

// writeFile replaces a file in one step, so that a crash leaves the old one.
func writeFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// trim drops the oldest finished runs and deployments of every project.
func (s *Service) trim() {
	runs := map[string]int{}
	kept := make([]*Run, 0, len(s.state.Runs))
	for i := len(s.state.Runs) - 1; i >= 0; i-- {
		r := s.state.Runs[i]
		if runs[r.ProjectID]++; runs[r.ProjectID] <= maxRuns || !r.Ended() {
			kept = append(kept, r)
		} else {
			_ = os.Remove(s.logPath(r.ID))
			delete(s.logStart, r.ID)
		}
	}
	reverse(kept)
	s.state.Runs = kept

	count := map[string]int{}
	deployments := make([]*Deployment, 0, len(s.state.Deployments))
	for i := len(s.state.Deployments) - 1; i >= 0; i-- {
		d := s.state.Deployments[i]
		if count[d.ProjectID]++; count[d.ProjectID] <= maxDeployments || d.Status == DeployActive || d.Status == DeployRunning {
			deployments = append(deployments, d)
		}
	}
	reverse(deployments)
	s.state.Deployments = deployments
}

func reverse[T any](list []T) {
	for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
		list[i], list[j] = list[j], list[i]
	}
}
