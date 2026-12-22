package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

type syncConfig struct {
	tokenPath, apiBase, tokenURL, clientID, clientSecret string
	authURL, cert, key                                   string
	httpClient                                           *http.Client
}
type sleepSync struct {
	db        *sql.DB
	config    syncConfig
	mu        sync.Mutex
	running   bool
	failure   string
	reconnect bool
}

func newSleepSync(db *sql.DB, config syncConfig) *sleepSync {
	return &sleepSync{db: db, config: config}
}
func saveRefreshToken(path, token string) error {
	if token == "" {
		return errors.New("missing refresh token")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".token-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		err = json.NewEncoder(f).Encode(map[string]string{"refresh_token": token})
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
func (s *sleepSync) readToken() (string, error) {
	f, err := os.Open(s.config.tokenPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var v struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err = json.NewDecoder(io.LimitReader(f, 65536)).Decode(&v); err != nil {
		return "", err
	}
	if v.RefreshToken == "" {
		return "", errors.New("missing refresh token")
	}
	return v.RefreshToken, nil
}
func (s *sleepSync) status(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	running, failure, reconnect := s.running, s.failure, s.reconnect
	s.mu.Unlock()
	connection := "connected"
	if _, err := s.readToken(); err != nil {
		connection = "disconnected"
	} else if s.config.clientID == "" || s.config.clientSecret == "" {
		connection = "unavailable"
	}
	if reconnect {
		connection = "reconnect"
	}
	var last, progress string
	_ = s.db.QueryRow(`SELECT value FROM app_metadata WHERE key='sleep_last_sync'`).Scan(&last)
	_ = s.db.QueryRow(`SELECT value FROM app_metadata WHERE key='sleep_backfill_status'`).Scan(&progress)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"connection": connection, "running": running, "error": failure, "last_success": last, "backfill": progress})
}
func (s *sleepSync) start(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "Invalid origin", http.StatusForbidden)
		return
	}
	if _, err := s.readToken(); err != nil {
		http.Error(w, "Connect Google Health first", http.StatusConflict)
		return
	}
	if s.config.clientID == "" || s.config.clientSecret == "" {
		http.Error(w, "OAuth client credentials are unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.begin() {
		http.Error(w, "Sync already running", http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}
func (s *sleepSync) begin() bool {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return false
	}
	s.running = true
	s.failure = ""
	s.mu.Unlock()
	go s.run()
	return true
}
func (s *sleepSync) run() {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		err = s.doSync(context.Background())
		if !errors.Is(err, context.DeadlineExceeded) || attempt == 2 {
			break
		}
		time.Sleep(time.Duration(attempt+1) * time.Second)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = false
	if err != nil {
		s.failure = "Sleep sync failed. Try again; reconnect if authorization has expired."
	}
}
func (s *sleepSync) doSync(ctx context.Context) error {
	refresh, err := s.readToken()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if s.config.httpClient != nil {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, s.config.httpClient)
	}
	conf := oauth2.Config{ClientID: s.config.clientID, ClientSecret: s.config.clientSecret, Endpoint: oauth2.Endpoint{TokenURL: s.config.tokenURL}}
	ts := conf.TokenSource(ctx, &oauth2.Token{RefreshToken: refresh})
	token, err := ts.Token()
	if err != nil {
		var oauthError *oauth2.RetrieveError
		if errors.As(err, &oauthError) && oauthError.ErrorCode == "invalid_grant" {
			s.mu.Lock()
			s.reconnect = true
			s.mu.Unlock()
		}
		return err
	}
	if token.RefreshToken != "" && token.RefreshToken != refresh {
		if err := saveRefreshToken(s.config.tokenPath, token.RefreshToken); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.reconnect = false
	s.mu.Unlock()
	client := oauth2.NewClient(ctx, oauth2.ReuseTokenSource(token, ts))
	client.Timeout = 30 * time.Second
	now := time.Now().In(time.Local)
	end := now.AddDate(0, 0, 1).Format(dateLayout)
	start := now.AddDate(0, 0, -6).Format(dateLayout)
	if err := s.fetchSleep(ctx, client, fmt.Sprintf(`sleep.interval.civil_end_time >= %q AND sleep.interval.civil_end_time < %q`, start, end), false); err != nil {
		return err
	}
	var backfill string
	_ = s.db.QueryRow(`SELECT value FROM app_metadata WHERE key='sleep_backfill_status'`).Scan(&backfill)
	if backfill != "complete" {
		if err := s.fetchSleep(ctx, client, "", true); err != nil {
			return err
		}
	}
	_, err = s.db.Exec(`INSERT INTO app_metadata(key,value) VALUES('sleep_last_sync',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}
func (s *sleepSync) fetchSleep(ctx context.Context, client *http.Client, filter string, backfill bool) error {
	next := ""
	seen := map[string]bool{}
	if backfill {
		_ = s.db.QueryRow(`SELECT value FROM app_metadata WHERE key='sleep_backfill_token'`).Scan(&next)
	}
	for {
		u, err := url.Parse(s.config.apiBase + "/users/me/dataTypes/sleep/dataPoints:reconcile")
		if err != nil {
			return err
		}
		q := u.Query()
		if filter != "" {
			q.Set("filter", filter)
		}
		if next != "" {
			q.Set("pageToken", next)
		}
		u.RawQuery = q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return err
		}
		var resp *http.Response
		for attempt := 0; ; attempt++ {
			resp, err = client.Do(req)
			if err != nil || (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) || attempt == 2 {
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
		}
		if err != nil {
			return err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			if backfill && next != "" && resp.StatusCode == http.StatusBadRequest {
				_, _ = s.db.Exec(`UPDATE app_metadata SET value='' WHERE key='sleep_backfill_token'`)
			}
			if resp.StatusCode == http.StatusUnauthorized {
				s.mu.Lock()
				s.reconnect = true
				s.mu.Unlock()
			}
			return fmt.Errorf("Google Health HTTP %d", resp.StatusCode)
		}
		var page struct {
			DataPoints []struct {
				Name  string          `json:"dataPointName"`
				Sleep json.RawMessage `json:"sleep"`
			} `json:"dataPoints"`
			Next string `json:"nextPageToken"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return err
		}
		if page.Next != "" && (seen[page.Next] || page.Next == next) {
			return errors.New("repeated page token")
		}
		seen[page.Next] = true
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		err = func() error {
			defer tx.Rollback()
			for _, point := range page.DataPoints {
				var v sleepSession
				if point.Name == "" || json.Unmarshal(point.Sleep, &v) != nil {
					return errors.New("invalid sleep session")
				}
				t, err := time.Parse(time.RFC3339Nano, v.Interval.EndTime)
				if err != nil {
					return err
				}
				offset, err := time.ParseDuration(v.Interval.EndUTCOffset)
				if err != nil || offset < -24*time.Hour || offset > 24*time.Hour {
					return errors.New("invalid offset")
				}
				var minutes any
				if n, e := strconv.ParseInt(v.Summary.MinutesAsleep, 10, 64); e == nil && n >= 0 {
					minutes = n
				}
				_, err = tx.Exec(`INSERT INTO sleep_sessions(source_id,end_time,end_offset,local_date,minutes_asleep,source_json) VALUES(?,?,?,?,?,?) ON CONFLICT(source_id) DO UPDATE SET end_time=excluded.end_time,end_offset=excluded.end_offset,local_date=excluded.local_date,minutes_asleep=excluded.minutes_asleep,source_json=excluded.source_json`, point.Name, v.Interval.EndTime, v.Interval.EndUTCOffset, t.UTC().Add(offset).Format(dateLayout), minutes, string(point.Sleep))
				if err != nil {
					return err
				}
			}
			if backfill {
				for k, v := range map[string]string{"sleep_backfill_token": page.Next, "sleep_backfill_status": "in progress"} {
					if page.Next == "" && k == "sleep_backfill_status" {
						v = "complete"
					}
					if _, err := tx.Exec(`INSERT INTO app_metadata(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v); err != nil {
						return err
					}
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
		next = page.Next
	}
}
