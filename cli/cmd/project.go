package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/kasidit-wansudon/nexusops/cli/config"
	"github.com/kasidit-wansudon/nexusops/internal/platform"
)

func table(w io.Writer, header string, rows [][]any) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, strings.ReplaceAll(header, " ", "\t"))
	for _, row := range rows {
		for i, cell := range row {
			if i > 0 {
				fmt.Fprint(tw, "\t")
			}
			if cell == "" {
				cell = "-"
			}
			fmt.Fprint(tw, cell)
		}
		fmt.Fprintln(tw)
	}
	tw.Flush()
}

func (a *app) loginCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "login [server]",
		Short: "Save the server and an API key for later commands",
		Long: `Asks for an API key and saves it, readable only by you, in
~/.nexusops/config.json. Create a key in the dashboard under Settings.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			saved, err := config.Load()
			if err != nil {
				return err
			}
			if len(args) > 0 {
				a.apiURL = strings.TrimSuffix(args[0], "/")
			} else if a.apiURL == "" {
				a.apiURL = saved.APIURL
			}
			if u, err := url.Parse(a.apiURL); err != nil || u.Host == "" {
				return fmt.Errorf("%q is not an address such as https://nexusops.example.com", a.apiURL)
			}
			if a.apiKey == "" {
				fmt.Fprint(cmd.OutOrStdout(), "API key: ")
				if f, ok := cmd.InOrStdin().(*os.File); ok && term.IsTerminal(int(f.Fd())) {
					key, err := term.ReadPassword(int(f.Fd()))
					fmt.Fprintln(cmd.OutOrStdout())
					if err != nil {
						return err
					}
					a.apiKey = string(key)
				} else {
					a.apiKey, _ = bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
				}
				a.apiKey = strings.TrimSpace(a.apiKey)
			}
			var me struct{ User platform.User }
			if err := a.call(cmd, http.MethodGet, "/me", nil, &me); err != nil {
				return fmt.Errorf("the server does not accept this key: %w", err)
			}
			saved.APIURL, saved.APIKey = a.apiURL, a.apiKey
			if err := saved.Save(); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Signed in to %s as %s (%s)\n", a.apiURL, me.User.Name, me.User.Role)
			return nil
		},
	}
}

func (a *app) projectCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "project", Short: "Manage projects"}

	cmd.AddCommand(&cobra.Command{
		Use: "list", Short: "List the projects", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var list []platform.Project
			if err := a.call(cmd, http.MethodGet, "/projects", nil, &list); err != nil {
				return err
			}
			rows := [][]any{}
			for _, p := range list {
				rows = append(rows, []any{p.Name, p.Repository, p.Branch, p.UpdatedAt.Local().Format("2006-01-02 15:04")})
			}
			table(cmd.OutOrStdout(), "NAME REPOSITORY BRANCH CHANGED", rows)
			return nil
		},
	})

	var repository, branch, description string
	create := &cobra.Command{
		Use: "create [name]", Short: "Create a project", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := a.project
			if len(args) > 0 {
				name = args[0]
			}
			if name == "" {
				cfg, err := projectConfig()
				if err != nil {
					return err
				}
				name = cfg.Name
			}
			var p platform.Project
			err := a.call(cmd, http.MethodPost, "/projects", map[string]string{
				"name": name, "repository": repository, "branch": branch, "description": description,
			}, &p)
			if err == nil {
				fmt.Fprintf(cmd.OutOrStdout(), "Created %s\n", p.Name)
			}
			return err
		},
	}
	create.Flags().StringVarP(&repository, "repo", "r", "", "address of the git repository")
	create.Flags().StringVarP(&branch, "branch", "b", "main", "branch that is built after a push")
	create.Flags().StringVarP(&description, "desc", "d", "", "description")
	_ = create.MarkFlagRequired("repo")
	cmd.AddCommand(create)

	cmd.AddCommand(&cobra.Command{
		Use: "info", Short: "Show a project and its environments", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := a.projectPath()
			if err != nil {
				return err
			}
			var p platform.Project
			if err := a.call(cmd, http.MethodGet, path, nil, &p); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "%s\n%s\nRepository: %s (%s)\n\n", p.Name, p.Description, p.Repository, p.Branch)
			var list []platform.Deployment
			if err := a.call(cmd, http.MethodGet, "/deployments?project="+url.QueryEscape(p.ID), nil, &list); err != nil {
				return err
			}
			rows := [][]any{}
			for _, d := range list {
				if d.Status == platform.DeployActive {
					rows = append(rows, []any{d.Environment, fmt.Sprintf("v%d", d.Version), d.Image, d.Health.Status, d.URL})
				}
			}
			table(out, "ENVIRONMENT VERSION IMAGE HEALTH ADDRESS", rows)
			return nil
		},
	})

	var force bool
	remove := &cobra.Command{
		Use: "delete NAME", Short: "Stop all environments of a project and delete it", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !force && !confirm(cmd, fmt.Sprintf("Stop and delete %q with its variables and history?", args[0])) {
				return nil
			}
			err := a.call(cmd, http.MethodDelete, "/projects/"+url.PathEscape(args[0]), nil, nil)
			if err == nil {
				fmt.Fprintf(cmd.OutOrStdout(), "Deleted %s\n", args[0])
			}
			return err
		},
	}
	remove.Flags().BoolVarP(&force, "force", "f", false, "do not ask")
	cmd.AddCommand(remove)
	return cmd
}

func newValidateCmd() *cobra.Command {
	return &cobra.Command{
		Use: "validate", Short: "Check nexusops.yaml", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := projectConfig()
			if err != nil {
				return err
			}
			if err := checkPipeline(projectFile); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s is valid (project %s)\n", projectFile, cfg.Name)
			return nil
		},
	}
}

var errCancelled = errors.New("cancelled")
