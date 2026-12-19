package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The examples are synthetic and exercise the same HTTP interface used by the dashboard.
const fixture = `{"start_date":"2026-01-01","end_date_exclusive":"2026-01-11","records":{"sleep":[{"dataPoints":[
 {"dataPointName":"a","sleep":{"interval":{"endTime":"2026-01-02T01:00:00Z","endUtcOffset":"-18000s"},"summary":{"minutesAsleep":"120"}}},
 {"dataPointName":"b","sleep":{"interval":{"endTime":"2026-01-01T20:00:00Z","endUtcOffset":"0s"},"summary":{"minutesAsleep":"30"}}},
 {"dataPointName":"c","sleep":{"interval":{"endTime":"2026-01-02T08:00:00Z","endUtcOffset":"0s"},"summary":{"minutesAsleep":"0"}}},
 {"dataPointName":"d","sleep":{"interval":{"endTime":"2026-01-03T08:00:00Z","endUtcOffset":"0s"},"summary":{"minutesAsleep":"60"}}},
 {"dataPointName":"e","sleep":{"interval":{"endTime":"2026-01-04T08:00:00Z","endUtcOffset":"0s"},"summary":{"minutesAsleep":"90"}}},
 {"dataPointName":"f","sleep":{"interval":{"endTime":"2026-01-05T08:00:00Z","endUtcOffset":"0s"},"summary":{"minutesAsleep":"120"}}},
 {"dataPointName":"g","sleep":{"interval":{"endTime":"2026-01-05T09:00:00Z","endUtcOffset":"0s"},"summary":{}}},
 {"dataPointName":"unknown","sleep":{"interval":{"endTime":"2026-01-07T08:00:00Z","endUtcOffset":"0s"},"summary":{}}},
 {"dataPointName":"h","sleep":{"interval":{"endTime":"2026-01-10T08:00:00Z","endUtcOffset":"0s"},"summary":{"minutesAsleep":"300"}}}
 ]}]}}`

func openApp(t *testing.T, dbPath, samplePath string) (*sql.DB, http.Handler) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = initialize(db, samplePath); err != nil {
		db.Close()
		t.Fatal(err)
	}
	app := application{db: db, now: func() time.Time { return time.Date(2026, 1, 10, 12, 0, 0, 0, time.Local) }}
	return db, app.handler()
}
func requestDays(t *testing.T, h http.Handler, period string) []day {
	t.Helper()
	r := httptest.NewRequest("GET", "/api/sleep?range="+period, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
	}
	var days []day
	if err := json.Unmarshal(w.Body.Bytes(), &days); err != nil {
		t.Fatal(err)
	}
	return days
}
func findDay(t *testing.T, days []day, date string) day {
	t.Helper()
	for _, d := range days {
		if d.Date == date {
			return d
		}
	}
	t.Fatalf("missing day %s", date)
	return day{}
}
func TestSleepDashboardImportAndRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.json")
	dbPath := filepath.Join(dir, "health.db")
	if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	db, h := openApp(t, dbPath, path)
	days := requestDays(t, h, "30d")
	if len(days) != 30 {
		t.Fatalf("got %d days", len(days))
	}
	d := findDay(t, days, "2026-01-01")
	if d.Minutes == nil || *d.Minutes != 150 || d.Incomplete {
		t.Fatalf("wake-date and nap total: %+v", d)
	}
	d = findDay(t, days, "2026-01-02")
	if d.Minutes == nil || *d.Minutes != 0 {
		t.Fatalf("recorded zero: %+v", d)
	}
	d = findDay(t, days, "2026-01-05")
	if d.Minutes == nil || *d.Minutes != 120 || !d.Incomplete {
		t.Fatalf("incomplete total: %+v", d)
	}
	d = findDay(t, days, "2026-01-06")
	if d.Minutes != nil || d.Incomplete {
		t.Fatalf("missing day: %+v", d)
	}
	d = findDay(t, days, "2026-01-07")
	if d.Minutes != nil || !d.Incomplete {
		t.Fatalf("unknown incomplete day: %+v", d)
	}
	d = findDay(t, days, "2026-01-10")
	if !d.InProgress || d.Average != nil {
		t.Fatalf("today or sparse average: %+v", d)
	}
	d = findDay(t, days, "2026-01-04")
	if d.Average == nil || *d.Average != 75 {
		t.Fatalf("average including zero: %+v", d)
	}
	d = findDay(t, days, "2026-01-05")
	if d.Average == nil || *d.Average != 75 {
		t.Fatalf("average must exclude incomplete: %+v", d)
	}
	earlier := application{db: db, now: func() time.Time { return time.Date(2026, 1, 4, 12, 0, 0, 0, time.Local) }}
	if d = findDay(t, requestDays(t, earlier.handler(), "30d"), "2026-01-04"); d.Average != nil {
		t.Fatalf("today must be excluded from average: %+v", d)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Daily sleep") {
		t.Fatalf("dashboard unavailable: %d", w.Code)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	db, h = openApp(t, dbPath, path)
	defer db.Close()
	d = findDay(t, requestDays(t, h, "all"), "2026-01-01")
	if d.Minutes == nil || *d.Minutes != 150 {
		t.Fatalf("restart lost data: %+v", d)
	}
}
func TestFailedImportCanBeRetried(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.json")
	dbPath := filepath.Join(dir, "health.db")
	// Duplicate source identities fail after the first session has been inserted.
	broken := strings.Replace(fixture, `"dataPointName":"b"`, `"dataPointName":"a"`, 1)
	if err := os.WriteFile(path, []byte(broken), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = initialize(db, path); err == nil {
		t.Fatal("expected failed import")
	}
	var count int
	if err = db.QueryRow(`SELECT COUNT(*) FROM sleep_sessions`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("partial import remained: %d %v", count, err)
	}
	if err = os.WriteFile(path, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	if err = initialize(db, path); err != nil {
		t.Fatal(err)
	}
}
func TestRangesAndInvalidRange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.json")
	if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	db, h := openApp(t, filepath.Join(dir, "db"), path)
	defer db.Close()
	for _, tt := range []struct {
		period string
		days   int
	}{{"30d", 30}, {"90d", 90}, {"1y", 365}, {"all", 10}} {
		if got := len(requestDays(t, h, tt.period)); got != tt.days {
			t.Errorf("%s: got %d days, want %d", tt.period, got, tt.days)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/sleep?range=bad", nil))
	if w.Code != 400 {
		t.Fatalf("invalid range: %d", w.Code)
	}
}

func TestCustomDateRange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.json")
	if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	db, h := openApp(t, filepath.Join(dir, "db"), path)
	defer db.Close()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/sleep?range=custom&start=2026-01-04&end=2026-01-06", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("custom range: HTTP %d", w.Code)
	}
	var days []day
	if err := json.Unmarshal(w.Body.Bytes(), &days); err != nil {
		t.Fatal(err)
	}
	if len(days) != 3 || days[0].Date != "2026-01-04" || days[2].Date != "2026-01-06" {
		t.Fatalf("range should include both selected dates: %+v", days)
	}
	if days[0].Average == nil || *days[0].Average != 75 {
		t.Fatalf("average should include earlier days outside the selected range: %+v", days[0])
	}
	for _, query := range []string{
		"start=2026-01-06&end=2026-01-04", "start=2026-02-30&end=2026-03-01",
		"start=2026-01-01", "start=1900-01-01&end=2101-01-01",
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/api/sleep?range=custom&"+query, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: got HTTP %d, want 400", query, w.Code)
		}
	}
}
