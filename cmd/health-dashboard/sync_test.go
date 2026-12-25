package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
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

func TestMetricSyncKeepsFailedStepsAndUpdatesHeartRate(t *testing.T) {
	date := time.Now().In(time.Local).AddDate(0, 0, -1).Format(dateLayout)
	dir := t.TempDir()
	db, _ := openApp(t, filepath.Join(dir, "db"), filepath.Join(dir, "missing.json"))
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO daily_metrics(metric,local_date,value) VALUES('steps',?,1234)`, date); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := 200, `{"dataPoints":[]}`
		switch {
		case r.URL.Path == "/token":
			body = `{"access_token":"access","token_type":"Bearer","expires_in":3600}`
		case strings.Contains(r.URL.Path, "steps/dataPoints:dailyRollUp"):
			var page struct {
				Token string `json:"pageToken"`
			}
			if err := json.NewDecoder(r.Body).Decode(&page); err != nil {
				return nil, err
			}
			if page.Token != "" {
				status, body = 500, `{}`
			} else {
				tm, _ := time.Parse(dateLayout, date)
				body = fmt.Sprintf(`{"rollupDataPoints":[{"civilStartTime":{"date":{"year":%d,"month":%d,"day":%d}},"steps":{"countSum":"0"}}],"nextPageToken":"next"}`, tm.Year(), int(tm.Month()), tm.Day())
			}
		case strings.Contains(r.URL.Path, "daily-resting-heart-rate"):
			tm, _ := time.Parse(dateLayout, date)
			body = fmt.Sprintf(`{"dataPoints":[{"dailyRestingHeartRate":{"date":{"year":%d,"month":%d,"day":%d},"beatsPerMinute":"58"}}]}`, tm.Year(), int(tm.Month()), tm.Day())
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	config := syncConfig{tokenPath: filepath.Join(dir, "token.json"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client}
	if err := saveRefreshToken(config.tokenPath, "refresh"); err != nil {
		t.Fatal(err)
	}
	s := newSleepSync(db, config)
	app := application{db: db, now: time.Now, sync: s}
	h := app.handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/sync", nil))
	if w.Code != http.StatusAccepted {
		t.Fatalf("sync: %d", w.Code)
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
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sync timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(w.Body.String(), `"steps"`) {
		t.Fatalf("missing per-metric status: %s", w.Body.String())
	}
	for _, tc := range []struct{ metric, want string }{{"steps", `"value":1234`}, {"resting-heart-rate", `"value":58`}} {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/"+tc.metric+"?range=30d", nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s missing expected value", tc.metric)
		}
	}
}

func TestStepSyncDistinguishesZeroFromMissing(t *testing.T) {
	today := time.Now().In(time.Local)
	zero := today.AddDate(0, 0, -1)
	missing := today.AddDate(0, 0, -2)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"dataPoints":[]}`
		if r.URL.Path == "/token" {
			body = `{"access_token":"access","token_type":"Bearer","expires_in":3600}`
		}
		if strings.Contains(r.URL.Path, "steps/dataPoints:dailyRollUp") {
			body = fmt.Sprintf(`{"rollupDataPoints":[{"civilStartTime":{"date":{"year":%d,"month":%d,"day":%d}},"steps":{"countSum":"0"}}]}`, zero.Year(), int(zero.Month()), zero.Day())
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	dir := t.TempDir()
	db, _ := openApp(t, filepath.Join(dir, "db"), filepath.Join(dir, "missing.json"))
	defer db.Close()
	config := syncConfig{tokenPath: filepath.Join(dir, "token.json"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client}
	if err := saveRefreshToken(config.tokenPath, "refresh"); err != nil {
		t.Fatal(err)
	}
	s := newSleepSync(db, config)
	h := application{db: db, now: time.Now, sync: s}.handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/api/sync", nil))
	deadline := time.Now().Add(5 * time.Second)
	for {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/api/sync", nil))
		var v struct {
			Running bool `json:"running"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		if !v.Running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sync timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/steps?range=30d", nil))
	var got []metricDay
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for _, d := range got {
		if d.Date == zero.Format(dateLayout) && (d.Value == nil || *d.Value != 0) {
			t.Fatal("recorded zero lost")
		}
		if d.Date == missing.Format(dateLayout) && d.Value != nil {
			t.Fatal("missing day became a value")
		}
	}
}

func TestStepsHistoryIsBackfilled(t *testing.T) {
	old := time.Now().In(time.Local).AddDate(0, 0, -200)
	oldDate := old.Format(dateLayout)
	positive := old.AddDate(0, 0, 1)
	positiveDate := positive.Format(dateLayout)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"dataPoints":[]}`
		switch {
		case r.URL.Path == "/token":
			body = `{"access_token":"access","token_type":"Bearer","expires_in":3600}`
		case strings.HasSuffix(r.URL.Path, "/steps/dataPoints"):
			body = fmt.Sprintf(`{"dataPoints":[{"steps":{"interval":{"startTime":%q,"startUtcOffset":"0s"}}},{"steps":{"interval":{"startTime":%q,"startUtcOffset":"0s"},"count":"4321"}}]}`, old.UTC().Format(time.RFC3339), positive.UTC().Format(time.RFC3339))
		case strings.HasSuffix(r.URL.Path, "/steps/dataPoints:dailyRollUp"):
			var request struct {
				Range struct {
					Start struct {
						Date civilDate `json:"date"`
					} `json:"start"`
					End struct {
						Date civilDate `json:"date"`
					} `json:"end"`
				} `json:"range"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				return nil, err
			}
			start, _ := request.Range.Start.Date.date()
			end, _ := request.Range.End.Date.date()
			var points []string
			if start <= oldDate && oldDate < end {
				points = append(points, fmt.Sprintf(`{"civilStartTime":{"date":{"year":%d,"month":%d,"day":%d}},"steps":{"countSum":"0"}}`, old.Year(), int(old.Month()), old.Day()))
			}
			if start <= positiveDate && positiveDate < end {
				points = append(points, fmt.Sprintf(`{"civilStartTime":{"date":{"year":%d,"month":%d,"day":%d}},"steps":{"countSum":"4321"}}`, positive.Year(), int(positive.Month()), positive.Day()))
			}
			body = `{"rollupDataPoints":[` + strings.Join(points, ",") + `]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	dir := t.TempDir()
	db, _ := openApp(t, filepath.Join(dir, "db"), filepath.Join(dir, "missing.json"))
	defer db.Close()
	config := syncConfig{tokenPath: filepath.Join(dir, "token.json"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client}
	if err := saveRefreshToken(config.tokenPath, "refresh"); err != nil {
		t.Fatal(err)
	}
	s := newSleepSync(db, config)
	h := application{db: db, now: time.Now, sync: s}.handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/api/sync", nil))
	deadline := time.Now().Add(5 * time.Second)
	for {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/api/sync", nil))
		var v struct {
			Running bool `json:"running"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		if !v.Running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sync timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(w.Body.String(), `"steps":"complete"`) {
		t.Fatalf("history did not complete: %s", w.Body.String())
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/steps?range=all", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"value":4321`) {
		t.Fatal("historical steps not available")
	}
	var days []metricDay
	if err := json.Unmarshal(w.Body.Bytes(), &days); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, d := range days {
		if d.Date == oldDate {
			found = true
			if d.Value == nil || *d.Value != 0 {
				t.Fatal("earliest zero-only day was missed")
			}
		}
	}
	if !found {
		t.Fatal("earliest zero-only day was not included")
	}
}

func TestStepDiscoveryResumesAcrossRestart(t *testing.T) {
	old := time.Now().In(time.Local).AddDate(0, 0, -100)
	oldDate := old.Format(dateLayout)
	var first, second atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := 200, `{"dataPoints":[]}`
		switch {
		case r.URL.Path == "/token":
			body = `{"access_token":"access","token_type":"Bearer","expires_in":3600}`
		case strings.HasSuffix(r.URL.Path, "/steps/dataPoints"):
			if r.URL.Query().Get("pageToken") == "next" {
				if second.Add(1) == 1 {
					status, body = 500, `{}`
				}
			} else {
				first.Add(1)
				body = fmt.Sprintf(`{"dataPoints":[{"steps":{"interval":{"startTime":%q,"startUtcOffset":"0s"}}}],"nextPageToken":"next"}`, old.UTC().Format(time.RFC3339))
			}
		case strings.HasSuffix(r.URL.Path, "/steps/dataPoints:dailyRollUp"):
			var v struct {
				Range struct {
					Start struct {
						Date civilDate `json:"date"`
					} `json:"start"`
					End struct {
						Date civilDate `json:"date"`
					} `json:"end"`
				} `json:"range"`
			}
			if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
				return nil, err
			}
			a, _ := v.Range.Start.Date.date()
			b, _ := v.Range.End.Date.date()
			body = `{"rollupDataPoints":[]}`
			if a <= oldDate && oldDate < b {
				body = fmt.Sprintf(`{"rollupDataPoints":[{"civilStartTime":{"date":{"year":%d,"month":%d,"day":%d}},"steps":{"countSum":"3210"}}]}`, old.Year(), int(old.Month()), old.Day())
			}
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "db")
	sample := filepath.Join(dir, "missing.json")
	db, _ := openApp(t, dbPath, sample)
	config := syncConfig{tokenPath: filepath.Join(dir, "token.json"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client}
	if err := saveRefreshToken(config.tokenPath, "refresh"); err != nil {
		t.Fatal(err)
	}
	run := func(db *sql.DB) http.Handler {
		t.Helper()
		s := newSleepSync(db, config)
		h := application{db: db, now: time.Now, sync: s}.handler()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/api/sync", nil))
		deadline := time.Now().Add(5 * time.Second)
		for {
			w = httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("GET", "/api/sync", nil))
			var v struct {
				Running bool `json:"running"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &v)
			if !v.Running {
				return h
			}
			if time.Now().After(deadline) {
				t.Fatal("sync timed out")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	run(db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, _ = openApp(t, dbPath, sample)
	defer db.Close()
	h := run(db)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/steps?range=all", nil))
	if !strings.Contains(w.Body.String(), `"value":3210`) || first.Load() != 1 || second.Load() != 2 {
		t.Fatalf("step discovery did not resume: first=%d second=%d", first.Load(), second.Load())
	}
}

func TestUnverifiedStepHistoryIsRescannedBeforeCompletion(t *testing.T) {
	var scans atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"dataPoints":[]}`
		if r.URL.Path == "/token" {
			body = `{"access_token":"access","token_type":"Bearer","expires_in":3600}`
		}
		if strings.HasSuffix(r.URL.Path, "/steps/dataPoints") {
			scans.Add(1)
			body = `{"dataPoints":[{"steps":{"interval":{"startTime":"2026-01-01T00:00:00Z","startUtcOffset":"0s"},"count":"1"}}]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	dir := t.TempDir()
	db, _ := openApp(t, filepath.Join(dir, "db"), filepath.Join(dir, "missing.json"))
	defer db.Close()
	config := syncConfig{tokenPath: filepath.Join(dir, "token.json"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client}
	if err := saveRefreshToken(config.tokenPath, "refresh"); err != nil {
		t.Fatal(err)
	}
	s := newSleepSync(db, config)
	if err := s.putMetadata(map[string]string{"history_steps_phase": "", "history_steps_status": "Fetched; earliest coverage not yet verified", "history_steps_earliest": "2026-01-01", "history_steps_next": "2026-12-26", "history_steps_end": "2026-12-26", "history_steps_last": time.Now().UTC().Format(time.RFC3339Nano)}); err != nil {
		t.Fatal(err)
	}
	h := application{db: db, now: time.Now, sync: s}.handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/api/sync", nil))
	deadline := time.Now().Add(5 * time.Second)
	for {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/api/sync", nil))
		var v struct {
			Running bool              `json:"running"`
			History map[string]string `json:"history"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		if !v.Running {
			if v.History["steps"] != "complete" || scans.Load() != 1 {
				t.Fatalf("status=%q scans=%d", v.History["steps"], scans.Load())
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("sync timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNoStepIntervalsCompletesHistory(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"dataPoints":[]}`
		if r.URL.Path == "/token" {
			body = `{"access_token":"access","token_type":"Bearer","expires_in":3600}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	dir := t.TempDir()
	db, _ := openApp(t, filepath.Join(dir, "db"), filepath.Join(dir, "missing.json"))
	defer db.Close()
	config := syncConfig{tokenPath: filepath.Join(dir, "token.json"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client}
	if err := saveRefreshToken(config.tokenPath, "refresh"); err != nil {
		t.Fatal(err)
	}
	s := newSleepSync(db, config)
	h := application{db: db, now: time.Now, sync: s}.handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/api/sync", nil))
	deadline := time.Now().Add(5 * time.Second)
	for {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/api/sync", nil))
		var v struct {
			Running bool              `json:"running"`
			History map[string]string `json:"history"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		if !v.Running {
			if v.History["steps"] != "complete" {
				t.Fatalf("empty history status=%q", v.History["steps"])
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("sync timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStepHistoryWithMissingIntervalsStaysIncomplete(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"dataPoints":[]}`
		if r.URL.Path == "/token" {
			body = `{"access_token":"access","token_type":"Bearer","expires_in":3600}`
		}
		if strings.HasSuffix(r.URL.Path, "/steps/dataPoints") {
			body = `{"dataPoints":[{}]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	dir := t.TempDir()
	db, _ := openApp(t, filepath.Join(dir, "db"), filepath.Join(dir, "missing.json"))
	defer db.Close()
	config := syncConfig{tokenPath: filepath.Join(dir, "token.json"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client}
	if err := saveRefreshToken(config.tokenPath, "refresh"); err != nil {
		t.Fatal(err)
	}
	s := newSleepSync(db, config)
	h := application{db: db, now: time.Now, sync: s}.handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/api/sync", nil))
	deadline := time.Now().Add(5 * time.Second)
	for {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/api/sync", nil))
		var v struct {
			Running bool              `json:"running"`
			History map[string]string `json:"history"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		if !v.Running {
			if !strings.Contains(v.History["steps"], "incomplete") {
				t.Fatalf("invalid history was reported as %q", v.History["steps"])
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("sync timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHeartMetricHistoryIsBackfilled(t *testing.T) {
	old := time.Now().In(time.Local).AddDate(0, 0, -200)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"dataPoints":[]}`
		if r.URL.Path == "/token" {
			body = `{"access_token":"access","token_type":"Bearer","expires_in":3600}`
		}
		if strings.Contains(r.URL.Path, "daily-heart-rate-variability") && r.URL.Query().Get("filter") == "" {
			body = fmt.Sprintf(`{"dataPoints":[{"dailyHeartRateVariability":{"date":{"year":%d,"month":%d,"day":%d},"averageHeartRateVariabilityMilliseconds":42.5}}]}`, old.Year(), int(old.Month()), old.Day())
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	dir := t.TempDir()
	db, _ := openApp(t, filepath.Join(dir, "db"), filepath.Join(dir, "missing.json"))
	defer db.Close()
	config := syncConfig{tokenPath: filepath.Join(dir, "token.json"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client}
	if err := saveRefreshToken(config.tokenPath, "refresh"); err != nil {
		t.Fatal(err)
	}
	s := newSleepSync(db, config)
	h := application{db: db, now: time.Now, sync: s}.handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/api/sync", nil))
	deadline := time.Now().Add(5 * time.Second)
	for {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/api/sync", nil))
		var v struct {
			Running bool `json:"running"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		if !v.Running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sync timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/heart-rate-variability?range=all", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"value":42.5`) {
		t.Fatal("historical HRV not available")
	}
}

func TestFailedSleepPageDoesNotPublishPartialUpdate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.json")
	if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	db, _ := openApp(t, filepath.Join(dir, "db"), path)
	defer db.Close()
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := 200, `{"dataPoints":[]}`
		switch {
		case r.URL.Path == "/token":
			body = `{"access_token":"access","token_type":"Bearer","expires_in":3600}`
		case strings.Contains(r.URL.Path, "/sleep/") && r.URL.Query().Get("pageToken") == "next":
			status, body = 500, `{}`
		case strings.Contains(r.URL.Path, "/sleep/"):
			body = `{"dataPoints":[{"dataPointName":"a","sleep":{"interval":{"endTime":"2026-01-02T01:00:00Z","endUtcOffset":"-18000s"},"summary":{"minutesAsleep":"999"}}}],"nextPageToken":"next"}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	config := syncConfig{tokenPath: filepath.Join(dir, "token.json"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client}
	if err := saveRefreshToken(config.tokenPath, "refresh"); err != nil {
		t.Fatal(err)
	}
	s := newSleepSync(db, config)
	h := application{db: db, now: func() time.Time { return time.Date(2026, 1, 10, 12, 0, 0, 0, time.Local) }, sync: s}.handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/api/sync", nil))
	deadline := time.Now().Add(5 * time.Second)
	for {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/api/sync", nil))
		var v struct {
			Running bool `json:"running"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		if !v.Running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sync timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
	d := findDay(t, requestDays(t, h, "30d"), "2026-01-01")
	if d.Minutes == nil || *d.Minutes != 150 {
		t.Fatalf("partial sleep page was published: %+v", d)
	}
}

func TestWeeklyHistoryRefreshUpdatesOlderValue(t *testing.T) {
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var days atomic.Int32
	var value atomic.Int32
	value.Store(58)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"dataPoints":[]}`
		if r.URL.Path == "/token" {
			body = `{"access_token":"access","token_type":"Bearer","expires_in":3600}`
		}
		if strings.Contains(r.URL.Path, "daily-resting-heart-rate") && r.URL.Query().Get("filter") == "" {
			body = fmt.Sprintf(`{"dataPoints":[{"dailyRestingHeartRate":{"date":{"year":2026,"month":1,"day":2},"beatsPerMinute":%q}}]}`, fmt.Sprint(value.Load()))
		}
		if strings.Contains(r.URL.Path, "/sleep/") && r.URL.Query().Get("filter") == "" {
			body = fmt.Sprintf(`{"dataPoints":[{"dataPointName":"old-sleep","sleep":{"interval":{"endTime":"2026-01-02T08:00:00Z","endUtcOffset":"0s"},"summary":{"minutesAsleep":%q}}}]}`, fmt.Sprint(value.Load()))
		}
		if strings.HasSuffix(r.URL.Path, "/steps/dataPoints") {
			body = `{"dataPoints":[{"steps":{"interval":{"startTime":"2026-01-02T08:00:00Z","startUtcOffset":"0s"}}}]}`
		}
		if strings.HasSuffix(r.URL.Path, "/steps/dataPoints:dailyRollUp") {
			var v struct {
				Range struct {
					Start struct {
						Date civilDate `json:"date"`
					} `json:"start"`
					End struct {
						Date civilDate `json:"date"`
					} `json:"end"`
				} `json:"range"`
			}
			if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
				return nil, err
			}
			a, _ := v.Range.Start.Date.date()
			b, _ := v.Range.End.Date.date()
			body = `{"rollupDataPoints":[]}`
			if a <= "2026-01-02" && "2026-01-02" < b {
				body = fmt.Sprintf(`{"rollupDataPoints":[{"civilStartTime":{"date":{"year":2026,"month":1,"day":2}},"steps":{"countSum":%q}}]}`, fmt.Sprint(value.Load()))
			}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	dir := t.TempDir()
	db, _ := openApp(t, filepath.Join(dir, "db"), filepath.Join(dir, "missing.json"))
	defer db.Close()
	clock := func() time.Time { return start.AddDate(0, 0, int(days.Load())) }
	config := syncConfig{tokenPath: filepath.Join(dir, "token.json"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client, now: clock}
	if err := saveRefreshToken(config.tokenPath, "refresh"); err != nil {
		t.Fatal(err)
	}
	s := newSleepSync(db, config)
	h := application{db: db, now: clock, sync: s}.handler()
	run := func() {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/api/sync", nil))
		deadline := time.Now().Add(5 * time.Second)
		for {
			w = httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("GET", "/api/sync", nil))
			var v struct {
				Running bool `json:"running"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &v)
			if !v.Running {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("sync timed out")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	run()
	value.Store(60)
	days.Store(8)
	run()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/resting-heart-rate?range=all", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"value":60`) {
		t.Fatal("weekly refresh did not update older value")
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/steps?range=all", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"value":60`) {
		t.Fatal("weekly refresh did not update older steps")
	}
	d := findDay(t, requestDays(t, h, "all"), "2026-01-02")
	if d.Minutes == nil || *d.Minutes != 60 {
		t.Fatal("weekly refresh did not update older sleep")
	}
}

func TestSchedulerStartsOverdueSync(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"dataPoints":[]}`
		if r.URL.Path == "/token" {
			body = `{"access_token":"access","token_type":"Bearer","expires_in":3600}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	dir := t.TempDir()
	db, _ := openApp(t, filepath.Join(dir, "db"), filepath.Join(dir, "missing.json"))
	defer db.Close()
	config := syncConfig{tokenPath: filepath.Join(dir, "token.json"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client, now: func() time.Time { return now }}
	if err := saveRefreshToken(config.tokenPath, "refresh"); err != nil {
		t.Fatal(err)
	}
	s := newSleepSync(db, config)
	if err := s.putMetadata(map[string]string{"metrics_last_sync": now.Add(-25 * time.Hour).Format(time.RFC3339Nano), "history_steps_last": now.Format(time.RFC3339Nano), "history_resting-heart-rate_last": now.Format(time.RFC3339Nano), "history_heart-rate-variability_last": now.Format(time.RFC3339Nano)}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ticks := make(chan time.Time, 1)
	go s.scheduleTicks(ctx, ticks)
	ticks <- now
	h := application{db: db, now: func() time.Time { return now }, sync: s}.handler()
	deadline := time.Now().Add(5 * time.Second)
	for {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/api/sync", nil))
		var v struct {
			Running bool   `json:"running"`
			Last    string `json:"last_success"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		if !v.Running && v.Last == now.Format(time.RFC3339Nano) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("overdue scheduled sync did not complete")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSchedulerResumesInterruptedStepDiscovery(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	var resumed atomic.Bool
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"dataPoints":[]}`
		if r.URL.Path == "/token" {
			body = `{"access_token":"access","token_type":"Bearer","expires_in":3600}`
		}
		if strings.HasSuffix(r.URL.Path, "/steps/dataPoints") {
			resumed.Store(true)
			body = `{"dataPoints":[{"steps":{"interval":{"startTime":"2026-12-24T00:00:00Z","startUtcOffset":"0s"},"count":"1"}}]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	dir := t.TempDir()
	db, _ := openApp(t, filepath.Join(dir, "db"), filepath.Join(dir, "missing.json"))
	defer db.Close()
	config := syncConfig{tokenPath: filepath.Join(dir, "token.json"), apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client, now: func() time.Time { return now }}
	if err := saveRefreshToken(config.tokenPath, "refresh"); err != nil {
		t.Fatal(err)
	}
	s := newSleepSync(db, config)
	meta := map[string]string{"metrics_last_sync": now.Format(time.RFC3339Nano), "history_steps_phase": "scan", "history_steps_end": "2026-12-26", "sleep_backfill_status": "complete"}
	for _, metric := range []string{"sleep", "steps", "resting-heart-rate", "heart-rate-variability"} {
		meta["history_"+metric+"_last"] = now.Format(time.RFC3339Nano)
	}
	if err := s.putMetadata(meta); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ticks := make(chan time.Time, 1)
	go s.scheduleTicks(ctx, ticks)
	ticks <- now
	h := application{db: db, now: func() time.Time { return now }, sync: s}.handler()
	deadline := time.Now().Add(2 * time.Second)
	for {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/api/sync", nil))
		var v struct {
			Running bool              `json:"running"`
			History map[string]string `json:"history"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		if resumed.Load() && !v.Running && v.History["steps"] == "complete" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("interrupted step discovery did not resume")
		}
		time.Sleep(10 * time.Millisecond)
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

func TestPartialConsentDoesNotDiscardExistingSleepAccess(t *testing.T) {
	dir := t.TempDir()
	db, _ := openApp(t, filepath.Join(dir, "db"), filepath.Join(dir, "missing.json"))
	defer db.Close()
	path := filepath.Join(dir, "token.json")
	if err := saveRefreshToken(path, "existing"); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := fmt.Sprintf(`{"access_token":"new","refresh_token":"new-refresh","token_type":"Bearer","expires_in":3600,"scope":%q}`, activityScope)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	config := syncConfig{tokenPath: path, apiBase: "https://google.test", tokenURL: "https://google.test/token", clientID: "client", clientSecret: "secret", httpClient: client}
	s := newSleepSync(db, config)
	oauthConfig := oauth2.Config{ClientID: "client", ClientSecret: "secret", RedirectURL: callbackURL, Scopes: []string{sleepScope, activityScope, healthMetricsScope}, Endpoint: oauth2.Endpoint{TokenURL: config.tokenURL}}
	w := httptest.NewRecorder()
	s.callback(oauthConfig, "expected", "verifier", func() {}).ServeHTTP(w, httptest.NewRequest("GET", "https://localhost:8080/oauth/callback?state=expected&code=code", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("partial consent: %d", w.Code)
	}
	token, err := s.readToken()
	if err != nil || token != "existing" {
		t.Fatal("existing sleep authorization was discarded")
	}
}

func TestBackfillResumesAfterFailure(t *testing.T) {
	var secondPageCalls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, `{"dataPoints":[]}`
		switch {
		case r.URL.Path == "/token":
			body = `{"access_token":"access","token_type":"Bearer","expires_in":3600}`
		case strings.Contains(r.URL.Path, "/sleep/") && r.URL.Query().Get("pageToken") == "next":
			if secondPageCalls.Add(1) == 1 {
				status = http.StatusInternalServerError
				body = `{}`
			} else {
				body = `{"dataPoints":[{"dataPointName":"older","sleep":{"interval":{"endTime":"2026-01-01T08:00:00Z","endUtcOffset":"0s"},"summary":{"minutesAsleep":"390"}}}]}`
			}
		case strings.Contains(r.URL.Path, "/sleep/") && r.URL.Query().Get("filter") == "":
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
		if strings.Contains(w.Body.String(), `"connection":"reconnect"`) && strings.Contains(w.Body.String(), `"running":false`) {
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
