// Package logging provides privacy-conscious application and HTTP logging.
package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

// Setup creates per-level JSON logs. Failures are reported to stderr and do not
// prevent the application from running. The returned function closes open files.
func Setup(dir string) func() {
	files := make(map[slog.Level]*os.File)
	if err := os.MkdirAll(dir, 0700); err != nil {
		fmt.Fprintln(os.Stderr, "logging: cannot create log directory:", err)
	} else {
		for _, entry := range []struct {
			level slog.Level
			name  string
		}{{slog.LevelDebug, "debug.log"}, {slog.LevelInfo, "info.log"}, {slog.LevelWarn, "warn.log"}, {slog.LevelError, "error.log"}} {
			f, err := os.OpenFile(dir+string(os.PathSeparator)+entry.name, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				fmt.Fprintf(os.Stderr, "logging: cannot open %s: %v\n", entry.name, err)
				continue
			}
			files[entry.level] = f
		}
	}
	slog.SetDefault(slog.New(&levelHandler{files: files}))
	return func() {
		for _, f := range files {
			if err := f.Close(); err != nil {
				fmt.Fprintln(os.Stderr, "logging: close failed:", err)
			}
		}
	}
}

type levelHandler struct {
	files  map[slog.Level]*os.File
	attrs  []slog.Attr
	groups []string
}

func (h *levelHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *levelHandler) Handle(ctx context.Context, r slog.Record) error {
	level := slog.LevelDebug
	switch {
	case r.Level >= slog.LevelError:
		level = slog.LevelError
	case r.Level >= slog.LevelWarn:
		level = slog.LevelWarn
	case r.Level >= slog.LevelInfo:
		level = slog.LevelInfo
	}
	var out io.Writer = os.Stderr
	if f := h.files[level]; f != nil {
		out = &reportWriter{f}
	}
	var handler slog.Handler = slog.NewJSONHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug})
	if len(h.attrs) > 0 {
		handler = handler.WithAttrs(h.attrs)
	}
	for _, g := range h.groups {
		handler = handler.WithGroup(g)
	}
	return handler.Handle(ctx, r)
}
func (h *levelHandler) WithAttrs(a []slog.Attr) slog.Handler {
	c := *h
	c.attrs = append(append([]slog.Attr(nil), h.attrs...), a...)
	return &c
}
func (h *levelHandler) WithGroup(g string) slog.Handler {
	c := *h
	c.groups = append(append([]string(nil), h.groups...), g)
	return &c
}

type reportWriter struct{ io.Writer }

func (w *reportWriter) Write(p []byte) (int, error) {
	n, e := w.Writer.Write(p)
	if e != nil {
		fmt.Fprintln(os.Stderr, "logging: write failed:", e)
	}
	return n, e
}

// Handler logs only known route patterns; unknown paths and query strings are never logged.
func Handler(next http.Handler, callback bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		defer func() {
			route := "unmatched"
			if callback && r.URL.Path == "/oauth/callback" {
				route = "/oauth/callback"
			} else if !callback {
				route = safeRoute(r.Pattern)
			}
			logHTTP("inbound request", safeMethod(r.Method), route, sw.statusCode(), time.Since(start), false)
		}()
		next.ServeHTTP(sw, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status != 0 {
		return
	}
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}
func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *statusWriter) statusCode() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}
func safeMethod(m string) string {
	switch m {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
		return m
	}
	return "OTHER"
}
func safeRoute(pattern string) string {
	switch pattern {
	case "GET /", "GET /api/sleep", "GET /api/sync", "POST /api/sync", "POST /api/connect", "GET /api/steps", "GET /api/resting-heart-rate", "GET /api/heart-rate-variability":
		return pattern
	}
	return "unmatched"
}
func logHTTP(message, method, route string, status int, duration time.Duration, failed bool) {
	level := slog.LevelInfo
	if failed || status >= 500 {
		level = slog.LevelError
	} else if status >= 400 {
		level = slog.LevelWarn
	}
	slog.Log(context.Background(), level, message, "method", method, "route", route, "status", status, "duration_ms", duration.Milliseconds())
}

// Transport logs an endpoint category, never raw URLs, headers, bodies or errors.
type Transport struct{ Base http.RoundTripper }

func (t Transport) RoundTrip(r *http.Request) (*http.Response, error) {
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	start := time.Now()
	resp, err := base.RoundTrip(r)
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	endpoint := "other"
	if r.URL != nil {
		if r.URL.Hostname() == "oauth2.googleapis.com" {
			endpoint = "oauth token"
		} else if r.URL.Hostname() == "health.googleapis.com" {
			endpoint = "google health"
			if strings.HasSuffix(r.URL.Path, "/identity") {
				endpoint = "google health identity"
			}
		}
	}
	logHTTP("outbound request", safeMethod(r.Method), endpoint, status, time.Since(start), err != nil)
	return resp, err
}
