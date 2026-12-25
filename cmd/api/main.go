// The API server: projects, pipelines, deployments and everything the dashboard
// and nexusctl need.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/kasidit-wansudon/nexusops/internal/api"
	k8sdeploy "github.com/kasidit-wansudon/nexusops/internal/deploy/kubernetes"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/artifact"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/cache"
	pipelinelog "github.com/kasidit-wansudon/nexusops/internal/pipeline/log"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/remote"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/runner"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/config"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/docker"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/k8s"
	"github.com/kasidit-wansudon/nexusops/internal/platform"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		log.Fatalf("api: %v", err)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("settings:\n%w", err)
	}

	logs := pipelinelog.NewStreamer(50000)
	opts := platform.Options{RunLogs: logs}
	if client := connectDocker(cfg.Provider); client != nil {
		opts.Docker = client
		store, err := artifact.NewStore(filepath.Join(cfg.DataDir, "artifacts"))
		if err != nil {
			return err
		}
		buildCache, err := cache.NewCache(filepath.Join(cfg.DataDir, "cache"), 5<<30)
		if err != nil {
			return err
		}
		if cfg.RunnerURL == "" {
			opts.Exec = remote.Local{Runner: runner.NewRunner(client, logs, store, buildCache), Store: store}
			go func() {
				for {
					if err := store.Cleanup(); err != nil {
						log.Printf("api: old artifacts: %v", err)
					}
					time.Sleep(time.Hour)
				}
			}()
		}
	}
	if cfg.RunnerURL != "" {
		opts.Exec = &remote.Client{URL: cfg.RunnerURL, Token: cfg.RunnerToken, Logs: logs}
	}
	if cfg.Kubeconfig != "" || cfg.K8sInCluster {
		client, err := k8s.NewInClusterClient()
		if !cfg.K8sInCluster {
			client, err = k8s.NewK8sClient(cfg.Kubeconfig)
		}
		if err != nil {
			return err
		}
		opts.K8s = k8sdeploy.NewDeployer(client, cfg.K8sNamespace)
	}
	if cfg.ProxyURL != "" {
		opts.Proxy = &platform.ProxyClient{URL: cfg.ProxyURL, Token: cfg.ProxyToken}
	}

	service, adminKey, err := platform.New(cfg, opts)
	if err != nil {
		return err
	}
	if adminKey != "" {
		// Straight to the terminal: this is the only time the key can be read.
		fmt.Printf("\n  Admin key: %s\n  Keep it safe, it is not shown again.\n\n", adminKey)
	}
	service.Start()

	srv := &http.Server{
		Addr: cfg.ServerAddr(), Handler: api.New(service, version),
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute,
		// No limit for writing: log streams stay open.
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	streams, endStreams := context.WithCancel(context.Background())
	defer endStreams()
	srv.RegisterOnShutdown(endStreams)
	srv.Handler = endWith(streams, srv.Handler)

	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	log.Printf("api %s listens on http://%s", version, srv.Addr)
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}

	log.Print("api: stopping")
	shutdown, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	err = srv.Shutdown(shutdown)
	service.Close(shutdown)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}

// endWith ends the requests that are still open, such as log streams, when ctx
// is done. Shutdown would wait for them otherwise.
func endWith(ctx context.Context, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCtx, cancel := context.WithCancel(r.Context())
		defer cancel()
		defer context.AfterFunc(ctx, cancel)()
		h.ServeHTTP(w, r.WithContext(reqCtx))
	})
}

// connectDocker returns the Docker client. A daemon that does not answer yet may
// come back later and is reported by /ready; only a server that deploys to
// Kubernetes does without Docker.
func connectDocker(provider string) *docker.DockerClient {
	client, err := docker.NewDockerClient()
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		err = client.Ping(ctx)
	}
	if err != nil {
		log.Printf("api: Docker does not answer: %v", err)
		if provider == "kubernetes" {
			return nil
		}
	}
	return client
}
