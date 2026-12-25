package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

type civilDate struct {
	Year  int `json:"year"`
	Month int `json:"month"`
	Day   int `json:"day"`
}

func (d civilDate) date() (string, error) {
	s := fmt.Sprintf("%04d-%02d-%02d", d.Year, d.Month, d.Day)
	_, err := time.Parse(dateLayout, s)
	return s, err
}

type metricPoint struct {
	Date civilDate       `json:"date"`
	BPM  json.RawMessage `json:"beatsPerMinute"`
	HRV  json.RawMessage `json:"averageHeartRateVariabilityMilliseconds"`
}

func number(raw json.RawMessage) (float64, error) {
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, err
	}
	return strconv.ParseFloat(string(n), 64)
}

func importMetrics(db *sql.DB, samplePath string) error {
	for _, source := range []struct{ path, key, metric string }{
		{samplePath, "daily-resting-heart-rate", "resting-heart-rate"}, {samplePath, "daily-heart-rate-variability", "heart-rate-variability"}, {filepath.Join(filepath.Dir(samplePath), "step-rollups.json"), "daily-steps", "steps"},
	} {
		var done string
		err := db.QueryRow(`SELECT value FROM app_metadata WHERE key=?`, "import_"+source.metric).Scan(&done)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		data, err := os.ReadFile(source.path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read metrics sample: %w", err)
		}
		var s sample
		if json.Unmarshal(data, &s) != nil {
			return errors.New("invalid metrics sample")
		}
		pages, ok := s.Records[source.key]
		if !ok {
			continue
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		err = func() error {
			defer tx.Rollback()
			seen := map[string]bool{}
			for _, raw := range pages {
				var page struct {
					DataPoints []struct {
						RHR *metricPoint `json:"dailyRestingHeartRate"`
						HRV *metricPoint `json:"dailyHeartRateVariability"`
					} `json:"dataPoints"`
					Rollups []struct {
						Start struct {
							Date civilDate `json:"date"`
						} `json:"civilStartTime"`
						Steps *struct {
							Count json.RawMessage `json:"countSum"`
						} `json:"steps"`
					} `json:"rollupDataPoints"`
				}
				if json.Unmarshal(raw, &page) != nil {
					return errors.New("invalid metrics page")
				}
				insert := func(d civilDate, raw json.RawMessage) error {
					date, e := d.date()
					if e != nil {
						return errors.New("invalid metric date")
					}
					value, e := number(raw)
					if e != nil || value < 0 {
						return errors.New("invalid metric value")
					}
					if seen[date] {
						return errors.New("duplicate metric date")
					}
					seen[date] = true
					_, e = tx.Exec(`INSERT INTO daily_metrics(metric,local_date,value) VALUES(?,?,?) ON CONFLICT(metric,local_date) DO NOTHING`, source.metric, date, value)
					return e
				}
				for _, p := range page.DataPoints {
					var point *metricPoint
					var value json.RawMessage
					if source.metric == "resting-heart-rate" {
						point = p.RHR
						if point != nil {
							value = point.BPM
						}
					} else {
						point = p.HRV
						if point != nil {
							value = point.HRV
						}
					}
					if point != nil && len(value) > 0 && string(value) != "null" {
						if err := insert(point.Date, value); err != nil {
							return err
						}
					}
				}
				for _, p := range page.Rollups {
					if p.Steps != nil {
						if err := insert(p.Start.Date, p.Steps.Count); err != nil {
							return err
						}
					}
				}
			}
			if _, e := tx.Exec(`INSERT INTO app_metadata(key,value) VALUES(?,?)`, "import_"+source.metric, "1"); e != nil {
				return e
			}
			return tx.Commit()
		}()
		if err != nil {
			return fmt.Errorf("import %s: %w", source.metric, err)
		}
	}
	return nil
}

type metricDay struct {
	Date       string   `json:"date"`
	Value      *float64 `json:"value"`
	InProgress bool     `json:"in_progress"`
	Average    *float64 `json:"average"`
}

func (a application) metric(w http.ResponseWriter, r *http.Request, metric string) {
	now := a.now().In(time.Local)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	end := today
	var start time.Time
	switch r.URL.Query().Get("range") {
	case "", "30d":
		start = today.AddDate(0, 0, -29)
	case "90d":
		start = today.AddDate(0, 0, -89)
	case "1y":
		start = today.AddDate(-1, 0, 1)
	case "all":
		var d sql.NullString
		if err := a.db.QueryRow(`SELECT MIN(d) FROM (SELECT value AS d FROM app_metadata WHERE key='sample_start' UNION ALL SELECT local_date AS d FROM daily_metrics WHERE metric=?)`, metric).Scan(&d); err != nil {
			http.Error(w, "Cannot load history", 500)
			return
		}
		start = today
		if d.Valid {
			start, _ = time.Parse(dateLayout, d.String)
			if start.After(today) {
				start = today
			}
		}
	case "custom":
		var err error
		start, err = time.Parse(dateLayout, r.URL.Query().Get("start"))
		if err != nil || start.Year() < 1 {
			http.Error(w, "Invalid start date", 400)
			return
		}
		end, err = time.Parse(dateLayout, r.URL.Query().Get("end"))
		if err != nil || end.Year() < 1 || end.Before(start) || end.After(start.AddDate(100, 0, 0)) {
			http.Error(w, "Invalid end date", 400)
			return
		}
	default:
		http.Error(w, "Invalid range", 400)
		return
	}
	rows, err := a.db.Query(`SELECT local_date,value FROM daily_metrics WHERE metric=? AND local_date>=? AND local_date<=?`, metric, start.AddDate(0, 0, -6).Format(dateLayout), end.Format(dateLayout))
	if err != nil {
		http.Error(w, "Cannot load history", 500)
		return
	}
	defer rows.Close()
	values := map[string]float64{}
	for rows.Next() {
		var d string
		var v float64
		if rows.Scan(&d, &v) != nil {
			http.Error(w, "Cannot load history", 500)
			return
		}
		values[d] = v
	}
	if rows.Err() != nil {
		http.Error(w, "Cannot load history", 500)
		return
	}
	result := []metricDay{}
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		day := metricDay{Date: d.Format(dateLayout), InProgress: d.Equal(today)}
		if v, ok := values[day.Date]; ok {
			day.Value = &v
		}
		sum := 0.0
		count := 0
		for i := 0; i < 7; i++ {
			date := d.AddDate(0, 0, -i)
			if !date.Before(today) {
				continue
			}
			if v, ok := values[date.Format(dateLayout)]; ok {
				sum += v
				count++
			}
		}
		if count >= 4 {
			v := sum / float64(count)
			day.Average = &v
		}
		result = append(result, day)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(result)
}
