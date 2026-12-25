package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/spf13/cobra"

	pipelinelog "github.com/kasidit-wansudon/nexusops/internal/pipeline/log"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/parser"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/runner"
	"github.com/kasidit-wansudon/nexusops/internal/platform"
)

func checkPipeline(path string) error {
	p, err := parser.ParseFile(path)
	if err != nil {
		return err
	}
	return errors.Join(parser.Validate(p)...)
}

func (a *app) pipelineCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "pipeline", Short: "Run pipelines and look at them"}

	var branch, file string
	var follow bool
	trigger := &cobra.Command{
		Use: "trigger", Short: "Run the pipeline", Args: cobra.NoArgs,
		Long: "Runs the pipeline in nexusops.yaml of the repository, or the one in a local file.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := a.projectPath()
			if err != nil {
				return err
			}
			req := map[string]string{"branch": branch}
			if file != "" {
				if err := checkPipeline(file); err != nil {
					return err
				}
				data, err := os.ReadFile(file)
				if err != nil {
					return err
				}
				req["config"] = string(data)
			}
			var run platform.Run
			if err := a.call(cmd, http.MethodPost, path+"/pipelines", req, &run); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Pipeline #%d started: %s\n", run.Number, run.ID)
			if follow {
				return a.followRun(cmd, run.ID)
			}
			return nil
		},
	}
	trigger.Flags().StringVarP(&branch, "branch", "b", "", "branch (default: the branch of the project)")
	trigger.Flags().StringVarP(&file, "config", "c", "", "local pipeline file to use instead of the one in the repository")
	trigger.Flags().BoolVarP(&follow, "follow", "f", false, "show the output and wait for the end")
	cmd.AddCommand(trigger)

	var limit int
	list := &cobra.Command{
		Use: "list", Short: "List the last runs", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			name := a.project
			if name == "" {
				cfg, err := projectConfig()
				if err != nil {
					return err
				}
				name = cfg.Name
			}
			var runs []platform.Run
			if err := a.call(cmd, http.MethodGet, fmt.Sprintf("/pipelines?project=%s&limit=%d", url.QueryEscape(name), limit), nil, &runs); err != nil {
				return err
			}
			rows := [][]any{}
			for _, r := range runs {
				rows = append(rows, []any{r.ID, r.Number, r.Status, r.Event, r.Branch, short(r.Commit), duration(r), r.CreatedAt.Local().Format("2006-01-02 15:04")})
			}
			table(cmd.OutOrStdout(), "ID # STATUS EVENT BRANCH COMMIT TIME STARTED", rows)
			return nil
		},
	}
	list.Flags().IntVarP(&limit, "limit", "n", 10, "number of runs")
	cmd.AddCommand(list)

	cmd.AddCommand(&cobra.Command{
		Use: "status ID", Short: "Show a run and its steps", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var r platform.Run
			if err := a.call(cmd, http.MethodGet, "/pipelines/"+url.PathEscape(args[0]), nil, &r); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "%s #%d: %s\n", r.ProjectID, r.Number, r.Status)
			fmt.Fprintf(out, "Branch: %s  Commit: %s %s\n", r.Branch, short(r.Commit), r.CommitMessage)
			if r.Error != "" {
				fmt.Fprintf(out, "Error: %s\n", r.Error)
			}
			if r.Image != "" {
				fmt.Fprintf(out, "Image: %s\n", r.Image)
			}
			if r.WaitsFor != "" {
				fmt.Fprintf(out, "Waits for the end of the rollout in %s\n", r.WaitsFor)
			}
			fmt.Fprintln(out)
			rows := [][]any{}
			for _, s := range r.Steps {
				rows = append(rows, []any{s.StageName, s.StepName, s.Status, s.Duration.Round(100 * time.Millisecond)})
			}
			table(out, "STAGE STEP STATUS TIME", rows)
			return nil
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use: "logs ID", Short: "Show the output of a run, live while it runs", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return a.followRun(cmd, args[0]) },
	})
	cmd.AddCommand(&cobra.Command{
		Use: "cancel ID", Short: "Stop a run", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			err := a.call(cmd, http.MethodPost, "/pipelines/"+url.PathEscape(args[0])+"/cancel", nil, nil)
			if err == nil {
				fmt.Fprintln(cmd.OutOrStdout(), "Stopping")
			}
			return err
		},
	})
	return cmd
}

func short(commit string) string {
	if len(commit) > 8 {
		return commit[:8]
	}
	return commit
}

func duration(r platform.Run) string {
	if r.StartedAt == nil {
		return ""
	}
	end := time.Now()
	if r.FinishedAt != nil {
		end = *r.FinishedAt
	}
	return end.Sub(*r.StartedAt).Round(time.Second).String()
}

// followRun prints the output of a run. It fails when the run does.
func (a *app) followRun(cmd *cobra.Command, id string) error {
	status := ""
	err := a.follow(cmd, "/pipelines/"+url.PathEscape(id)+"/logs/stream", func(event string, data []byte) {
		if event == "end" {
			var end struct{ Status string }
			_ = json.Unmarshal(data, &end)
			status = end.Status
			return
		}
		var line pipelinelog.LogEntry
		if json.Unmarshal(data, &line) == nil {
			if useColor(cmd) {
				fmt.Fprintln(cmd.OutOrStdout(), pipelinelog.FormatANSI(&line))
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), pipelinelog.FormatPlain(&line))
			}
		}
	})
	if err != nil {
		return err
	}
	switch status {
	case "":
		return errCancelled
	case runner.StatusSuccess, runner.StatusSkipped:
		fmt.Fprintf(cmd.OutOrStdout(), "Pipeline: %s\n", status)
		return nil
	}
	return fmt.Errorf("pipeline: %s", status)
}
