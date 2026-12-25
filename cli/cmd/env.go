package cmd

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/kasidit-wansudon/nexusops/internal/project/env"
)

func (a *app) envCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use: "env", Short: "Manage the variables of an environment",
		Long: `Variables are stored encrypted and given to the containers at the next
deployment. Pipelines get those of the environment "build".`,
	}
	cmd.PersistentFlags().StringVarP(&a.environment, "env", "e", "production", "environment")
	path := func(suffix string) (string, error) {
		p, err := a.projectPath()
		return p + suffix + "?environment=" + url.QueryEscape(a.environment), err
	}
	set := func(cmd *cobra.Command, values map[string]string) error {
		p, err := a.projectPath()
		if err != nil {
			return err
		}
		if err := a.call(cmd, http.MethodPut, p+"/env", map[string]any{"environment": a.environment, "variables": values}, nil); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Set %d variables for %s; they are used from the next deployment on\n", len(values), a.environment)
		return nil
	}

	cmd.AddCommand(&cobra.Command{
		Use: "set NAME=VALUE...", Short: "Set variables", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			values := map[string]string{}
			for _, arg := range args {
				name, value, ok := strings.Cut(arg, "=")
				if !ok {
					return fmt.Errorf("%q does not look like NAME=VALUE", arg)
				}
				values[name] = value
			}
			return set(cmd, values)
		},
	}, &cobra.Command{
		Use: "import FILE", Short: "Set all variables of a .env file", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			data, err := os.ReadFile(args[0])
			if err != nil {
				return err
			}
			values, err := parseEnvFile(string(data))
			if err != nil {
				return fmt.Errorf("%s: %w", args[0], err)
			}
			return set(cmd, values)
		},
	}, &cobra.Command{
		Use: "list", Short: "List the variables with masked values", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := path("/env")
			if err != nil {
				return err
			}
			var vars []env.EnvVar
			if err := a.call(cmd, http.MethodGet, p, nil, &vars); err != nil {
				return err
			}
			rows := [][]any{}
			for _, v := range vars {
				rows = append(rows, []any{v.Key, v.Value, v.UpdatedAt.Local().Format("2006-01-02 15:04")})
			}
			table(cmd.OutOrStdout(), "NAME VALUE CHANGED", rows)
			return nil
		},
	}, &cobra.Command{
		Use: "get NAME", Short: "Show one value", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := path("/env/" + url.PathEscape(args[0]))
			if err != nil {
				return err
			}
			var v struct{ Value string }
			if err := a.call(cmd, http.MethodGet, p, nil, &v); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), v.Value)
			return nil
		},
	}, &cobra.Command{
		Use: "delete NAME", Short: "Delete a variable", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := path("/env/" + url.PathEscape(args[0]))
			if err != nil {
				return err
			}
			if err := a.call(cmd, http.MethodDelete, p, nil, nil); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Deleted %s from %s\n", args[0], a.environment)
			return nil
		},
	})

	var output string
	export := &cobra.Command{
		Use: "export", Short: "Write all variables as a .env file", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := path("/env-export")
			if err != nil {
				return err
			}
			var values map[string]string
			if err := a.call(cmd, http.MethodGet, p, nil, &values); err != nil {
				return err
			}
			text := formatEnvFile(values)
			if output == "" {
				fmt.Fprint(cmd.OutOrStdout(), text)
				return nil
			}
			if err := os.WriteFile(output, []byte(text), 0o600); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Wrote %d variables to %s\n", len(values), output)
			return nil
		},
	}
	export.Flags().StringVarP(&output, "output", "o", "", "file (default: the terminal)")
	cmd.AddCommand(export)
	return cmd
}

// parseEnvFile reads lines such as NAME=value, export NAME="a value" and
// comments. Double quotes know \n, \" and \\; single quotes take the text as it is.
func parseEnvFile(text string) (map[string]string, error) {
	values := map[string]string{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !ok {
			return nil, fmt.Errorf("line %d does not look like NAME=VALUE", i+1)
		}
		value = strings.TrimSpace(value)
		switch {
		case strings.HasPrefix(value, `"`):
			quoted, err := strconv.QuotedPrefix(value)
			if err != nil {
				return nil, fmt.Errorf("line %d: the quotes are not closed", i+1)
			}
			value, _ = strconv.Unquote(quoted)
		case strings.HasPrefix(value, "'"):
			end := strings.Index(value[1:], "'")
			if end < 0 {
				return nil, fmt.Errorf("line %d: the quotes are not closed", i+1)
			}
			value = value[1 : end+1]
		default:
			if cut := strings.Index(value, " #"); cut >= 0 {
				value = strings.TrimSpace(value[:cut])
			}
		}
		values[strings.TrimSpace(name)] = value
	}
	return values, nil
}

func formatEnvFile(values map[string]string) string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		fmt.Fprintf(&b, "%s=%q\n", name, values[name])
	}
	return b.String()
}
