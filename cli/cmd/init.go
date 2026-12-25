package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

// The pipeline of every template; %[1]s is the name of the project.
var templates = map[string]string{
	"go": `name: %[1]s
version: "1.0"

# Steps run in containers with the repository in /workspace.
pipeline:
  stages:
    - name: test
      steps:
        - name: vet
          image: golang:1.26
          commands:
            - go vet ./...
        - name: unit-tests
          image: golang:1.26
          commands:
            - go test ./...
          cache:
            key: go-${CHECKSUM:go.sum}
            paths:
              - /go/pkg/mod

# After the pipeline this Dockerfile is built.
build:
  dockerfile: Dockerfile
  context: .

deploy:
  # Uncomment to deploy every successful push to this environment.
  # on_success: staging
  strategy: rolling
  replicas: 2
  port: 8080
  health_check:
    path: /health
    interval: 10s
    timeout: 5s
    retries: 6
  resources:
    cpu: "500m"
    memory: 256Mi
`,
	"node": `name: %[1]s
version: "1.0"

# Steps run in containers with the repository in /workspace.
pipeline:
  stages:
    - name: test
      steps:
        - name: tests
          image: node:22-alpine
          commands:
            - npm ci
            - npm test
          cache:
            key: npm-${CHECKSUM:package-lock.json}
            paths:
              - /root/.npm

# After the pipeline this Dockerfile is built.
build:
  dockerfile: Dockerfile
  context: .

deploy:
  # Uncomment to deploy every successful push to this environment.
  # on_success: staging
  strategy: rolling
  replicas: 2
  port: 3000
  health_check:
    path: /health
    interval: 10s
    timeout: 5s
    retries: 6
`,
	"laravel": `name: %[1]s
version: "1.0"

# Steps run in containers with the repository in /workspace.
pipeline:
  stages:
    - name: test
      steps:
        - name: tests
          image: composer:2
          commands:
            - composer install --no-interaction
            - php artisan test
          env:
            APP_ENV: testing
            DB_CONNECTION: sqlite
            DB_DATABASE: ":memory:"
          cache:
            key: composer-${CHECKSUM:composer.lock}
            paths:
              - /tmp/cache

# After the pipeline this Dockerfile is built.
build:
  dockerfile: Dockerfile
  context: .

deploy:
  # Uncomment to deploy every successful push to this environment.
  # on_success: staging
  strategy: blue-green
  replicas: 2
  port: 8000
  health_check:
    path: /up
    interval: 10s
    timeout: 5s
    retries: 6
`,
}

func newInitCmd() *cobra.Command {
	var force bool
	var template string
	cmd := &cobra.Command{
		Use: "init [name]", Short: "Write a nexusops.yaml for this directory", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			content, ok := templates[template]
			if !ok {
				return fmt.Errorf("unknown template %q (go, node, laravel)", template)
			}
			name := ""
			if len(args) > 0 {
				name = args[0]
			} else {
				dir, err := os.Getwd()
				if err != nil {
					return err
				}
				name = projectName(filepath.Base(dir))
			}
			if name == "" || name != projectName(name) {
				return fmt.Errorf("%q is not a valid name: use up to 40 of a-z, 0-9 and hyphens", name)
			}
			mode := os.O_WRONLY | os.O_CREATE | os.O_EXCL
			if force {
				mode = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
			}
			f, err := os.OpenFile(projectFile, mode, 0o644)
			if err != nil {
				if os.IsExist(err) {
					return fmt.Errorf("%s exists already (--force replaces it)", projectFile)
				}
				return err
			}
			defer f.Close()
			if _, err := fmt.Fprintf(f, content, name); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Wrote %s for %s\n\nNext:\n  nexusctl project create --repo <address of the git repository>\n  nexusctl pipeline trigger --follow\n", projectFile, name)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "replace an existing file")
	cmd.Flags().StringVarP(&template, "template", "t", "go", "go, node or laravel")
	return cmd
}

// projectName turns a directory name into a valid project name.
func projectName(dir string) string {
	name := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		}
		return '-'
	}, strings.ToLower(dir))
	name = strings.Trim(name, "-")
	if len(name) > 40 {
		name = strings.Trim(name[:40], "-")
	}
	return name
}
