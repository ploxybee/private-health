package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

type dailySyncPoint struct {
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
	Next string `json:"nextPageToken"`
}

func (s *sleepSync) syncDailyMetric(ctx context.Context, client *http.Client, metric string, start, end time.Time) error {
	values := map[string]float64{}
	token := ""
	seen := map[string]bool{}
	for {
		var req *http.Request
		var err error
		if metric == "steps" {
			makeCivil := func(t time.Time) map[string]any {
				return map[string]any{"date": map[string]int{"year": t.Year(), "month": int(t.Month()), "day": t.Day()}, "time": map[string]any{}}
			}
			payload := map[string]any{"range": map[string]any{"start": makeCivil(start), "end": makeCivil(end)}, "windowSizeDays": 1}
			if token != "" {
				payload["pageToken"] = token
			}
			body, _ := json.Marshal(payload)
			req, err = http.NewRequestWithContext(ctx, http.MethodPost, s.config.apiBase+"/users/me/dataTypes/steps/dataPoints:dailyRollUp", bytes.NewReader(body))
			if err == nil {
				req.Header.Set("Content-Type", "application/json")
			}
		} else {
			kind, field := "daily-resting-heart-rate", "daily_resting_heart_rate.date"
			if metric == "heart-rate-variability" {
				kind, field = "daily-heart-rate-variability", "daily_heart_rate_variability.date"
			}
			u, e := url.Parse(s.config.apiBase + "/users/me/dataTypes/" + kind + "/dataPoints:reconcile")
			if e != nil {
				return e
			}
			q := u.Query()
			q.Set("filter", fmt.Sprintf(`%s >= %q AND %s < %q`, field, start.Format(dateLayout), field, end.Format(dateLayout)))
			if token != "" {
				q.Set("pageToken", token)
			}
			u.RawQuery = q.Encode()
			req, err = http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		}
		if err != nil {
			return err
		}
		var resp *http.Response
		for attempt := 0; ; attempt++ {
			resp, err = client.Do(req)
			if err != nil || (resp.StatusCode != 429 && resp.StatusCode != 503) || attempt == 2 {
				break
			}
			resp.Body.Close()
			timer := time.NewTimer(time.Duration(attempt+1) * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			if req.GetBody != nil {
				req.Body, err = req.GetBody()
				if err != nil {
					return err
				}
			}
		}
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if err != nil {
			return err
		}
		if resp.StatusCode != 200 {
			return fmt.Errorf("Google Health returned HTTP %d", resp.StatusCode)
		}
		var page dailySyncPoint
		if json.Unmarshal(data, &page) != nil {
			return errors.New("invalid metric response")
		}
		store := func(d civilDate, raw json.RawMessage) error {
			date, e := d.date()
			if e != nil {
				return e
			}
			v, e := number(raw)
			if e != nil || v < 0 {
				return errors.New("invalid metric value")
			}
			values[date] = v
			return nil
		}
		for _, p := range page.DataPoints {
			var point *metricPoint
			var raw json.RawMessage
			if metric == "resting-heart-rate" {
				point = p.RHR
				if point != nil {
					raw = point.BPM
				}
			} else {
				point = p.HRV
				if point != nil {
					raw = point.HRV
				}
			}
			if point != nil && len(raw) > 0 && string(raw) != "null" {
				if err = store(point.Date, raw); err != nil {
					return err
				}
			}
		}
		for _, p := range page.Rollups {
			if metric == "steps" && p.Steps != nil {
				if err = store(p.Start.Date, p.Steps.Count); err != nil {
					return err
				}
			}
		}
		if page.Next == "" {
			break
		}
		if seen[page.Next] || page.Next == token {
			return errors.New("repeated page token")
		}
		seen[page.Next] = true
		token = page.Next
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for date, value := range values {
		if _, err = tx.Exec(`INSERT INTO daily_metrics(metric,local_date,value) VALUES(?,?,?) ON CONFLICT(metric,local_date) DO UPDATE SET value=excluded.value`, metric, date, value); err != nil {
			return err
		}
	}
	return tx.Commit()
}
