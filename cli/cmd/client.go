package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/kasidit-wansudon/nexusops/cli/config"
	projectconfig "github.com/kasidit-wansudon/nexusops/internal/project/config"
)

const projectFile = "nexusops.yaml"

// connection returns the server and the key to use.
func (a *app) connection() (address, key string, err error) {
	saved, err := config.Load()
	if err != nil {
		return "", "", err
	}
	first := func(values ...string) string {
		for _, v := range values {
			if v != "" {
				return v
			}
		}
		return ""
	}
	address = first(a.apiURL, os.Getenv("NEXUSOPS_URL"), saved.APIURL, "http://localhost:8080")
	key = first(a.apiKey, os.Getenv("NEXUSOPS_API_KEY"))
	if key == "" && address == saved.APIURL {
		key = saved.APIKey // never send a saved key to another server
	}
	if key == "" {
		return "", "", errors.New("no API key: run 'nexusctl login' or set NEXUSOPS_API_KEY")
	}
	return strings.TrimSuffix(address, "/"), key, nil
}

func (a *app) send(ctx context.Context, method, path string, body any) (*http.Response, error) {
	address, key, err := a.connection()
	if err != nil {
		return nil, err
	}
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, address+"/api/v1"+path, payload)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	var problem struct{ Error string }
	if json.NewDecoder(resp.Body).Decode(&problem) != nil || problem.Error == "" {
		problem.Error = resp.Status
	}
	return nil, errors.New(problem.Error)
}

// call sends a request and decodes the answer into out, which may be nil.
func (a *app) call(cmd *cobra.Command, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
	defer cancel()
	resp, err := a.send(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("the server sent an answer that cannot be read: %w", err)
	}
	return nil
}

// follow reads a stream of server-sent events until it ends.
func (a *app) follow(cmd *cobra.Command, path string, onEvent func(event string, data []byte)) error {
	resp, err := a.send(cmd.Context(), http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	event := ""
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if err == io.EOF || cmd.Context().Err() != nil {
				return nil
			}
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			event = ""
		case strings.HasPrefix(line, "event: "):
			event = line[len("event: "):]
		case strings.HasPrefix(line, "data: "):
			onEvent(event, []byte(line[len("data: "):]))
		}
	}
}

// projectConfig reads nexusops.yaml of the current directory.
func projectConfig() (*projectconfig.NexusOpsConfig, error) {
	cfg, err := projectconfig.ParseFile(projectFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("there is no %s here: run 'nexusctl init' or name the project with --project", projectFile)
		}
		return nil, err
	}
	return cfg, projectconfig.Validate(cfg)
}

// projectPath returns the address of the current project.
func (a *app) projectPath() (string, error) {
	name := a.project
	if name == "" {
		cfg, err := projectConfig()
		if err != nil {
			return "", err
		}
		name = cfg.Name
	}
	return "/projects/" + url.PathEscape(name), nil
}

func confirm(cmd *cobra.Command, question string) bool {
	fmt.Fprint(cmd.OutOrStdout(), question+" [y/N] ")
	answer, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true
	}
	fmt.Fprintln(cmd.OutOrStdout(), "Nothing done.")
	return false
}
