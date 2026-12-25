package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBackfillHonorsRetryAfter(t *testing.T) {
	var attempts atomic.Int32
	var first, second time.Time
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, `{"dataPoints":[]}`
		header := http.Header{"Content-Type": []string{"application/json"}}
		if r.URL.Path == "/token" {
			body = `{"access_token":"access","token_type":"Bearer","expires_in":3600}`
		}
		if strings.HasSuffix(r.URL.Path, "/steps/dataPoints") {
			if attempts.Add(1) == 1 {
				first = time.Now()
				status = http.StatusTooManyRequests
				header.Set("Retry-After", "2")
			} else {
				second = time.Now()
			}
		}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	dir := t.TempDir()
	db, _ := openApp(t, filepath.Join(dir, "db"), filepath.Join(dir, "missing"))
	defer db.Close()
	cfg := syncConfig{tokenPath: filepath.Join(dir, "token"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client}
	if err := saveRefreshToken(cfg.tokenPath, "refresh"); err != nil {
		t.Fatal(err)
	}
	h := application{db: db, now: time.Now, sync: newSleepSync(db, cfg)}.handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/sync", nil))
	if w.Code != http.StatusAccepted {
		t.Fatalf("start: %d", w.Code)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/sync", nil))
		var status struct {
			Running bool `json:"running"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		if !status.Running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sync timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if attempts.Load() != 2 || second.Sub(first) < 1900*time.Millisecond {
		t.Fatalf("retried %d times after %v, expected at least 2 seconds", attempts.Load(), second.Sub(first))
	}
}

func TestHeartHistoryResumesAfterRestart(t *testing.T) {
	var firstPage, nextPage atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, `{"dataPoints":[]}`
		switch {
		case r.URL.Path == "/token":
			body = `{"access_token":"access","token_type":"Bearer","expires_in":3600}`
		case strings.Contains(r.URL.Path, "daily-resting-heart-rate") && r.URL.Query().Get("filter") == "":
			if r.URL.Query().Get("pageToken") == "next" {
				if nextPage.Add(1) == 1 {
					status = http.StatusInternalServerError
					body = `{}`
				} else {
					body = `{"dataPoints":[{"dailyRestingHeartRate":{"date":{"year":2025,"month":1,"day":2},"beatsPerMinute":"62"}}]}`
				}
			} else {
				firstPage.Add(1)
				body = `{"dataPoints":[{"dailyRestingHeartRate":{"date":{"year":2025,"month":1,"day":1},"beatsPerMinute":"60"}}],"nextPageToken":"next"}`
			}
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "db")
	cfg := syncConfig{tokenPath: filepath.Join(dir, "token"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client}
	if err := saveRefreshToken(cfg.tokenPath, "refresh"); err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return time.Date(2026, 1, 10, 12, 0, 0, 0, time.Local) }
	run := func(h http.Handler) string {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/sync", nil))
		if w.Code != http.StatusAccepted {
			t.Fatalf("sync start: %d", w.Code)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			w = httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/sync", nil))
			var v struct {
				Running bool `json:"running"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
				t.Fatal(err)
			}
			if !v.Running {
				return w.Body.String()
			}
			if time.Now().After(deadline) {
				t.Fatal("timeout")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	db, _ := openApp(t, dbPath, filepath.Join(dir, "missing"))
	h := application{db: db, now: now, sync: newSleepSync(db, cfg)}.handler()
	if status := run(h); !strings.Contains(status, "History incomplete") {
		t.Fatalf("missing failure: %s", status)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, _ = openApp(t, dbPath, filepath.Join(dir, "missing"))
	defer db.Close()
	h = application{db: db, now: now, sync: newSleepSync(db, cfg)}.handler()
	if status := run(h); !strings.Contains(status, `"resting-heart-rate":"complete"`) {
		t.Fatalf("missing completion: %s", status)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/resting-heart-rate?range=all", nil))
	if !strings.Contains(w.Body.String(), `"value":60`) || !strings.Contains(w.Body.String(), `"value":62`) {
		t.Fatalf("missing history: %s", w.Body.String())
	}
	if firstPage.Load() != 1 || nextPage.Load() != 2 {
		t.Fatalf("page calls: first=%d next=%d", firstPage.Load(), nextPage.Load())
	}
}
