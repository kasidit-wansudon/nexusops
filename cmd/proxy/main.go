// The reverse proxy: it sends <service>.<domain> to the containers that the API
// server has announced.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/acme/autocert"

	"github.com/kasidit-wansudon/nexusops/internal/pkg/config"
	"github.com/kasidit-wansudon/nexusops/internal/proxy/admin"
	"github.com/kasidit-wansudon/nexusops/internal/proxy/ratelimit"
	"github.com/kasidit-wansudon/nexusops/internal/proxy/router"
	proxytls "github.com/kasidit-wansudon/nexusops/internal/proxy/tls"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		log.Fatalf("proxy: %v", err)
	}
}

func run() error {
	token := os.Getenv("PROXY_TOKEN")
	if token == "" {
		return errors.New("PROXY_TOKEN is not set; without it nobody could change the routes")
	}
	rate, err := strconv.ParseFloat(config.Env("PROXY_RATE_LIMIT", "100"), 64)
	if err != nil || rate <= 0 {
		return errors.New("PROXY_RATE_LIMIT must be a positive number of requests per second")
	}

	routes := router.NewRouter(os.Getenv("PROXY_DEFAULT_TARGET"))
	routes.BaseDomain = strings.ToLower(os.Getenv("PROXY_BASE_DOMAIN"))
	for _, entry := range strings.Split(os.Getenv("PROXY_STATIC_ROUTES"), ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		name, target, _ := strings.Cut(entry, "=")
		if err := routes.AddStatic(name, target); err != nil {
			return fmt.Errorf("PROXY_STATIC_ROUTES: %w", err)
		}
	}

	limiter := ratelimit.NewLimiter(rate, int(2*rate)+1)
	services := limiter.Middleware(ratelimit.RemoteAddrKeyFunc)(routes)
	plain := services

	servers := []*http.Server{{
		Addr:              config.Env("PROXY_ADMIN_ADDR", "127.0.0.1:8082"),
		Handler:           admin.Handler(routes, token, version),
		ReadHeaderTimeout: 10 * time.Second,
	}}

	certDir := config.Env("PROXY_CERT_DIR", "./data/certs")
	certs := proxytls.NewManager(certDir, "")
	certs.Allow = routes.Has
	secure := &http.Server{
		Addr: config.Env("PROXY_HTTPS_ADDR", ":443"), Handler: services,
		TLSConfig: certs.GetTLSConfig(), ReadHeaderTimeout: 10 * time.Second,
	}
	toHTTPS := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if i := strings.LastIndex(host, ":"); i > 0 {
			host = host[:i]
		}
		if !routes.Has(host) {
			http.Error(w, "no route found", http.StatusBadGateway)
			return
		}
		http.Redirect(w, r, "https://"+host+r.URL.RequestURI(), http.StatusPermanentRedirect)
	})
	switch mode := config.Env("PROXY_TLS", "off"); mode {
	case "off":
	case "files":
		if err := certs.LoadCertificates(); err != nil {
			return err
		}
		plain = toHTTPS
		servers = append(servers, secure)
	case "acme":
		if routes.BaseDomain == "" {
			return errors.New("PROXY_TLS=acme needs PROXY_BASE_DOMAIN")
		}
		letsEncrypt := &autocert.Manager{
			Prompt: autocert.AcceptTOS,
			Email:  os.Getenv("PROXY_ACME_EMAIL"),
			Cache:  autocert.DirCache(filepath.Join(certDir, "acme")),
			HostPolicy: func(_ context.Context, host string) error {
				if !routes.Has(host) {
					return fmt.Errorf("no service is published as %q", host)
				}
				return nil
			},
		}
		secure.TLSConfig = letsEncrypt.TLSConfig()
		plain = letsEncrypt.HTTPHandler(toHTTPS)
		servers = append(servers, secure)
	default:
		return fmt.Errorf("PROXY_TLS=%q: use off, files or acme", mode)
	}
	servers = append(servers, &http.Server{
		Addr: config.Env("PROXY_HTTP_ADDR", ":80"), Handler: plain,
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Second):
				routes.CheckBackends(ctx)
				limiter.Cleanup(time.Hour)
			}
		}
	}()

	failed := make(chan error, len(servers))
	for _, srv := range servers {
		go func() {
			log.Printf("proxy %s listens on %s", version, srv.Addr)
			var err error
			if srv.TLSConfig != nil {
				err = srv.ListenAndServeTLS("", "")
			} else {
				err = srv.ListenAndServe()
			}
			if !errors.Is(err, http.ErrServerClosed) {
				failed <- fmt.Errorf("%s: %w", srv.Addr, err)
			}
		}()
	}

	var result error
	select {
	case <-ctx.Done():
	case result = <-failed:
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, srv := range servers {
		_ = srv.Shutdown(shutdown)
	}
	return result
}
