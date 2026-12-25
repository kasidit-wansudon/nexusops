package router

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kasidit-wansudon/nexusops/internal/proxy/loadbalancer"
)

// Route represents a subdomain-to-container routing rule.
type Route struct {
	Subdomain   string    `json:"subdomain"`
	Target      string    `json:"target"` // host:port of the backend container
	ProjectID   string    `json:"project_id"`
	Environment string    `json:"environment"`
	Active      bool      `json:"active"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`

	// Backends are the replicas that share the traffic; Target is the first one.
	Backends []Backend `json:"backends"`
	// Static routes come from the settings of the proxy. SetAll leaves them alone.
	Static bool `json:"static"`

	balancer loadbalancer.Balancer
}

// Backend is one replica of a service.
type Backend struct {
	Address string `json:"address"`
	Weight  int    `json:"weight"`
}

// subdomainPattern validates subdomain format: lowercase alphanumeric with optional hyphens,
// no leading/trailing hyphens, max 63 characters per label.
var subdomainPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9\-]{0,61}[a-z0-9])?$`)

// Router manages dynamic subdomain-to-container routing and implements http.Handler
// for reverse proxying requests to the appropriate backend.
type Router struct {
	routes        map[string]*Route
	mu            sync.RWMutex
	defaultTarget string

	// BaseDomain is the domain below which the services are published. When it is
	// empty, the first label of any name with three labels or more counts.
	BaseDomain string
}

// NewRouter creates a new Router with the given default target for unmatched subdomains.
// The defaultTarget should be in host:port format (e.g., "localhost:8080").
func NewRouter(defaultTarget string) *Router {
	return &Router{
		routes:        make(map[string]*Route),
		defaultTarget: defaultTarget,
	}
}

// AddRoute registers a new subdomain route with a single backend. It returns an
// error if the format is invalid or the subdomain already exists.
func (r *Router) AddRoute(subdomain, target, projectID, env string) error {
	if target == "" {
		if err := checkSubdomain(normalize(subdomain)); err != nil {
			return err
		}
		return fmt.Errorf("target cannot be empty")
	}
	route, err := newRoute(Route{
		Subdomain: subdomain, ProjectID: projectID, Environment: env, Backends: []Backend{{Address: target, Weight: 1}},
	}, "")
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.routes[route.Subdomain]; exists {
		return fmt.Errorf("route for subdomain %q already exists", route.Subdomain)
	}
	r.routes[route.Subdomain] = route
	return nil
}

// AddStatic registers a route that only a change of the settings can remove.
func (r *Router) AddStatic(subdomain, target string) error {
	if err := r.AddRoute(subdomain, target, "", ""); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes[normalize(subdomain)].Static = true
	return nil
}

// Set creates or replaces a route. All requests that arrive afterwards go to the
// new backends; requests in progress are finished by the old ones. strategy is
// one of those the loadbalancer package knows, weighted by default.
func (r *Router) Set(wanted Route, strategy string) error {
	route, err := newRoute(wanted, strategy)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.setLocked(route)
}

func (r *Router) setLocked(route *Route) error {
	if old := r.routes[route.Subdomain]; old != nil {
		if old.Static {
			return fmt.Errorf("the subdomain %q belongs to the proxy itself", route.Subdomain)
		}
		route.CreatedAt = old.CreatedAt
	}
	r.routes[route.Subdomain] = route
	return nil
}

// SetAll replaces all routes that are not static. Nothing is changed when one of
// them is invalid.
func (r *Router) SetAll(wanted []Route) error {
	routes := make([]*Route, 0, len(wanted))
	for _, w := range wanted {
		route, err := newRoute(w, "")
		if err != nil {
			return err
		}
		routes = append(routes, route)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	keep := map[string]bool{}
	for _, route := range routes {
		if old := r.routes[route.Subdomain]; old != nil && old.Static {
			return fmt.Errorf("the subdomain %q belongs to the proxy itself", route.Subdomain)
		}
		keep[route.Subdomain] = true
	}
	for name, old := range r.routes {
		if !old.Static && !keep[name] {
			delete(r.routes, name)
		}
	}
	for _, route := range routes {
		// A route that has not changed keeps what is known about its backends.
		if old := r.routes[route.Subdomain]; old != nil && slices.Equal(old.Backends, route.Backends) {
			continue
		}
		_ = r.setLocked(route)
	}
	return nil
}

// CheckBackends marks backends that do not accept connections, so that they get
// no traffic until they do.
func (r *Router) CheckBackends(ctx context.Context) {
	r.mu.RLock()
	balancers := make([]loadbalancer.Balancer, 0, len(r.routes))
	for _, route := range r.routes {
		balancers = append(balancers, route.balancer)
	}
	r.mu.RUnlock()
	for _, b := range balancers {
		b.HealthCheck(ctx)
	}
}

func normalize(subdomain string) string { return strings.ToLower(strings.TrimSpace(subdomain)) }

func checkSubdomain(subdomain string) error {
	if subdomain == "" {
		return fmt.Errorf("subdomain cannot be empty")
	}
	if !subdomainPattern.MatchString(subdomain) {
		return fmt.Errorf("invalid subdomain format %q: must be lowercase alphanumeric with optional hyphens, 1-63 chars", subdomain)
	}
	return nil
}

func newRoute(w Route, strategy string) (*Route, error) {
	w.Subdomain = normalize(w.Subdomain)
	if err := checkSubdomain(w.Subdomain); err != nil {
		return nil, err
	}
	if len(w.Backends) == 0 {
		return nil, fmt.Errorf("route %q has no backends", w.Subdomain)
	}
	if strategy == "" {
		strategy = "weighted"
	}
	balancer, err := loadbalancer.New(strategy)
	if err != nil {
		return nil, err
	}
	for _, b := range w.Backends {
		if _, _, err := net.SplitHostPort(b.Address); err != nil {
			return nil, fmt.Errorf("target %q must be in host:port format", b.Address)
		}
		if b.Weight < 0 {
			return nil, fmt.Errorf("the weight of %s must not be negative", b.Address)
		}
		balancer.AddBackend(&loadbalancer.Backend{Address: b.Address, Weight: b.Weight, Healthy: true})
	}
	now := time.Now().UTC()
	w.Target, w.Active, w.Static, w.balancer = w.Backends[0].Address, true, false, balancer
	w.CreatedAt, w.UpdatedAt = now, now
	return &w, nil
}

// RemoveRoute deletes the route for the specified subdomain.
func (r *Router) RemoveRoute(subdomain string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.routes, strings.ToLower(strings.TrimSpace(subdomain)))
}

// UpdateRoute changes the target backend for an existing subdomain route.
// Returns an error if the subdomain route does not exist or the new target is empty.
func (r *Router) UpdateRoute(subdomain, newTarget string) error {
	if newTarget == "" {
		return fmt.Errorf("new target cannot be empty")
	}
	old, err := r.GetRoute(subdomain)
	if err != nil {
		return err
	}
	return r.Set(Route{
		Subdomain: old.Subdomain, ProjectID: old.ProjectID, Environment: old.Environment,
		Backends: []Backend{{Address: newTarget, Weight: 1}},
	}, "")
}

// GetRoute returns the route associated with the given subdomain.
func (r *Router) GetRoute(subdomain string) (*Route, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	route, exists := r.routes[strings.ToLower(strings.TrimSpace(subdomain))]
	if !exists {
		return nil, fmt.Errorf("route for subdomain %q not found", subdomain)
	}
	return route, nil
}

// Has reports whether a host name leads to a service. Certificates are only
// made for such names.
func (r *Router) Has(host string) bool {
	_, err := r.MatchRoute(host)
	return err == nil
}

// ListRoutes returns all registered routes sorted by subdomain name.
func (r *Router) ListRoutes() []*Route {
	r.mu.RLock()
	defer r.mu.RUnlock()

	routes := make([]*Route, 0, len(r.routes))
	for _, route := range r.routes {
		routes = append(routes, route)
	}
	sort.Slice(routes, func(i, j int) bool {
		return routes[i].Subdomain < routes[j].Subdomain
	})
	return routes
}

// extractSubdomain pulls the first subdomain label from a host string.
// For example, "app.example.com" yields "app", and "example.com" yields "".
func extractSubdomain(host string) string {
	// Strip port if present
	if idx := strings.LastIndex(host, ":"); idx != -1 {
		// Only strip if it looks like a port (after last colon)
		possiblePort := host[idx+1:]
		if _, err := fmt.Sscanf(possiblePort, "%d", new(int)); err == nil {
			host = host[:idx]
		}
	}

	parts := strings.Split(host, ".")
	if len(parts) < 3 {
		// Not enough parts for a subdomain (e.g., "example.com")
		return ""
	}
	return strings.ToLower(parts[0])
}

// MatchRoute extracts the subdomain from the given host and looks up the
// corresponding route. Returns an error if no matching route is found.
func (r *Router) MatchRoute(host string) (*Route, error) {
	subdomain := extractSubdomain(host)
	if r.BaseDomain != "" {
		name, _, err := net.SplitHostPort(host)
		if err != nil {
			name = host
		}
		subdomain, _ = strings.CutSuffix(strings.ToLower(name), "."+r.BaseDomain)
		if subdomain == strings.ToLower(name) {
			subdomain = ""
		}
	}
	if subdomain == "" {
		return nil, fmt.Errorf("no subdomain found in host %q", host)
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	// Direct match first
	if route, exists := r.routes[subdomain]; exists && route.Active {
		return route, nil
	}

	// Try wildcard patterns
	for pattern, route := range r.routes {
		if route.Active && WildcardMatch(pattern, subdomain) {
			return route, nil
		}
	}

	return nil, fmt.Errorf("no route found for subdomain %q", subdomain)
}

// WildcardMatch checks whether a pattern (which may contain '*' wildcards)
// matches the given host string. Each '*' matches zero or more characters.
func WildcardMatch(pattern, host string) bool {
	if pattern == "*" {
		return true
	}
	if !strings.Contains(pattern, "*") {
		return pattern == host
	}

	// Simple wildcard matching using dynamic programming
	pLen := len(pattern)
	hLen := len(host)

	// dp[i][j] means pattern[:i] matches host[:j]
	dp := make([][]bool, pLen+1)
	for i := range dp {
		dp[i] = make([]bool, hLen+1)
	}
	dp[0][0] = true

	// Handle leading wildcards
	for i := 1; i <= pLen; i++ {
		if pattern[i-1] == '*' {
			dp[i][0] = dp[i-1][0]
		}
	}

	for i := 1; i <= pLen; i++ {
		for j := 1; j <= hLen; j++ {
			if pattern[i-1] == '*' {
				dp[i][j] = dp[i-1][j] || dp[i][j-1]
			} else if pattern[i-1] == host[j-1] || pattern[i-1] == '?' {
				dp[i][j] = dp[i-1][j-1]
			}
		}
	}

	return dp[pLen][hLen]
}

// maxReplay is the largest body that is kept to send it to a second backend.
const maxReplay = 64 << 10

// ServeHTTP implements http.Handler. It routes incoming requests based on the
// subdomain extracted from the Host header, reverse-proxying to one of the
// backends of the matched route. If no route matches, the default target is used.
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	route, err := r.MatchRoute(req.Host)
	if err != nil {
		if r.defaultTarget == "" {
			http.Error(w, "no route found and no default target configured", http.StatusBadGateway)
			return
		}
		r.forward(w, req, r.defaultTarget, nil, nil)
		return
	}

	backend, err := route.balancer.Next()
	if err != nil {
		http.Error(w, "the service is not available", http.StatusServiceUnavailable)
		return
	}
	defer func() { route.balancer.Done(backend) }()

	// When the backend cannot be reached at all, nothing has been sent yet: try
	// another one once. This covers the seconds until a health check notices.
	retry := func() bool {
		next, err := route.balancer.Next()
		if err != nil || next.Address == backend.Address {
			if err == nil {
				route.balancer.Done(next)
			}
			return false
		}
		route.balancer.Done(backend)
		backend = next
		return true
	}
	if req.ContentLength != 0 {
		if req.ContentLength < 0 || req.ContentLength > maxReplay {
			retry = nil
		} else {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				http.Error(w, "reading the request failed", http.StatusBadRequest)
				return
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
			again := retry
			retry = func() bool {
				req.Body = io.NopCloser(bytes.NewReader(body))
				return again()
			}
		}
	}
	r.forward(w, req, backend.Address, route, func() string {
		if retry != nil && retry() {
			return backend.Address
		}
		return ""
	})
}

// forward sends a request to a backend. other returns a second address to try
// when the first does not accept the connection, or "".
func (r *Router) forward(w http.ResponseWriter, req *http.Request, address string, route *Route, other func() string) {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = address
			// What the client claims about itself is dropped.
			pr.SetXForwarded()
			for _, h := range []string{"X-Real-Ip", "X-Nexusops-Project", "X-Nexusops-Environment"} {
				pr.Out.Header.Del(h)
			}
			if route != nil && route.ProjectID != "" {
				pr.Out.Header.Set("X-NexusOps-Project", route.ProjectID)
				pr.Out.Header.Set("X-NexusOps-Environment", route.Environment)
			}
		},
		FlushInterval: -1, // pass streams on at once
		ErrorHandler: func(rw http.ResponseWriter, failed *http.Request, err error) {
			var dial *net.OpError
			if other != nil && errors.As(err, &dial) && dial.Op == "dial" {
				if second := other(); second != "" {
					r.forward(rw, req, second, route, nil)
					return
				}
			}
			if failed.Context().Err() == nil {
				log.Printf("proxy: %s%s: %v", req.Host, req.URL.Path, err)
			}
			http.Error(rw, "the service does not answer", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, req)
}
