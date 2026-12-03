package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestCORSMatching(t *testing.T) {
	c := NewCORS([]string{"http://localhost:3000", "https://*.vercel.app"})
	cases := map[string]bool{
		"http://localhost:3000":         true,
		"https://flash.vercel.app":      true,
		"https://a.b.vercel.app":        true,
		"http://flash.vercel.app":       false,
		"https://vercel.app":            false,
		"https://evil.com/.vercel.app":  false,
		"https://evilvercel.app":        false,
		"https://x.vercel.app.evil.com": false,
		"http://localhost:3001":         false,
		"":                              false,
	}
	for origin, want := range cases {
		if got := c.Allowed(origin); got != want {
			t.Errorf("Allowed(%q) = %v, want %v", origin, got, want)
		}
	}
}

func TestPreflightPrivateNetwork(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(NewCORS([]string{"https://*.vercel.app"}).Handler())
	r.POST("/x", func(c *gin.Context) { c.Status(200) })
	req := httptest.NewRequest(http.MethodOptions, "/x", nil)
	req.Header.Set("Origin", "https://demo.vercel.app")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Private-Network", "true")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d", w.Code)
	}
	if w.Header().Get("Access-Control-Allow-Private-Network") != "true" ||
		w.Header().Get("Access-Control-Allow-Origin") != "https://demo.vercel.app" ||
		!strings.Contains(w.Header().Get("Access-Control-Allow-Headers"), "Idempotency-Key") {
		t.Fatalf("missing CORS headers: %v", w.Header())
	}
}

func TestServerTimingHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(ServerTiming())
	r.GET("/json", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.GET("/status", func(c *gin.Context) { c.Status(204) })
	for _, p := range []string{"/json", "/status"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if !strings.HasPrefix(w.Header().Get("Server-Timing"), "app;dur=") {
			t.Fatalf("%s: missing Server-Timing: %v", p, w.Header())
		}
	}
}
