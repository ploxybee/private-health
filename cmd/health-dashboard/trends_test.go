package main

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestMetricTrendsAtThresholdAndToday(t *testing.T) {
	dir := t.TempDir()
	db, handler := openApp(t, filepath.Join(dir, "health.db"), filepath.Join(dir, "missing.json"))
	defer db.Close()
	for _, metric := range []string{"resting-heart-rate", "heart-rate-variability", "steps"} {
		t.Run(metric, func(t *testing.T) {
			for _, point := range []struct {
				date  string
				value int
			}{{"2026-01-01", 0}, {"2026-01-02", 10}, {"2026-01-04", 20}, {"2026-01-06", 30}, {"2026-01-10", 1000}} {
				if _, err := db.Exec(`INSERT INTO daily_metrics(metric,local_date,value) VALUES(?,?,?)`, metric, point.date, point.value); err != nil {
					t.Fatal(err)
				}
			}
			request := httptest.NewRecorder()
			handler.ServeHTTP(request, httptest.NewRequest("GET", "/api/"+metric+"?range=30d", nil))
			if request.Code != 200 {
				t.Fatalf("HTTP %d", request.Code)
			}
			var days []metricDay
			if err := json.Unmarshal(request.Body.Bytes(), &days); err != nil {
				t.Fatal(err)
			}
			byDate := map[string]metricDay{}
			for _, day := range days {
				byDate[day.Date] = day
			}
			if d := byDate["2026-01-05"]; d.Value != nil || d.Average != nil {
				t.Fatalf("three recorded days with gaps should not produce an average: %+v", d)
			}
			if d := byDate["2026-01-06"]; d.Average == nil || *d.Average != 15 {
				t.Fatalf("four recorded days including zero should average to 15: %+v", d)
			}
			if d := byDate["2026-01-08"]; d.Average != nil {
				t.Fatalf("window should exclude January 1 and fall below threshold: %+v", d)
			}
			if d := byDate["2026-01-10"]; !d.InProgress || d.Value == nil || *d.Value != 1000 || d.Average != nil {
				t.Fatalf("today's value must remain visible but not count toward average: %+v", d)
			}
		})
	}
}
