// The runner executes pipelines for an API server that has no access to Docker
// itself.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/kasidit-wansudon/nexusops/internal/pipeline/artifact"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/cache"
	pipelinelog "github.com/kasidit-wansudon/nexusops/internal/pipeline/log"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/remote"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/runner"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/config"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/docker"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		log.Fatalf("runner: %v", err)
	}
}

func run() error {
	token := os.Getenv("RUNNER_TOKEN")
	if token == "" {
		return errors.New("RUNNER_TOKEN is not set; whoever can send jobs controls the Docker host")
	}
	slots, err := strconv.Atoi(config.Env("RUNNER_MAX_CONCURRENT", "2"))
	if err != nil || slots < 1 {
		return errors.New("RUNNER_MAX_CONCURRENT must be a positive number")
	}
	client, err := docker.NewDockerClient()
	if err != nil {
		return err
	}
	negotiate, cancelNegotiate := context.WithTimeout(context.Background(), 5*time.Second)
	client.Negotiate(negotiate)
	cancelNegotiate()
	dir := config.Env("RUNNER_DATA_DIR", "./data/runner")
	store, err := artifact.NewStore(filepath.Join(dir, "artifacts"))
	if err != nil {
		return err
	}
	buildCache, err := cache.NewCache(filepath.Join(dir, "cache"), 5<<30)
	if err != nil {
		return err
	}
	logs := pipelinelog.NewStreamer(50000)
	jobs := remote.NewServer(remote.Local{Runner: runner.NewRunner(client, logs, store, buildCache), Store: store}, logs, token, slots)

	mux := http.NewServeMux()
	mux.Handle("/", jobs)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "healthy", "version": version, "active_jobs": jobs.Active(), "max_jobs": slots})
	})
	srv := &http.Server{Addr: config.Env("RUNNER_ADDR", "127.0.0.1:8081"), Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		for {
			if err := store.Cleanup(); err != nil {
				log.Printf("runner: old artifacts: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	}()

	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	log.Printf("runner %s listens on %s", version, srv.Addr)
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	jobs.Shutdown(shutdown)
	return srv.Shutdown(shutdown)
}
