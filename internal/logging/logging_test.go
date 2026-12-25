package logging

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLevelFilesAndSafeHTTPMetadata(t *testing.T) {
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	dir := t.TempDir()
	closeLogs := Setup(dir)
	defer closeLogs()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/connect", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if string(b) != "health-secret" {
			t.Error("body changed")
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("response-secret"))
	})
	req := httptest.NewRequest("POST", "https://localhost/api/connect?code=query-secret", strings.NewReader("health-secret"))
	req.Header.Set("Authorization", "Bearer token-secret")
	out := httptest.NewRecorder()
	Handler(mux, false).ServeHTTP(out, req)
	if out.Code != http.StatusCreated || out.Body.String() != "response-secret" {
		t.Fatal("handler response changed")
	}
	tr := Transport{Base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader("response-secret")), Header: make(http.Header)}, nil
	})}
	req = httptest.NewRequest("GET", "https://health.googleapis.com/v4/users/me/identity?token=query-secret", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	slog.Warn("warning event")
	slog.Debug("debug event")
	for _, tc := range []struct{ name, contains string }{{"info.log", "POST /api/connect"}, {"error.log", "google health identity"}, {"warn.log", "warning event"}, {"debug.log", "debug event"}} {
		b, err := os.ReadFile(filepath.Join(dir, tc.name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(b, []byte(tc.contains)) {
			t.Errorf("%s missing %q: %s", tc.name, tc.contains, b)
		}
		for _, secret := range []string{"health-secret", "response-secret", "query-secret", "token-secret"} {
			if bytes.Contains(b, []byte(secret)) {
				t.Errorf("%s leaked %s", tc.name, secret)
			}
		}
	}
}

func TestUnknownRoutesAndTransportErrorsDoNotLeak(t *testing.T) {
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	dir := t.TempDir()
	closeLogs := Setup(dir)
	defer closeLogs()
	Handler(http.NotFoundHandler(), false).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "http://localhost/private-secret?code=secret", nil))
	tr := Transport{Base: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("secret error") })}
	_, _ = tr.RoundTrip(httptest.NewRequest("GET", "https://example.com/private-secret?code=secret", nil))
	for _, name := range []string{"warn.log", "error.log"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte("secret")) {
			t.Fatalf("%s leaked: %s", name, b)
		}
	}
}

func TestUnavailableDirectoryFallsBackToStderr(t *testing.T) {
	oldLogger, oldStderr := slog.Default(), os.Stderr
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = writer
	t.Cleanup(func() { slog.SetDefault(oldLogger); os.Stderr = oldStderr })
	path := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	closeLogs := Setup(filepath.Join(path, "log"))
	slog.Info("fallback event")
	closeLogs()
	_ = writer.Close()
	os.Stderr = oldStderr
	data, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("cannot create log directory")) || !bytes.Contains(data, []byte("fallback event")) {
		t.Fatalf("missing fallback report: %s", data)
	}
}
