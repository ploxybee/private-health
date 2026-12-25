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

func TestDashboardStartsWithoutSample(t *testing.T) {
	dir := t.TempDir()
	db, h := openApp(t, filepath.Join(dir, "health.db"), filepath.Join(dir, "missing.json"))
	defer db.Close()
	if days := requestDays(t, h, "all"); len(days) != 1 || days[0].Minutes != nil {
		t.Fatalf("empty dashboard: %+v", days)
	}
}

func TestDashboardCanImportSampleAfterStartingEmpty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.json")
	dbPath := filepath.Join(dir, "health.db")
	db, _ := openApp(t, dbPath, path)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	db, h := openApp(t, dbPath, path)
	defer db.Close()
	d := findDay(t, requestDays(t, h, "all"), "2026-01-01")
	if d.Minutes == nil || *d.Minutes != 150 {
		t.Fatalf("sample was not imported after starting empty: %+v", d)
	}
}

func TestLateSampleDoesNotOverwriteSyncedMetric(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.json")
	dbPath := filepath.Join(dir, "db")
	db, _ := openApp(t, dbPath, path)
	if _, err := db.Exec(`INSERT INTO daily_metrics(metric,local_date,value) VALUES('resting-heart-rate','2026-01-02',75)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	content := strings.Replace(fixture, `"records":{"sleep"`, `"records":{"daily-resting-heart-rate":[{"dataPoints":[{"dailyRestingHeartRate":{"date":{"year":2026,"month":1,"day":2},"beatsPerMinute":"58"}}]}],"sleep"`, 1)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	db, h := openApp(t, dbPath, path)
	defer db.Close()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/resting-heart-rate?range=30d", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"value":75`) {
		t.Fatal("late sample overwrote the synced metric")
	}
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

func TestOtherMetricsImportAndOfflineRestart(t *testing.T) {
	dir := t.TempDir()
	samplePath := filepath.Join(dir, "sample.json")
	dbPath := filepath.Join(dir, "health.db")
	content := strings.Replace(fixture, `"records":{"sleep"`, `"records":{"daily-resting-heart-rate":[{"dataPoints":[{"dailyRestingHeartRate":{"date":{"year":2026,"month":1,"day":2},"beatsPerMinute":"58"}}]}],"daily-heart-rate-variability":[{"dataPoints":[{"dailyHeartRateVariability":{"date":{"year":2026,"month":1,"day":2},"averageHeartRateVariabilityMilliseconds":42.5}}]}],"sleep"`, 1)
	if err := os.WriteFile(samplePath, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	rollup := `{"records":{"daily-steps":[{"rollupDataPoints":[{"civilStartTime":{"date":{"year":2026,"month":1,"day":2}},"steps":{"countSum":"0"}},{"civilStartTime":{"date":{"year":2026,"month":1,"day":3}}}]}]}}`
	if err := os.WriteFile(filepath.Join(dir, "step-rollups.json"), []byte(rollup), 0600); err != nil {
		t.Fatal(err)
	}
	db, h := openApp(t, dbPath, samplePath)
	for _, tc := range []struct {
		metric, date string
		want         *float64
	}{{"steps", "2026-01-02", floatp(0)}, {"steps", "2026-01-03", nil}, {"resting-heart-rate", "2026-01-02", floatp(58)}, {"heart-rate-variability", "2026-01-02", floatp(42.5)}} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/api/"+tc.metric+"?range=30d", nil))
		if w.Code != 200 {
			t.Fatalf("%s HTTP %d", tc.metric, w.Code)
		}
		var days []struct {
			Date  string   `json:"date"`
			Value *float64 `json:"value"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &days); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, d := range days {
			if d.Date == tc.date {
				found = true
				if (d.Value == nil) != (tc.want == nil) || (d.Value != nil && *d.Value != *tc.want) {
					t.Errorf("%s %s value %v", tc.metric, tc.date, d.Value)
				}
			}
		}
		if !found {
			t.Error("missing date", tc.date)
		}
	}
	db.Close()
	os.Remove(samplePath)
	os.Remove(filepath.Join(dir, "step-rollups.json"))
	db, h = openApp(t, dbPath, samplePath)
	defer db.Close()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/steps?range=30d", nil))
	if !strings.Contains(w.Body.String(), `"value":0`) {
		t.Fatal("lost step zero across restart")
	}
}
func floatp(v float64) *float64 { return &v }

func TestMetricUpgradeAndRanges(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.json")
	dbPath := filepath.Join(dir, "db")
	if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	db, _ := openApp(t, dbPath, path)
	db.Close()
	updated := strings.Replace(fixture, `"records":{"sleep"`, `"records":{"daily-resting-heart-rate":[{"dataPoints":[{"dailyRestingHeartRate":{"date":{"year":2026,"month":1,"day":1},"beatsPerMinute":"61"}}]}],"sleep"`, 1)
	if err := os.WriteFile(path, []byte(updated), 0600); err != nil {
		t.Fatal(err)
	}
	db, h := openApp(t, dbPath, path)
	defer db.Close()
	for _, metric := range []string{"steps", "resting-heart-rate", "heart-rate-variability"} {
		for _, tc := range []struct {
			period string
			count  int
		}{{"30d", 30}, {"90d", 90}, {"1y", 365}, {"all", 10}} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("GET", "/api/"+metric+"?range="+tc.period, nil))
			if w.Code != 200 {
				t.Fatalf("%s %s status %d", metric, tc.period, w.Code)
			}
			var days []json.RawMessage
			if json.Unmarshal(w.Body.Bytes(), &days) != nil || len(days) != tc.count {
				t.Errorf("%s %s count %d", metric, tc.period, len(days))
			}
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/resting-heart-rate?range=all", nil))
	if !strings.Contains(w.Body.String(), `"value":61`) {
		t.Fatal("existing database did not import heart metric")
	}
	if d := findDay(t, requestDays(t, h, "all"), "2026-01-01"); d.Minutes == nil || *d.Minutes != 150 {
		t.Fatal("sleep data changed during upgrade")
	}
}
