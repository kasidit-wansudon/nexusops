package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kasidit-wansudon/nexusops/internal/deploy/strategy"
)

// Route tells the proxy where the traffic for a subdomain goes.
type Route struct {
	Subdomain   string             `json:"subdomain"`
	ProjectID   string             `json:"project_id"`
	Environment string             `json:"environment"`
	Backends    []strategy.Backend `json:"backends"`
}

// ProxyClient changes the routes of the NexusOps proxy.
type ProxyClient struct {
	URL   string
	Token string
}

func (c *ProxyClient) do(ctx context.Context, method, path string, body any) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("proxy: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return fmt.Errorf("proxy: status %d: %s", resp.StatusCode, strings.TrimSpace(string(message)))
	}
	return nil
}

// Set creates or replaces one route.
func (c *ProxyClient) Set(ctx context.Context, r Route) error {
	return c.do(ctx, http.MethodPut, "/routes/"+url.PathEscape(r.Subdomain), r)
}

// SetAll replaces all routes. It is sent regularly, because the proxy forgets
// its routes when it is restarted.
func (c *ProxyClient) SetAll(ctx context.Context, routes []Route) error {
	return c.do(ctx, http.MethodPut, "/routes", routes)
}

// Remove deletes one route.
func (c *ProxyClient) Remove(ctx context.Context, subdomain string) error {
	return c.do(ctx, http.MethodDelete, "/routes/"+url.PathEscape(subdomain), nil)
}
