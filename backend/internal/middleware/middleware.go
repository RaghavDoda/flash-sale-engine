// Package middleware contains the Gin ingress chain: request IDs, timing, metrics, CORS and rate limits.
package middleware

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

const UserIDKey = "user_id"

func RequestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.GetHeader("X-Request-ID")
		if id == "" || len(id) > 64 {
			var b [8]byte
			_, _ = rand.Read(b[:])
			id = hex.EncodeToString(b[:])
		}
		c.Header("X-Request-ID", id)
		c.Set("request_id", id)
		c.Next()
	}
}

func Recovery(log *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if r := recover(); r != nil {
				log.Error("panic", "panic", r, "path", c.Request.URL.Path, "stack", string(debug.Stack()))
				AbortError(c, http.StatusInternalServerError, "INTERNAL", "internal error", 0)
			}
		}()
		c.Next()
	}
}

// AbortError writes the standard error envelope.
func AbortError(c *gin.Context, status int, code, msg string, retryAfter int) {
	if retryAfter > 0 {
		c.Header("Retry-After", strconv.Itoa(retryAfter))
	}
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"code": code, "message": msg}})
}

// timingWriter injects Server-Timing just before headers are flushed.
type timingWriter struct {
	gin.ResponseWriter
	start time.Time
	done  bool
}

func (w *timingWriter) inject() {
	if !w.done {
		w.done = true
		ms := float64(time.Since(w.start).Microseconds()) / 1000
		w.Header().Set("Server-Timing", fmt.Sprintf("app;dur=%.3f", ms))
	}
}

func (w *timingWriter) WriteHeaderNow() {
	w.inject()
	w.ResponseWriter.WriteHeaderNow()
}

func (w *timingWriter) Write(b []byte) (int, error) {
	w.inject()
	return w.ResponseWriter.Write(b)
}

func (w *timingWriter) WriteString(s string) (int, error) {
	w.inject()
	return w.ResponseWriter.WriteString(s)
}

func ServerTiming() gin.HandlerFunc {
	return func(c *gin.Context) {
		w := &timingWriter{ResponseWriter: c.Writer, start: time.Now()}
		c.Writer = w
		c.Next()
		// Bodyless responses are flushed by gin after the chain, bypassing the wrapper.
		if !w.Written() {
			w.inject()
		}
	}
}

// CORS allows exact origins and wildcard subdomain patterns like https://*.vercel.app.
type CORS struct {
	exact    map[string]bool
	suffixes []struct{ scheme, suffix string }
	any      bool
}

func NewCORS(origins []string) *CORS {
	c := &CORS{exact: map[string]bool{}}
	for _, o := range origins {
		o = strings.TrimRight(strings.TrimSpace(o), "/")
		switch {
		case o == "*":
			c.any = true
		case strings.Contains(o, "://*."):
			parts := strings.SplitN(o, "://*", 2)
			c.suffixes = append(c.suffixes, struct{ scheme, suffix string }{parts[0] + "://", parts[1]})
		case o != "":
			c.exact[o] = true
		}
	}
	return c
}

func (c *CORS) Allowed(origin string) bool {
	if origin == "" {
		return false
	}
	if c.any || c.exact[origin] {
		return true
	}
	for _, s := range c.suffixes {
		if strings.HasPrefix(origin, s.scheme) && strings.HasSuffix(origin, s.suffix) {
			host := strings.TrimSuffix(strings.TrimPrefix(origin, s.scheme), s.suffix)
			if host != "" && !strings.ContainsAny(host, "/:@") {
				return true
			}
		}
	}
	return false
}

func (c *CORS) Handler() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		origin := ctx.GetHeader("Origin")
		if !c.Allowed(origin) {
			if ctx.Request.Method == http.MethodOptions && origin != "" {
				ctx.AbortWithStatus(http.StatusForbidden)
				return
			}
			ctx.Next()
			return
		}
		h := ctx.Writer.Header()
		h.Set("Access-Control-Allow-Origin", origin)
		h.Add("Vary", "Origin")
		h.Set("Access-Control-Expose-Headers", "Server-Timing, X-Request-ID, Idempotent-Replayed, Retry-After")
		if ctx.Request.Method == http.MethodOptions {
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key, X-Request-ID")
			h.Set("Access-Control-Max-Age", "600")
			if ctx.GetHeader("Access-Control-Request-Private-Network") == "true" {
				h.Set("Access-Control-Allow-Private-Network", "true")
			}
			ctx.AbortWithStatus(http.StatusNoContent)
			return
		}
		ctx.Next()
	}
}
