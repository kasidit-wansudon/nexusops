package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kasidit-wansudon/nexusops/internal/proxy/router"
)

func TestAdmin(t *testing.T) {
	r := router.NewRouter("")
	require.NoError(t, r.AddStatic("api", "localhost:1"))
	h := Handler(r, "secret", "test")
	call := func(token, method, path, body string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	assert.Equal(t, 200, call("", "GET", "/health", ""))
	for _, token := range []string{"", "wrong"} {
		assert.Equal(t, 401, call(token, "GET", "/routes", ""))
		assert.Equal(t, 401, call(token, "PUT", "/routes", "[]"))
		assert.Equal(t, 401, call(token, "DELETE", "/routes/shop", ""))
	}
	assert.Equal(t, 204, call("secret", "PUT", "/routes/shop", `{"backends":[{"address":"localhost:2","weight":1}],"strategy":"round-robin"}`))
	assert.True(t, r.Has("shop.example.com"))
	assert.Equal(t, 400, call("secret", "PUT", "/routes/shop", `{"backends":[]}`))
	assert.Equal(t, 400, call("secret", "PUT", "/routes/shop", `nonsense`))
	assert.Equal(t, 400, call("secret", "DELETE", "/routes/api", ""))
	assert.Equal(t, 204, call("secret", "DELETE", "/routes/shop", ""))
	assert.False(t, r.Has("shop.example.com"))

	open := httptest.NewRecorder()
	Handler(r, "", "test").ServeHTTP(open, httptest.NewRequest(http.MethodGet, "/routes", nil))
	assert.Equal(t, 401, open.Code, "without a token the interface is closed")
}
