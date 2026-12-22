package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSyncStatusWithoutAuthorization(t *testing.T) {
	dir := t.TempDir()
	db, _ := openApp(t, filepath.Join(dir, "health.db"), filepath.Join(dir, "missing.json"))
	defer db.Close()
	app := application{db: db, now: time.Now, sync: newSleepSync(db, syncConfig{tokenPath: filepath.Join(dir, "token.json")})}
	w := httptest.NewRecorder()
	app.handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/sync", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"connection":"disconnected"`) {
		t.Fatalf("status: %d %s", w.Code, w.Body.String())
	}
}

func TestAuthorizationCallbackChecksStateAndPersistsToken(t *testing.T) {
	dir := t.TempDir()
	db, _ := openApp(t, filepath.Join(dir, "db"), filepath.Join(dir, "missing.json"))
	defer db.Close()
	var verifierSeen atomic.Bool
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"dataPoints":[]}`
		if r.URL.Path == "/token" {
			_ = r.ParseForm()
			if r.Form.Get("code_verifier") == "verifier" {
				verifierSeen.Store(true)
			}
			body = `{"access_token":"access","refresh_token":"refresh-secret","token_type":"Bearer","expires_in":3600}`
		}
		if r.URL.Path == "/users/me/identity" {
			body = `{}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	config := syncConfig{tokenPath: filepath.Join(dir, "token.json"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client}
	s := newSleepSync(db, config)
	oauthConfig := oauth2.Config{ClientID: "client", ClientSecret: "secret", RedirectURL: callbackURL, Endpoint: oauth2.Endpoint{TokenURL: config.tokenURL}}
	h := s.callback(oauthConfig, "expected", "verifier", func() {})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "https://localhost:8080/oauth/callback?state=wrong&code=code", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid state: %d", w.Code)
	}
	if _, err := os.Stat(config.tokenPath); !os.IsNotExist(err) {
		t.Fatal("invalid state stored a token")
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "https://localhost:8080/oauth/callback?state=expected&code=code", nil))
	if w.Code != http.StatusOK || !verifierSeen.Load() {
		t.Fatalf("callback: %d %s", w.Code, w.Body.String())
	}
	info, err := os.Stat(config.tokenPath)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("token permissions: %v %v", info, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		running := s.running
		s.mu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sync did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBackfillResumesAfterFailure(t *testing.T) {
	var secondPageCalls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, `{"dataPoints":[]}`
		switch {
		case r.URL.Path == "/token":
			body = `{"access_token":"access","token_type":"Bearer","expires_in":3600}`
		case r.URL.Query().Get("pageToken") == "next":
			if secondPageCalls.Add(1) == 1 {
				status = http.StatusInternalServerError
				body = `{}`
			} else {
				body = `{"dataPoints":[{"dataPointName":"older","sleep":{"interval":{"endTime":"2026-01-01T08:00:00Z","endUtcOffset":"0s"},"summary":{"minutesAsleep":"390"}}}]}`
			}
		case r.URL.Query().Get("filter") == "":
			body = `{"dataPoints":[],"nextPageToken":"next"}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	dir := t.TempDir()
	db, _ := openApp(t, filepath.Join(dir, "db"), filepath.Join(dir, "missing.json"))
	defer db.Close()
	config := syncConfig{tokenPath: filepath.Join(dir, "token.json"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client}
	if err := saveRefreshToken(config.tokenPath, "refresh"); err != nil {
		t.Fatal(err)
	}
	s := newSleepSync(db, config)
	if err := s.doSync(context.Background()); err == nil {
		t.Fatal("expected backfill failure")
	}
	if err := s.doSync(context.Background()); err != nil {
		t.Fatalf("resume: %v", err)
	}
	app := application{db: db, now: func() time.Time { return time.Date(2026, 1, 10, 12, 0, 0, 0, time.Local) }}
	d := findDay(t, requestDays(t, app.handler(), "30d"), "2026-01-01")
	if d.Minutes == nil || *d.Minutes != 390 || secondPageCalls.Load() != 2 {
		t.Fatalf("backfill: %+v, calls %d", d, secondPageCalls.Load())
	}
}

func TestSleepSyncPersistsAcrossRestart(t *testing.T) {
	google := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := ""
		if r.URL.Path == "/token" {
			body = `{"access_token":"new-access","token_type":"Bearer","expires_in":3600}`
		} else if r.Header.Get("Authorization") != "Bearer new-access" {
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		} else {
			body = `{"dataPoints":[{"dataPointName":"synced","sleep":{"interval":{"endTime":"2026-01-09T08:00:00Z","endUtcOffset":"0s"},"summary":{"minutesAsleep":"420"}}}]}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "health.db")
	db, _ := openApp(t, dbPath, filepath.Join(dir, "missing.json"))
	config := syncConfig{tokenPath: filepath.Join(dir, "token.json"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: google}
	if err := saveRefreshToken(config.tokenPath, "refresh"); err != nil {
		t.Fatal(err)
	}
	s := newSleepSync(db, config)
	app := application{db: db, now: func() time.Time { return time.Date(2026, 1, 10, 12, 0, 0, 0, time.Local) }, sync: s}
	h := app.handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/sync", nil))
	if w.Code != http.StatusAccepted {
		t.Fatalf("sync: %d %s", w.Code, w.Body.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/sync", nil))
		var status struct {
			Running     bool   `json:"running"`
			LastSuccess string `json:"last_success"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		if !status.Running && status.LastSuccess != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sync did not finish: %s", w.Body.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, h = openApp(t, dbPath, filepath.Join(dir, "missing.json"))
	defer db.Close()
	d := findDay(t, requestDays(t, h, "30d"), "2026-01-09")
	if d.Minutes == nil || *d.Minutes != 420 {
		t.Fatalf("sync lost on restart: %+v", d)
	}
}

func TestAuthorizationFailurePreservesOfflineData(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.json")
	if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	db, _ := openApp(t, filepath.Join(dir, "health.db"), path)
	defer db.Close()
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	config := syncConfig{tokenPath: filepath.Join(dir, "token.json"), tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client}
	if err := saveRefreshToken(config.tokenPath, "expired"); err != nil {
		t.Fatal(err)
	}
	s := newSleepSync(db, config)
	app := application{db: db, now: func() time.Time { return time.Date(2026, 1, 10, 12, 0, 0, 0, time.Local) }, sync: s}
	h := app.handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/sync", nil))
	deadline := time.Now().Add(5 * time.Second)
	for {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/sync", nil))
		if strings.Contains(w.Body.String(), `"connection":"reconnect"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("missing reconnect state: %s", w.Body.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	d := findDay(t, requestDays(t, h, "30d"), "2026-01-01")
	if d.Minutes == nil || *d.Minutes != 150 {
		t.Fatalf("offline data lost: %+v", d)
	}
}
