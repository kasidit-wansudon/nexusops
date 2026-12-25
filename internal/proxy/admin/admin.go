// Package admin is the interface over which the API server changes the routes of
// the proxy.
package admin

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/kasidit-wansudon/nexusops/internal/proxy/router"
)

// Handler returns the admin interface. Everything but /health needs the token.
func Handler(r *router.Router, token, version string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"status": "healthy", "version": version, "routes": len(r.ListRoutes())})
	})

	routes := http.NewServeMux()
	routes.HandleFunc("GET /routes", func(w http.ResponseWriter, _ *http.Request) { reply(w, r.ListRoutes()) })
	routes.HandleFunc("PUT /routes", func(w http.ResponseWriter, req *http.Request) {
		var wanted []router.Route
		if !read(w, req, &wanted) {
			return
		}
		finish(w, r.SetAll(wanted))
	})
	routes.HandleFunc("PUT /routes/{subdomain}", func(w http.ResponseWriter, req *http.Request) {
		var wanted struct {
			router.Route
			Strategy string `json:"strategy"`
		}
		if !read(w, req, &wanted) {
			return
		}
		wanted.Subdomain = req.PathValue("subdomain")
		finish(w, r.Set(wanted.Route, wanted.Strategy))
	})
	routes.HandleFunc("DELETE /routes/{subdomain}", func(w http.ResponseWriter, req *http.Request) {
		if route, err := r.GetRoute(req.PathValue("subdomain")); err == nil && route.Static {
			http.Error(w, "this route belongs to the proxy itself", http.StatusBadRequest)
			return
		}
		r.RemoveRoute(req.PathValue("subdomain"))
		finish(w, nil)
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		given := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		if token == "" || subtle.ConstantTimeCompare([]byte(given), []byte(token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		routes.ServeHTTP(w, req)
	})
	return mux
}

func reply(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func read(w http.ResponseWriter, req *http.Request, into any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<20)).Decode(into); err != nil {
		http.Error(w, "invalid body: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func finish(w http.ResponseWriter, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
