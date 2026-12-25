package cmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	monitorlog "github.com/kasidit-wansudon/nexusops/internal/monitor/log"
	"github.com/kasidit-wansudon/nexusops/internal/platform"
)

func (a *app) deployCmd() *cobra.Command {
	var image, strategy string
	var replicas int
	var detach bool
	cmd := &cobra.Command{
		Use: "deploy", Short: "Deploy an image", Args: cobra.NoArgs,
		Long: `Deploys an image. The settings come from the deploy section of nexusops.yaml in
this directory; with --project they are those of the running version. Flags win.

The command waits for the end and fails when the deployment does.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := a.projectPath()
			if err != nil {
				return err
			}
			req := platform.DeployRequest{Environment: a.environment, Image: image}
			if a.project == "" {
				cfg, err := projectConfig()
				if err != nil {
					return err
				}
				req.Spec, req.UseSpecAsIs = platform.SpecFromConfig(cfg.Deploy), true
			}
			if strategy != "" {
				req.Strategy = strategy
			}
			if replicas > 0 {
				req.Replicas = replicas
			}
			var d platform.Deployment
			if err := a.call(cmd, http.MethodPost, path+"/deploy", req, &d); err != nil {
				return err
			}
			return a.finish(cmd, d, detach)
		},
	}
	a.environmentFlag(cmd)
	cmd.Flags().StringVarP(&image, "image", "i", "", "image to deploy")
	cmd.Flags().StringVarP(&strategy, "strategy", "s", "", "rolling, blue-green or canary")
	cmd.Flags().IntVarP(&replicas, "replicas", "r", 0, "number of replicas")
	detachFlag(cmd, &detach)
	_ = cmd.MarkFlagRequired("image")
	return cmd
}

func detachFlag(cmd *cobra.Command, detach *bool) {
	cmd.Flags().BoolVar(detach, "detach", false, "do not wait for the end")
}

// finish waits for the end of a deployment.
func (a *app) finish(cmd *cobra.Command, d platform.Deployment, detach bool) error {
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Deploying %s to %s/%s as v%d (%s, %d replicas)\n", d.Image, d.ProjectID, d.Environment, d.Version, d.Spec.Strategy, d.Spec.Replicas)
	if detach {
		return nil
	}
	for d.Status == platform.DeployRunning {
		select {
		case <-cmd.Context().Done():
			fmt.Fprintln(out, "Not waiting any longer; the deployment goes on.")
			return errCancelled
		case <-time.After(time.Second):
		}
		id := d.ID
		d = platform.Deployment{}
		if err := a.call(cmd, http.MethodGet, "/deployments/"+id, nil, &d); err != nil {
			return err
		}
	}
	if d.Status != platform.DeployActive {
		return fmt.Errorf("the deployment %s: %s", d.Status, d.Error)
	}
	if d.Error != "" {
		return fmt.Errorf("v%d is running, but not as it should: %s", d.Version, d.Error)
	}
	fmt.Fprintf(out, "v%d is running: %s\n", d.Version, d.URL)
	return nil
}

func (a *app) statusCmd() *cobra.Command {
	var watch bool
	var interval time.Duration
	cmd := &cobra.Command{
		Use: "status", Short: "Show what runs in an environment", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := a.projectPath()
			if err != nil {
				return err
			}
			for {
				var s struct{ Latest, Active *platform.Deployment }
				if err := a.call(cmd, http.MethodGet, path+"/status?environment="+url.QueryEscape(a.environment), nil, &s); err != nil {
					return err
				}
				if watch && useColor(cmd) {
					fmt.Fprint(cmd.OutOrStdout(), "\033[H\033[2J")
				}
				printStatus(cmd, s.Latest, s.Active)
				if !watch {
					return nil
				}
				select {
				case <-cmd.Context().Done():
					return nil
				case <-time.After(max(interval, time.Second)):
				}
			}
		},
	}
	a.environmentFlag(cmd)
	cmd.Flags().BoolVarP(&watch, "watch", "w", false, "repeat until Ctrl+C")
	cmd.Flags().DurationVar(&interval, "interval", 5*time.Second, "time between two looks")
	return cmd
}

func printStatus(cmd *cobra.Command, latest, active *platform.Deployment) {
	out := cmd.OutOrStdout()
	if active != nil {
		h := active.Health
		fmt.Fprintf(out, "%s/%s: v%d is %s, %d of %d replicas are ready\n", active.ProjectID, active.Environment, active.Version, h.Status, h.Ready, active.Spec.Replicas)
		fmt.Fprintf(out, "Image:   %s\nAddress: %s\nUse:     %.2f cores, %.0f MiB\n", active.Image, active.URL, h.CPU, h.Memory/(1<<20))
		if h.Message != "" {
			fmt.Fprintf(out, "Problem: %s\n", h.Message)
		}
	} else {
		fmt.Fprintf(out, "%s/%s: nothing is running\n", latest.ProjectID, latest.Environment)
	}
	if latest != nil && (active == nil || latest.ID != active.ID) {
		fmt.Fprintf(out, "Last deployment: v%d of %s, %s\n", latest.Version, latest.Image, latest.Status)
		if latest.Error != "" {
			fmt.Fprintf(out, "  %s\n", latest.Error)
		}
	}
}

func (a *app) rollbackCmd() *cobra.Command {
	var version string
	var force, detach bool
	cmd := &cobra.Command{
		Use: "rollback", Short: "Go back to an earlier version", Args: cobra.NoArgs,
		Long: "Deploys the image and the settings of the last version that worked, or of the version given, again.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := a.projectPath()
			if err != nil {
				return err
			}
			number := 0
			target := "the previous version"
			if version != "" {
				if number, err = strconv.Atoi(strings.TrimPrefix(version, "v")); err != nil || number < 1 {
					return fmt.Errorf("%q is not a version such as v3", version)
				}
				target = fmt.Sprintf("v%d", number)
			}
			if !force && !confirm(cmd, fmt.Sprintf("Take %s back to %s?", a.environment, target)) {
				return nil
			}
			var d platform.Deployment
			err = a.call(cmd, http.MethodPost, path+"/rollback", map[string]any{"environment": a.environment, "version": number}, &d)
			if err != nil {
				return err
			}
			return a.finish(cmd, d, detach)
		},
	}
	a.environmentFlag(cmd)
	cmd.Flags().StringVar(&version, "to", "", "version, for example v3")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "do not ask")
	detachFlag(cmd, &detach)
	return cmd
}

func (a *app) scaleCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use: "scale REPLICAS", Short: "Change the number of replicas", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := a.projectPath()
			if err != nil {
				return err
			}
			n, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("%q is not a number", args[0])
			}
			var d platform.Deployment
			err = a.call(cmd, http.MethodPost, path+"/environments/"+url.PathEscape(a.environment)+"/scale", map[string]int{"replicas": n}, &d)
			if err == nil {
				fmt.Fprintf(cmd.OutOrStdout(), "%s/%s runs with %d replicas\n", d.ProjectID, d.Environment, d.Spec.Replicas)
			}
			return err
		},
	}
	a.environmentFlag(cmd)
	return cmd
}

func (a *app) promoteCmd() *cobra.Command {
	var detach bool
	cmd := &cobra.Command{
		Use: "promote FROM TO", Short: "Deploy what runs in one environment to another", Args: cobra.ExactArgs(2),
		Example: "  nexusctl promote staging production",
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := a.projectPath()
			if err != nil {
				return err
			}
			var d platform.Deployment
			if err := a.call(cmd, http.MethodPost, path+"/promote", map[string]string{"from": args[0], "to": args[1]}, &d); err != nil {
				return err
			}
			return a.finish(cmd, d, detach)
		},
	}
	detachFlag(cmd, &detach)
	return cmd
}

func (a *app) stopCmd() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use: "stop", Short: "Stop an environment", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := a.projectPath()
			if err != nil {
				return err
			}
			if !force && !confirm(cmd, fmt.Sprintf("Stop %s? The service will not be reachable any more.", a.environment)) {
				return nil
			}
			err = a.call(cmd, http.MethodDelete, path+"/environments/"+url.PathEscape(a.environment), nil, nil)
			if err == nil {
				fmt.Fprintf(cmd.OutOrStdout(), "Stopped %s\n", a.environment)
			}
			return err
		},
	}
	a.environmentFlag(cmd)
	cmd.Flags().BoolVarP(&force, "force", "f", false, "do not ask")
	return cmd
}

func (a *app) logsCmd() *cobra.Command {
	var follow bool
	var tail int
	var since, level string
	cmd := &cobra.Command{
		Use: "logs", Short: "Show the output of a running service", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := a.projectPath()
			if err != nil {
				return err
			}
			q := url.Values{"environment": {a.environment}, "tail": {strconv.Itoa(tail)}}
			if since != "" {
				q.Set("since", since)
			}
			if level != "" {
				q.Set("level", level)
			}
			var lines []monitorlog.LogEntry
			if err := a.call(cmd, http.MethodGet, path+"/logs?"+q.Encode(), nil, &lines); err != nil {
				return err
			}
			for _, l := range lines {
				printLine(cmd, l)
			}
			if !follow {
				return nil
			}
			return a.follow(cmd, path+"/logs/stream?"+q.Encode(), func(_ string, data []byte) {
				var l monitorlog.LogEntry
				if json.Unmarshal(data, &l) == nil {
					printLine(cmd, l)
				}
			})
		},
	}
	a.environmentFlag(cmd)
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "go on until Ctrl+C")
	cmd.Flags().IntVarP(&tail, "tail", "n", 100, "number of lines")
	cmd.Flags().StringVar(&since, "since", "", "only lines newer than this, for example 30m")
	cmd.Flags().StringVarP(&level, "level", "l", "", "debug, info, warn or error")
	return cmd
}

func printLine(cmd *cobra.Command, l monitorlog.LogEntry) {
	color, reset := "", ""
	if useColor(cmd) {
		reset = "\033[0m"
		color = map[monitorlog.Level]string{
			monitorlog.LevelError: "\033[31m", monitorlog.LevelWarn: "\033[33m", monitorlog.LevelDebug: "\033[90m",
		}[l.Level]
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s %s%-5s%s %s | %s\n", l.Timestamp.Local().Format("15:04:05"), color, l.Level, reset, l.Labels["replica"], l.Message)
}

func useColor(cmd *cobra.Command) bool {
	f, ok := cmd.OutOrStdout().(*os.File)
	return ok && os.Getenv("NO_COLOR") == "" && term.IsTerminal(int(f.Fd()))
}
