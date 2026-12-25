package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

func (s *sleepSync) metadata(key string) string {
	var value string
	_ = s.db.QueryRow(`SELECT value FROM app_metadata WHERE key=?`, key).Scan(&value)
	return value
}
func (s *sleepSync) putMetadata(values map[string]string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for k, v := range values {
		if _, err = tx.Exec(`INSERT INTO app_metadata(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func dueHistory(last string, now time.Time) bool {
	t, err := time.Parse(time.RFC3339Nano, last)
	return err != nil || !now.Before(t.Add(7*24*time.Hour))
}

func getHistoryResponse(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		resp, err := client.Do(req)
		if err != nil || (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) || attempt == 2 {
			return resp, err
		}
		resp.Body.Close()
		timer := time.NewTimer(time.Duration(attempt+1) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *sleepSync) historySleep(ctx context.Context, client *http.Client, now time.Time) error {
	active := s.metadata("history_sleep_active") == "1"
	if !active {
		status := s.metadata("sleep_backfill_status")
		last := s.metadata("history_sleep_last")
		if status == "complete" && !dueHistory(last, now) {
			return s.putMetadata(map[string]string{"history_sleep_last": last, "history_sleep_status": "complete"})
		}
		values := map[string]string{"history_sleep_active": "1", "history_sleep_status": "in progress", "history_sleep_pages": "0"}
		if status == "complete" {
			values["sleep_backfill_token"] = ""
			values["sleep_backfill_status"] = "in progress"
		}
		if err := s.putMetadata(values); err != nil {
			return err
		}
	}
	if err := s.fetchSleep(ctx, client, "", true); err != nil {
		return err
	}
	return s.putMetadata(map[string]string{"history_sleep_active": "", "history_sleep_status": "complete", "history_sleep_last": now.UTC().Format(time.RFC3339Nano)})
}

// discoverSteps records only an earliest date and page token; it does not store intervals.
func (s *sleepSync) discoverSteps(ctx context.Context, client *http.Client) (string, error) {
	token, earliest := s.metadata("history_steps_token"), s.metadata("history_steps_earliest")
	seen := map[string]bool{}
	for {
		u, err := url.Parse(s.config.apiBase + "/users/me/dataTypes/steps/dataPoints")
		if err != nil {
			return "", err
		}
		q := u.Query()
		if token != "" {
			q.Set("pageToken", token)
		}
		u.RawQuery = q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return "", err
		}
		resp, err := getHistoryResponse(ctx, client, req)
		if err != nil {
			return "", err
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if err != nil {
			return "", err
		}
		if resp.StatusCode != 200 {
			if token != "" && resp.StatusCode == http.StatusBadRequest {
				_ = s.putMetadata(map[string]string{"history_steps_token": ""})
			}
			return "", fmt.Errorf("step discovery HTTP %d", resp.StatusCode)
		}
		var page struct {
			Points []struct {
				Steps *struct {
					Interval struct {
						StartTime   string `json:"startTime"`
						StartOffset string `json:"startUtcOffset"`
						CivilStart  *struct {
							Date civilDate `json:"date"`
						} `json:"civilStartTime"`
					} `json:"interval"`
				} `json:"steps"`
			} `json:"dataPoints"`
			Next string `json:"nextPageToken"`
		}
		if json.Unmarshal(data, &page) != nil {
			return "", errors.New("invalid step discovery response")
		}
		for _, p := range page.Points {
			if p.Steps == nil {
				return "", errors.New("step record is missing its interval")
			}
			var d string
			if p.Steps.Interval.CivilStart != nil {
				var err error
				d, err = p.Steps.Interval.CivilStart.Date.date()
				if err != nil {
					return "", errors.New("invalid step civil date")
				}
			} else {
				t, e := time.Parse(time.RFC3339Nano, p.Steps.Interval.StartTime)
				if e != nil {
					return "", errors.New("invalid step interval")
				}
				var off time.Duration
				if p.Steps.Interval.StartOffset != "" {
					off, e = time.ParseDuration(p.Steps.Interval.StartOffset)
					if e != nil || off < -24*time.Hour || off > 24*time.Hour {
						return "", errors.New("invalid step interval offset")
					}
				}
				d = t.UTC().Add(off).Format(dateLayout)
			}
			if earliest == "" || d < earliest {
				earliest = d
			}
		}
		if page.Next != "" && (seen[page.Next] || page.Next == token) {
			return "", errors.New("repeated step discovery token")
		}
		seen[page.Next] = true
		pages, _ := strconv.Atoi(s.metadata("history_steps_pages"))
		pages++
		if err := s.putMetadata(map[string]string{"history_steps_token": page.Next, "history_steps_earliest": earliest, "history_steps_pages": strconv.Itoa(pages), "history_steps_status": fmt.Sprintf("Discovering history: %d pages", pages)}); err != nil {
			return "", err
		}
		if page.Next == "" {
			return earliest, nil
		}
		token = page.Next
	}
}
func (s *sleepSync) historySteps(ctx context.Context, client *http.Client, now time.Time) error {
	phase := s.metadata("history_steps_phase")
	if phase == "" {
		if !dueHistory(s.metadata("history_steps_last"), now) {
			// Recheck old scans that may have skipped records with no step payload.
			if s.metadata("history_steps_status") == "Fetched; earliest coverage not yet verified" && s.metadata("history_steps_earliest") != "" && s.metadata("history_steps_next") != "" && s.metadata("history_steps_next") == s.metadata("history_steps_end") {
				if err := s.putMetadata(map[string]string{"history_steps_phase": "scan", "history_steps_status": "discovering", "history_steps_pages": "0", "history_steps_token": "", "history_steps_earliest": "", "history_steps_end": now.AddDate(0, 0, 1).Format(dateLayout)}); err != nil {
					return err
				}
				phase = "scan"
			} else {
				return nil
			}
		}
		if phase == "" {
			if err := s.putMetadata(map[string]string{"history_steps_phase": "scan", "history_steps_status": "discovering", "history_steps_pages": "0", "history_steps_token": "", "history_steps_earliest": "", "history_steps_end": now.AddDate(0, 0, 1).Format(dateLayout)}); err != nil {
				return err
			}
			phase = "scan"
		}
	}
	if phase == "scan" {
		earliest, err := s.discoverSteps(ctx, client)
		if err != nil {
			return err
		}
		if earliest == "" {
			// Google returns an interval even for an on-wrist zero, with count omitted.
			// A completed all-source raw scan with no intervals has no step history to roll up.
			return s.putMetadata(map[string]string{"history_steps_phase": "", "history_steps_last": now.UTC().Format(time.RFC3339Nano), "history_steps_status": "complete"})
		}
		start, err := time.Parse(dateLayout, earliest)
		if err != nil {
			return err
		}
		if err = s.putMetadata(map[string]string{"history_steps_phase": "windows", "history_steps_status": "in progress", "history_steps_next": start.AddDate(0, 0, -1).Format(dateLayout)}); err != nil {
			return err
		}
	}
	start, err := time.Parse(dateLayout, s.metadata("history_steps_next"))
	if err != nil {
		return err
	}
	end, err := time.Parse(dateLayout, s.metadata("history_steps_end"))
	if err != nil {
		return err
	}
	for start.Before(end) {
		next := start.AddDate(0, 0, 90)
		if next.After(end) {
			next = end
		}
		if err = s.syncDailyMetric(ctx, client, "steps", start, next); err != nil {
			return err
		}
		if err = s.putMetadata(map[string]string{"history_steps_next": next.Format(dateLayout), "history_steps_status": "Fetched through " + next.AddDate(0, 0, -1).Format(dateLayout)}); err != nil {
			return err
		}
		start = next
	}
	return s.putMetadata(map[string]string{"history_steps_phase": "", "history_steps_last": now.UTC().Format(time.RFC3339Nano), "history_steps_status": "complete"})
}

func (s *sleepSync) historyDaily(ctx context.Context, client *http.Client, metric string, now time.Time) error {
	key := "history_" + metric
	active := s.metadata(key+"_active") == "1"
	if !active {
		if !dueHistory(s.metadata(key+"_last"), now) {
			return nil
		}
		if err := s.putMetadata(map[string]string{key + "_active": "1", key + "_token": "", key + "_status": "in progress", key + "_pages": "0"}); err != nil {
			return err
		}
	}
	token := s.metadata(key + "_token")
	seen := map[string]bool{}
	kind := "daily-resting-heart-rate"
	if metric == "heart-rate-variability" {
		kind = "daily-heart-rate-variability"
	}
	for {
		u, err := url.Parse(s.config.apiBase + "/users/me/dataTypes/" + kind + "/dataPoints:reconcile")
		if err != nil {
			return err
		}
		q := u.Query()
		if token != "" {
			q.Set("pageToken", token)
		}
		u.RawQuery = q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return err
		}
		resp, err := getHistoryResponse(ctx, client, req)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if err != nil {
			return err
		}
		if resp.StatusCode != 200 {
			if token != "" && resp.StatusCode == 400 {
				_ = s.putMetadata(map[string]string{key + "_token": ""})
			}
			return fmt.Errorf("history request HTTP %d", resp.StatusCode)
		}
		var page dailySyncPoint
		if json.Unmarshal(data, &page) != nil {
			return errors.New("invalid historical metric response")
		}
		if page.Next != "" && (seen[page.Next] || page.Next == token) {
			return errors.New("repeated history page token")
		}
		seen[page.Next] = true
		pages, _ := strconv.Atoi(s.metadata(key + "_pages"))
		pages++
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		err = func() error {
			defer tx.Rollback()
			for _, p := range page.DataPoints {
				point := p.RHR
				var raw json.RawMessage
				if metric == "heart-rate-variability" {
					point = p.HRV
					if point != nil {
						raw = point.HRV
					}
				} else if point != nil {
					raw = point.BPM
				}
				if point == nil || len(raw) == 0 || string(raw) == "null" {
					continue
				}
				date, e := point.Date.date()
				if e != nil {
					return e
				}
				value, e := number(raw)
				if e != nil || value < 0 {
					return errors.New("invalid historical metric")
				}
				if _, e = tx.Exec(`INSERT INTO daily_metrics(metric,local_date,value) VALUES(?,?,?) ON CONFLICT(metric,local_date) DO UPDATE SET value=excluded.value`, metric, date, value); e != nil {
					return e
				}
			}
			metadata := map[string]string{key + "_token": page.Next, key + "_status": fmt.Sprintf("Fetched %d pages", pages), key + "_pages": strconv.Itoa(pages)}
			if page.Next == "" {
				metadata[key+"_active"] = ""
				metadata[key+"_status"] = "complete"
				metadata[key+"_last"] = now.UTC().Format(time.RFC3339Nano)
			}
			for k, v := range metadata {
				if _, e := tx.Exec(`INSERT INTO app_metadata(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v); e != nil {
					return e
				}
			}
			return tx.Commit()
		}()
		if err != nil {
			return err
		}
		if page.Next == "" {
			return nil
		}
		token = page.Next
	}
}
