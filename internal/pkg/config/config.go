// Package config reads the settings of the API server from the environment.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// AppConfig holds the settings of the API server.
type AppConfig struct {
	Host    string
	Port    int
	DataDir string // everything the server has to remember lives here

	// PublicURL is the address browsers use for this server; FrontendURL is the
	// address of the dashboard.
	PublicURL   string
	FrontendURL string

	SecretKey     string // encrypts variables and signs API keys; generated when empty
	AdminKey      string // API key of the first owner; generated when empty
	WebhookSecret string
	SessionTTL    time.Duration
	// AllowedUsers may sign in with OAuth: "github:alice=owner,gitlab:bob=viewer".
	AllowedUsers map[string]string

	GitHubClientID string
	GitHubSecret   string
	GitLabClientID string
	GitLabSecret   string
	GitLabURL      string

	Provider      string // where services run by default: docker or kubernetes
	DockerNetwork string // network shared by server, proxy and services
	Kubeconfig    string
	K8sInCluster  bool
	K8sNamespace  string

	RunnerURL   string // empty: pipelines run in the server itself
	RunnerToken string
	MaxRuns     int

	ProxyURL   string // admin address of the proxy; empty: no proxy
	ProxyToken string
	BaseDomain string // services are published as <project>.<BaseDomain>
	BaseScheme string

	CanaryInterval time.Duration
	PreviewTTL     time.Duration

	SlackWebhookURL   string
	DiscordWebhookURL string
	NotifyWebhookURL  string
	NotifySecret      string
}

// Load reads the environment.
func Load() (*AppConfig, error) {
	var errs []error
	number := func(key string, fallback int) int {
		v := os.Getenv(key)
		if v == "" {
			return fallback
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			errs = append(errs, fmt.Errorf("%s: %q is not a positive number", key, v))
		}
		return n
	}
	duration := func(key string, fallback time.Duration) time.Duration {
		v := os.Getenv(key)
		if v == "" {
			return fallback
		}
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("%s: %q is not a duration such as 30s", key, v))
		}
		return d
	}

	cfg := &AppConfig{
		Host:           Env("NEXUS_SERVER_HOST", "127.0.0.1"),
		Port:           number("NEXUS_SERVER_PORT", 8080),
		DataDir:        Env("NEXUS_DATA_DIR", "./data"),
		FrontendURL:    strings.TrimSuffix(Env("NEXUS_FRONTEND_URL", "http://localhost:3000"), "/"),
		SecretKey:      os.Getenv("NEXUS_SECRET_KEY"),
		AdminKey:       os.Getenv("NEXUS_ADMIN_KEY"),
		WebhookSecret:  os.Getenv("NEXUS_WEBHOOK_SECRET"),
		SessionTTL:     duration("NEXUS_SESSION_TTL", 24*time.Hour),
		GitHubClientID: os.Getenv("NEXUS_GITHUB_CLIENT_ID"),
		GitHubSecret:   os.Getenv("NEXUS_GITHUB_SECRET"),
		GitLabClientID: os.Getenv("NEXUS_GITLAB_CLIENT_ID"),
		GitLabSecret:   os.Getenv("NEXUS_GITLAB_SECRET"),
		GitLabURL:      Env("NEXUS_GITLAB_URL", "https://gitlab.com"),
		Provider:       Env("NEXUS_PROVIDER", "docker"),
		DockerNetwork:  os.Getenv("NEXUS_DOCKER_NETWORK"),
		Kubeconfig:     os.Getenv("NEXUS_KUBECONFIG"),
		K8sInCluster:   os.Getenv("NEXUS_K8S_IN_CLUSTER") == "true",
		K8sNamespace:   Env("NEXUS_K8S_NAMESPACE", "default"),
		RunnerURL:      strings.TrimSuffix(os.Getenv("NEXUS_RUNNER_URL"), "/"),
		RunnerToken:    os.Getenv("NEXUS_RUNNER_TOKEN"),
		MaxRuns:        number("NEXUS_MAX_CONCURRENT_RUNS", 2),
		ProxyURL:       strings.TrimSuffix(os.Getenv("NEXUS_PROXY_URL"), "/"),
		ProxyToken:     os.Getenv("NEXUS_PROXY_TOKEN"),
		BaseDomain:     os.Getenv("NEXUS_BASE_DOMAIN"),
		BaseScheme:     Env("NEXUS_BASE_SCHEME", "http"),
		CanaryInterval: duration("NEXUS_CANARY_INTERVAL", 30*time.Second),
		PreviewTTL:     duration("NEXUS_PREVIEW_TTL", 72*time.Hour),

		SlackWebhookURL:   os.Getenv("NEXUS_SLACK_WEBHOOK_URL"),
		DiscordWebhookURL: os.Getenv("NEXUS_DISCORD_WEBHOOK_URL"),
		NotifyWebhookURL:  os.Getenv("NEXUS_NOTIFY_WEBHOOK_URL"),
		NotifySecret:      os.Getenv("NEXUS_NOTIFY_WEBHOOK_SECRET"),
	}
	cfg.PublicURL = strings.TrimSuffix(Env("NEXUS_PUBLIC_URL", fmt.Sprintf("http://localhost:%d", cfg.Port)), "/")

	users, err := ParseUsers(os.Getenv("NEXUS_ALLOWED_USERS"))
	if err != nil {
		errs = append(errs, fmt.Errorf("NEXUS_ALLOWED_USERS: %w", err))
	}
	cfg.AllowedUsers = users

	errs = append(errs, cfg.validate()...)
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *AppConfig) validate() []error {
	var errs []error
	if c.Port > 65535 {
		errs = append(errs, fmt.Errorf("NEXUS_SERVER_PORT: invalid port %d", c.Port))
	}
	if c.Provider != "docker" && c.Provider != "kubernetes" {
		errs = append(errs, fmt.Errorf("NEXUS_PROVIDER: %q is neither docker nor kubernetes", c.Provider))
	}
	if c.AdminKey != "" && (len(c.AdminKey) < 24 || !strings.HasPrefix(c.AdminKey, "nxo_")) {
		errs = append(errs, errors.New("NEXUS_ADMIN_KEY: use at least 24 characters, starting with nxo_"))
	}
	for name, u := range map[string]string{
		"NEXUS_PUBLIC_URL": c.PublicURL, "NEXUS_FRONTEND_URL": c.FrontendURL,
		"NEXUS_RUNNER_URL": c.RunnerURL, "NEXUS_PROXY_URL": c.ProxyURL,
	} {
		if u == "" {
			continue
		}
		if parsed, err := url.Parse(u); err != nil || parsed.Host == "" {
			errs = append(errs, fmt.Errorf("%s: %q is not an address such as http://host:port", name, u))
		}
	}
	// Whoever can talk to these two controls the Docker host.
	if c.RunnerURL != "" && c.RunnerToken == "" {
		errs = append(errs, errors.New("NEXUS_RUNNER_TOKEN is required together with NEXUS_RUNNER_URL"))
	}
	if c.ProxyURL != "" && c.ProxyToken == "" {
		errs = append(errs, errors.New("NEXUS_PROXY_TOKEN is required together with NEXUS_PROXY_URL"))
	}
	return errs
}

// ServerAddr returns the listen address.
func (c *AppConfig) ServerAddr() string {
	return fmt.Sprintf("%s:%d", c.Host, c.Port)
}

// ParseUsers reads a list such as "github:alice=owner,gitlab:bob". The role is
// developer when it is left out.
func ParseUsers(list string) (map[string]string, error) {
	users := map[string]string{}
	for _, entry := range strings.Split(list, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		id, role, found := strings.Cut(entry, "=")
		if !found {
			role = "developer"
		}
		provider, login, _ := strings.Cut(id, ":")
		if (provider != "github" && provider != "gitlab") || login == "" {
			return nil, fmt.Errorf("%q must look like github:login=role", entry)
		}
		switch role {
		case "owner", "admin", "developer", "viewer":
		default:
			return nil, fmt.Errorf("%q: unknown role %q", entry, role)
		}
		users[strings.ToLower(id)] = role
	}
	return users, nil
}

// Env returns an environment variable or a default when it is empty.
func Env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
