// Package api is the HTTP interface of NexusOps.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/kasidit-wansudon/nexusops/internal/auth/oauth"
	monitorlog "github.com/kasidit-wansudon/nexusops/internal/monitor/log"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/crypto"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/ws"
	"github.com/kasidit-wansudon/nexusops/internal/platform"
	projectgit "github.com/kasidit-wansudon/nexusops/internal/project/git"
	"github.com/kasidit-wansudon/nexusops/internal/team/role"
)

const maxBody = 5 << 20

type server struct {
	*platform.Service
	version   string
	providers map[string]oauth.OAuthProvider
}

// New returns the handler of the API server.
func New(s *platform.Service, version string) http.Handler {
	cfg := s.Config()
	a := &server{Service: s, version: version, providers: map[string]oauth.OAuthProvider{}}
	if cfg.GitHubClientID != "" && cfg.GitHubSecret != "" {
		a.providers["github"] = oauth.NewGitHubProvider(oauth.Config{
			ClientID: cfg.GitHubClientID, ClientSecret: cfg.GitHubSecret,
			RedirectURL: cfg.PublicURL + "/auth/github/callback", Scopes: []string{"read:user", "user:email"},
		})
	}
	if cfg.GitLabClientID != "" && cfg.GitLabSecret != "" {
		gitlab := oauth.NewGitLabProvider(oauth.Config{
			ClientID: cfg.GitLabClientID, ClientSecret: cfg.GitLabSecret,
			RedirectURL: cfg.PublicURL + "/auth/gitlab/callback", Scopes: []string{"read_user"},
		})
		gitlab.SetBaseURL(cfg.GitLabURL)
		a.providers["gitlab"] = gitlab
	}

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.CustomRecovery(func(c *gin.Context, err any) {
		log.Printf("nexusops: %s %s: panic: %v", c.Request.Method, c.Request.URL.Path, err)
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
	}), a.measure, a.cors, func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBody)
	})

	// The process answers.
	r.GET("/health", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "healthy", "version": version})
	})
	// Everything it depends on works too.
	r.GET("/ready", func(c *gin.Context) {
		status := http.StatusOK
		components := a.Components()
		for _, comp := range components {
			if comp.Status != platform.HealthHealthy {
				status = http.StatusServiceUnavailable
			}
		}
		c.JSON(status, gin.H{"components": components})
	})
	r.GET("/metrics", gin.WrapH(a.Metrics.Handler()))

	r.GET("/auth/providers", func(c *gin.Context) {
		names := []string{}
		for _, name := range []string{"github", "gitlab"} {
			if a.providers[name] != nil {
				names = append(names, name)
			}
		}
		c.JSON(http.StatusOK, gin.H{"providers": names})
	})
	r.GET("/auth/:provider", a.signIn)
	r.GET("/auth/:provider/callback", a.signedIn)

	r.POST("/api/v1/webhooks/github", a.webhook("github.com"))
	r.POST("/api/v1/webhooks/gitlab", a.webhook(hostOf(cfg.GitLabURL)))
	r.GET("/ws", a.live)

	v1 := r.Group("/api/v1", a.authenticate)
	a.accountRoutes(v1)
	a.projectRoutes(v1)
	a.pipelineRoutes(v1)
	a.deploymentRoutes(v1)
	a.monitoringRoutes(v1)
	r.NoRoute(func(c *gin.Context) { c.JSON(http.StatusNotFound, gin.H{"error": "no such address"}) })
	return r
}

func hostOf(address string) string {
	if u, err := url.Parse(address); err == nil {
		return u.Host
	}
	return address
}

func (a *server) measure(c *gin.Context) {
	start := time.Now()
	c.Next()
	path := c.FullPath()
	if path == "" {
		path = "unknown" // otherwise every wrong address would become a metric
	}
	method := c.Request.Method
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
	default:
		method = "other" // anybody can make up more of them
	}
	a.Metrics.RecordHTTPRequest(method, path, strconv.Itoa(c.Writer.Status()), time.Since(start).Seconds())
}

// cors lets the dashboard, and no other site, read the answers.
func (a *server) cors(c *gin.Context) {
	if origin := c.GetHeader("Origin"); origin != "" && origin == a.Config().FrontendURL {
		c.Header("Access-Control-Allow-Origin", origin)
		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE")
		c.Header("Access-Control-Allow-Headers", "Content-Type, Authorization")
		c.Header("Access-Control-Max-Age", "600")
	}
	c.Header("Vary", "Origin")
	if c.Request.Method == http.MethodOptions {
		c.AbortWithStatus(http.StatusNoContent)
	}
}

func fail(c *gin.Context, err error) {
	status := http.StatusInternalServerError
	var tooLarge *http.MaxBytesError
	switch {
	case errors.Is(err, platform.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, platform.ErrConflict):
		status = http.StatusConflict
	case errors.Is(err, platform.ErrInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, platform.ErrDenied):
		status = http.StatusForbidden
	case errors.As(err, &tooLarge):
		status = http.StatusRequestEntityTooLarge
	default:
		log.Printf("nexusops: %s %s: %v", c.Request.Method, c.Request.URL.Path, err)
	}
	c.AbortWithStatusJSON(status, gin.H{"error": err.Error()})
}

func reply(c *gin.Context, status int, value any, err error) {
	if err != nil {
		fail(c, err)
		return
	}
	if value == nil {
		c.Status(http.StatusNoContent)
		return
	}
	c.JSON(status, value)
}

// read decodes the body of a request. An empty body leaves into as it is.
func read(c *gin.Context, into any) bool {
	if c.Request.ContentLength == 0 {
		return true
	}
	if err := json.NewDecoder(c.Request.Body).Decode(into); err != nil {
		var tooLarge *http.MaxBytesError
		if !errors.As(err, &tooLarge) {
			err = fmt.Errorf("%w: %v", platform.ErrInvalid, err)
		}
		fail(c, err)
		return false
	}
	return true
}

func number(c *gin.Context, name string) int {
	n, _ := strconv.Atoi(c.Query(name))
	return n
}

// ---------------------------------------------------------------------------
// Who asks, and what may they do
// ---------------------------------------------------------------------------

func bearer(r *http.Request) string {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func (a *server) authenticate(c *gin.Context) {
	actor, err := a.Authenticate(bearer(c.Request))
	if err != nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "sign in or send a valid API key"})
		return
	}
	c.Set("actor", actor)
}

func actorOf(c *gin.Context) platform.Actor {
	return c.MustGet("actor").(platform.Actor)
}

// need refuses a request unless the actor has a permission for the project in
// the address. Somebody who may not even read it learns nothing about it.
func (a *server) need(p role.Permission) gin.HandlerFunc {
	return func(c *gin.Context) { a.check(c, c.Param("project"), p) }
}

// needAll asks for a permission on the whole platform.
func (a *server) needAll(p role.Permission) gin.HandlerFunc {
	return func(c *gin.Context) { a.check(c, "", p) }
}

func (a *server) check(c *gin.Context, project string, p role.Permission) bool {
	actor := actorOf(c)
	if a.Allowed(actor, project, p) {
		return true
	}
	if project != "" && !a.Allowed(actor, project, role.ProjectRead) {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("not found: project %q", project)})
		return false
	}
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "not allowed: this needs the permission " + string(p)})
	return false
}

const stateCookie = "nexusops_oauth"

func (a *server) signIn(c *gin.Context) {
	provider := a.providers[c.Param("provider")]
	if provider == nil {
		fail(c, fmt.Errorf("%w: this way to sign in is not set up", platform.ErrNotFound))
		return
	}
	state, err := crypto.GenerateRandomToken(32)
	if err != nil {
		fail(c, err)
		return
	}
	http.SetCookie(c.Writer, &http.Cookie{
		Name: stateCookie, Value: state, Path: "/auth", MaxAge: 600, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: strings.HasPrefix(a.Config().PublicURL, "https://"),
	})
	c.Redirect(http.StatusFound, provider.AuthURL(state))
}

func (a *server) signedIn(c *gin.Context) {
	name := c.Param("provider")
	back := func(key, value string) {
		// The part after # is not sent to any server and appears in no log.
		c.Redirect(http.StatusFound, a.Config().FrontendURL+"/login#"+key+"="+url.QueryEscape(value))
	}
	provider := a.providers[name]
	if provider == nil {
		fail(c, fmt.Errorf("%w: this way to sign in is not set up", platform.ErrNotFound))
		return
	}
	cookie, _ := c.Cookie(stateCookie)
	http.SetCookie(c.Writer, &http.Cookie{Name: stateCookie, Path: "/auth", MaxAge: -1})
	if cookie == "" || subtle.ConstantTimeCompare([]byte(cookie), []byte(c.Query("state"))) != 1 {
		back("error", "The sign-in was not started in this browser or took too long. Please try again.")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	token, err := provider.Exchange(ctx, c.Query("code"))
	if err != nil {
		log.Printf("nexusops: sign-in with %s: %v", name, err)
		back("error", "The sign-in with "+name+" failed.")
		return
	}
	user, err := provider.GetUser(ctx, token.AccessToken)
	if err != nil {
		log.Printf("nexusops: sign-in with %s: %v", name, err)
		back("error", "The sign-in with "+name+" failed.")
		return
	}
	session, err := a.SignIn(name, user)
	if err != nil {
		back("error", err.Error())
		return
	}
	back("token", session.Token)
}

func (a *server) webhook(host string) gin.HandlerFunc {
	return gin.WrapH(projectgit.NewWebhookHandler(a.Config().WebhookSecret, func(e *projectgit.WebhookEvent) {
		// Answer at once: closing a preview takes longer than GitHub waits.
		go a.Webhook(host, e)
	}))
}

// live opens the connection over which dashboards hear about changes. A browser
// sends the token as a subprotocol, because it cannot set headers here.
func (a *server) live(c *gin.Context) {
	token := bearer(c.Request)
	for _, p := range strings.Split(c.GetHeader("Sec-WebSocket-Protocol"), ",") {
		if p = strings.TrimSpace(p); p != "" && p != ws.Subprotocol && token == "" {
			token = p
		}
	}
	actor, err := a.Authenticate(token)
	if err != nil || actor.Project != "" || len(actor.Scope) > 0 {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "sign in or send an API key without limits"})
		return
	}
	a.Hub.HandleWebSocket(c.Writer, c.Request, actor.UserID)
}

// ---------------------------------------------------------------------------
// Server-sent events
// ---------------------------------------------------------------------------

type stream struct{ c *gin.Context }

func openStream(c *gin.Context) stream {
	h := c.Writer.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	c.Writer.WriteHeader(http.StatusOK)
	c.Writer.Flush()
	return stream{c}
}

func (s stream) send(event string, value any) bool {
	defer s.c.Writer.Flush()
	return s.write(event, value)
}

// write does not send at once, so that many events travel together.
func (s stream) write(event string, value any) bool {
	data, err := json.Marshal(value)
	if err != nil {
		return false
	}
	if event != "" {
		fmt.Fprintf(s.c.Writer, "event: %s\n", event)
	}
	_, err = fmt.Fprintf(s.c.Writer, "data: %s\n\n", data)
	return err == nil
}

func (s stream) ping() bool {
	_, err := fmt.Fprint(s.c.Writer, ": still here\n\n")
	s.c.Writer.Flush()
	return err == nil
}

func logQuery(c *gin.Context, service string) (monitorlog.QueryParams, error) {
	q := monitorlog.QueryParams{Service: service, Level: monitorlog.Level(c.Query("level")), Limit: number(c, "tail")}
	if q.Limit <= 0 || q.Limit > 5000 {
		q.Limit = 200
	}
	switch q.Level {
	case "", monitorlog.LevelDebug, monitorlog.LevelInfo, monitorlog.LevelWarn, monitorlog.LevelError:
	default:
		return q, fmt.Errorf("%w: unknown level %q", platform.ErrInvalid, q.Level)
	}
	if since := c.Query("since"); since != "" {
		if d, err := time.ParseDuration(since); err == nil {
			q.From = time.Now().Add(-d)
		} else if t, err := time.Parse(time.RFC3339, since); err == nil {
			q.From = t
		} else {
			return q, fmt.Errorf("%w: since must look like 30m or 2026-01-02T15:04:05Z", platform.ErrInvalid)
		}
	}
	return q, nil
}
