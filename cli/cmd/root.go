// Package cmd holds the commands of nexusctl.
package cmd

import (
	"github.com/spf13/cobra"
)

// app is what all commands share.
type app struct {
	apiURL      string
	apiKey      string
	project     string
	environment string
}

// NewRootCmd returns the nexusctl command.
func NewRootCmd(version string) *cobra.Command {
	a := &app{}
	root := &cobra.Command{
		Use:   "nexusctl",
		Short: "Control NexusOps from the command line",
		Long: `nexusctl controls a NexusOps server: projects, pipelines, deployments,
variables and logs.

The server and the key are taken from the flags, from NEXUSOPS_URL and
NEXUSOPS_API_KEY, or from what 'nexusctl login' has saved, in this order.
Commands work on the project named in nexusops.yaml unless --project is given.`,
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&a.apiURL, "api-url", "", "address of the server")
	root.PersistentFlags().StringVar(&a.apiKey, "api-key", "", "API key")
	root.PersistentFlags().StringVarP(&a.project, "project", "p", "", "project (default: name in nexusops.yaml)")

	root.AddCommand(
		a.loginCmd(), newInitCmd(), newValidateCmd(), a.projectCmd(), a.pipelineCmd(), a.deployCmd(),
		a.statusCmd(), a.rollbackCmd(), a.scaleCmd(), a.promoteCmd(), a.stopCmd(), a.logsCmd(), a.envCmd(),
	)
	return root
}

func (a *app) environmentFlag(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&a.environment, "env", "e", "production", "environment")
}
