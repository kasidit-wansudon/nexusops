package router

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddRouteAndGetRoute(t *testing.T) {
	r := NewRouter("localhost:9090")

	err := r.AddRoute("myapp", "localhost:8080", "proj-1", "production")
	require.NoError(t, err)

	route, err := r.GetRoute("myapp")
	require.NoError(t, err)
	assert.Equal(t, "myapp", route.Subdomain)
	assert.Equal(t, "localhost:8080", route.Target)
	assert.Equal(t, "proj-1", route.ProjectID)
	assert.Equal(t, "production", route.Environment)
	assert.True(t, route.Active)
	assert.False(t, route.CreatedAt.IsZero())
}

func TestAddRouteValidation(t *testing.T) {
	r := NewRouter("localhost:9090")

	tests := []struct {
		name      string
		subdomain string
		target    string
		errMsg    string
	}{
		{"empty subdomain", "", "localhost:8080", "subdomain cannot be empty"},
		{"invalid subdomain format", "MY_APP!", "localhost:8080", "invalid subdomain format"},
		{"empty target", "myapp", "", "target cannot be empty"},
		{"target without port", "myapp", "localhost", "must be in host:port format"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := r.AddRoute(tc.subdomain, tc.target, "proj-1", "dev")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.errMsg)
		})
	}
}

func TestAddRouteDuplicate(t *testing.T) {
	r := NewRouter("localhost:9090")

	err := r.AddRoute("myapp", "localhost:8080", "proj-1", "dev")
	require.NoError(t, err)

	err = r.AddRoute("myapp", "localhost:9090", "proj-2", "staging")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")
}

func TestRemoveRoute(t *testing.T) {
	r := NewRouter("localhost:9090")

	err := r.AddRoute("myapp", "localhost:8080", "proj-1", "dev")
	require.NoError(t, err)

	r.RemoveRoute("myapp")

	_, err = r.GetRoute("myapp")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestUpdateRoute(t *testing.T) {
	r := NewRouter("localhost:9090")

	err := r.AddRoute("myapp", "localhost:8080", "proj-1", "dev")
	require.NoError(t, err)

	err = r.UpdateRoute("myapp", "localhost:9999")
	require.NoError(t, err)

	route, err := r.GetRoute("myapp")
	require.NoError(t, err)
	assert.Equal(t, "localhost:9999", route.Target)

	// Update non-existent
	err = r.UpdateRoute("nonexistent", "localhost:1234")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not found")

	// Update with empty target
	err = r.UpdateRoute("myapp", "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be empty")
}

func TestListRoutes(t *testing.T) {
	r := NewRouter("localhost:9090")

	_ = r.AddRoute("beta", "localhost:8081", "proj-1", "dev")
	_ = r.AddRoute("alpha", "localhost:8082", "proj-2", "staging")

	routes := r.ListRoutes()
	require.Len(t, routes, 2)
	// Should be sorted by subdomain
	assert.Equal(t, "alpha", routes[0].Subdomain)
	assert.Equal(t, "beta", routes[1].Subdomain)
}

func TestWildcardMatch(t *testing.T) {
	tests := []struct {
		name     string
		pattern  string
		host     string
		expected bool
	}{
		{"exact match", "myapp", "myapp", true},
		{"no match", "myapp", "other", false},
		{"star matches all", "*", "anything", true},
		{"prefix wildcard", "*-api", "myapp-api", true},
		{"suffix wildcard", "app-*", "app-v2", true},
		{"middle wildcard", "app-*-v2", "app-staging-v2", true},
		{"empty host star", "*", "", true},
		{"no wildcard mismatch", "abc", "xyz", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := WildcardMatch(tc.pattern, tc.host)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestMatchRoute(t *testing.T) {
	r := NewRouter("localhost:9090")
	_ = r.AddRoute("myapp", "localhost:8080", "proj-1", "production")

	// Successful match
	route, err := r.MatchRoute("myapp.example.com")
	require.NoError(t, err)
	assert.Equal(t, "myapp", route.Subdomain)

	// Match with port in host
	route, err = r.MatchRoute("myapp.example.com:443")
	require.NoError(t, err)
	assert.Equal(t, "myapp", route.Subdomain)

	// No subdomain
	_, err = r.MatchRoute("example.com")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no subdomain found")

	// Unknown subdomain
	_, err = r.MatchRoute("unknown.example.com")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no route found")
}

func TestServeHTTPDefaultTarget(t *testing.T) {
	r := NewRouter("")
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "example.com"
	w := httptest.NewRecorder()

	r.ServeHTTP(w, req)

	// No route found and no default target => bad gateway
	assert.Equal(t, http.StatusBadGateway, w.Code)
	assert.Contains(t, w.Body.String(), "no route found and no default target")
}

func service(t *testing.T, name string, calls *atomic.Int64) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%s %s%s xff=%s project=%s", name, r.Host, r.URL.Path, r.Header.Get("X-Forwarded-For"), r.Header.Get("X-NexusOps-Project"))
		if len(body) > 0 {
			fmt.Fprintf(w, " body=%s", body)
		}
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

func request(r *Router, method, host, body string) *httptest.ResponseRecorder {
	var payload io.Reader
	if body != "" {
		payload = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, "/path", payload)
	req.Host = host
	req.Header.Set("X-Forwarded-For", "6.6.6.6")
	req.Header.Set("X-NexusOps-Project", "forged")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestTrafficFollowsTheWeights(t *testing.T) {
	var old, fresh atomic.Int64
	r := NewRouter("")
	r.BaseDomain = "localhost"
	require.NoError(t, r.Set(Route{Subdomain: "shop", ProjectID: "shop", Backends: []Backend{
		{Address: service(t, "old", &old), Weight: 90}, {Address: service(t, "new", &fresh), Weight: 10},
	}}, ""))
	for i := 0; i < 100; i++ {
		require.Equal(t, 200, request(r, "GET", "shop.localhost:8000", "").Code)
	}
	assert.Equal(t, int64(90), old.Load())
	assert.Equal(t, int64(10), fresh.Load())

	body := request(r, "GET", "shop.localhost", "").Body.String()
	assert.Contains(t, body, "shop.localhost/path", "the service sees the name the visitor used")
	assert.Contains(t, body, "xff=192.0.2.1 project=shop", "what the client claims is dropped")
	assert.Equal(t, 502, request(r, "GET", "shop.example.com", "").Code, "another domain")
	assert.Equal(t, 502, request(r, "GET", "localhost", "").Code)
}

func TestBackendThatIsGone(t *testing.T) {
	var calls atomic.Int64
	gone := httptest.NewServer(http.NotFoundHandler())
	address := strings.TrimPrefix(gone.URL, "http://")
	gone.Close()

	r := NewRouter("")
	alive := service(t, "alive", &calls)
	require.NoError(t, r.Set(Route{Subdomain: "shop", Backends: []Backend{{Address: address, Weight: 1}, {Address: alive, Weight: 1}}}, ""))
	for i := 0; i < 10; i++ {
		w := request(r, "POST", "shop.example.com", "order")
		require.Equal(t, 200, w.Code)
		assert.Contains(t, w.Body.String(), "body=order")
	}
	assert.Equal(t, int64(10), calls.Load())

	r.CheckBackends(context.Background())
	require.NoError(t, r.Set(Route{Subdomain: "dead", Backends: []Backend{{Address: address, Weight: 1}}}, ""))
	assert.Equal(t, 502, request(r, "GET", "dead.example.com", "").Code)
	r.CheckBackends(context.Background())
	assert.Equal(t, 503, request(r, "GET", "dead.example.com", "").Code)
}

func TestSetAll(t *testing.T) {
	r := NewRouter("")
	require.NoError(t, r.AddStatic("api", "localhost:8080"))
	one := Route{Subdomain: "one", Backends: []Backend{{Address: "localhost:1", Weight: 1}}}
	two := Route{Subdomain: "two", Backends: []Backend{{Address: "localhost:2", Weight: 1}}}
	require.NoError(t, r.SetAll([]Route{one, two}))
	assert.Len(t, r.ListRoutes(), 3)
	require.NoError(t, r.SetAll([]Route{two}))
	assert.False(t, r.Has("one.example.com"))
	assert.True(t, r.Has("api.example.com"), "static routes stay")

	assert.Error(t, r.SetAll([]Route{{Subdomain: "api", Backends: one.Backends}}), "nobody takes a static name")
	assert.Error(t, r.Set(Route{Subdomain: "api", Backends: one.Backends}, ""))
	assert.Error(t, r.SetAll([]Route{one, {Subdomain: "none"}}))
	assert.False(t, r.Has("one.example.com"), "all or nothing")
}

func TestLeastConnectionsAreReleased(t *testing.T) {
	var calls atomic.Int64
	r := NewRouter("")
	require.NoError(t, r.Set(Route{Subdomain: "shop", Backends: []Backend{{Address: service(t, "a", &calls)}, {Address: service(t, "b", &calls)}}}, "least-connections"))
	for i := 0; i < 5; i++ {
		request(r, "GET", "shop.example.com", "")
	}
	route, err := r.GetRoute("shop")
	require.NoError(t, err)
	b, err := route.balancer.Next()
	require.NoError(t, err)
	assert.Equal(t, int64(1), b.ActiveConnections, "only this one is active")
	assert.Error(t, r.Set(Route{Subdomain: "x", Backends: []Backend{{Address: "a:1"}}}, "magic"))
}
