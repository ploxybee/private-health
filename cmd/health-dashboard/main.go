// Command health-dashboard serves the local personal health dashboard.
package main

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ploxybee/private-health/internal/logging"
	_ "modernc.org/sqlite"
)

const dateLayout = "2006-01-02"

type sample struct {
	StartDate string                       `json:"start_date"`
	EndDate   string                       `json:"end_date_exclusive"`
	Records   map[string][]json.RawMessage `json:"records"`
}
type sleepPage struct {
	DataPoints []struct {
		Name  string          `json:"dataPointName"`
		Sleep json.RawMessage `json:"sleep"`
	} `json:"dataPoints"`
}
type sleepSession struct {
	Interval struct {
		EndTime      string `json:"endTime"`
		EndUTCOffset string `json:"endUtcOffset"`
	} `json:"interval"`
	Summary struct {
		MinutesAsleep string `json:"minutesAsleep"`
	} `json:"summary"`
}

type application struct {
	db   *sql.DB
	now  func() time.Time
	sync *sleepSync
}

type day struct {
	Date       string   `json:"date"`
	Minutes    *int64   `json:"minutes"`
	Incomplete bool     `json:"incomplete"`
	InProgress bool     `json:"in_progress"`
	Average    *float64 `json:"average_minutes"`
}

func main() {
	dbPath := flag.String("db", "private/health.db", "SQLite database path")
	input := flag.String("sample", "private/health-data.json", "health-fetch sample to import once")
	cert := flag.String("cert", "private/localhost.pem", "trusted localhost TLS certificate")
	key := flag.String("key", "private/localhost-key.pem", "localhost TLS private key")
	addr := flag.String("port", "8443", "localhost HTTPS port")
	credentials := flag.String("credentials", "private/client_secret.json", "Google OAuth web client JSON")
	token := flag.String("token", "private/refresh-token.json", "private refresh token path")
	logDir := flag.String("log-dir", "log", "directory for application logs")
	hostedURL := flag.String("hosted-url", "", "public HTTPS origin for a private reverse proxy")
	listen := flag.String("listen", "127.0.0.1", "interface to bind")
	flag.Parse()
	closeLogs := logging.Setup(*logDir)
	http.DefaultTransport = logging.Transport{Base: http.DefaultTransport}
	if err := runWithHosting(*dbPath, *input, *cert, *key, *addr, *credentials, *token, *hostedURL, *listen); err != nil {
		slog.Error("dashboard stopped", "reason", "startup or server error")
		fmt.Fprintln(os.Stderr, "Error:", err)
		closeLogs()
		os.Exit(1)
	}
	closeLogs()
}

func run(dbPath, input, cert, key, port, credentialsPath, tokenPath string) error {
	return runWithHosting(dbPath, input, cert, key, port, credentialsPath, tokenPath, "", "127.0.0.1")
}
func runWithHosting(dbPath, input, cert, key, port, credentialsPath, tokenPath, hostedURL, listen string) error {
	if hostedURL != "" {
		u, err := url.Parse(hostedURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("hosted-url must be an HTTPS origin")
		}
	}

	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return errors.New("port must be a valid numeric port")
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0700); err != nil {
		return fmt.Errorf("create database directory: %w", err)
	}
	f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open database file: %w", err)
	}
	if err = f.Close(); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	if err = initialize(db, input); err != nil {
		return err
	}
	config := syncConfig{tokenPath: tokenPath, apiBase: "https://health.googleapis.com/v4", authURL: "https://accounts.google.com/o/oauth2/v2/auth", tokenURL: "https://oauth2.googleapis.com/token", cert: cert, key: key, hostedURL: hostedURL}
	redirect := callbackURL
	if hostedURL != "" {
		redirect = hostedURL + "/oauth/callback"
	}
	if credentials, err := loadCredentials(credentialsPath, redirect); err == nil {
		config.clientID, config.clientSecret = credentials.Web.ClientID, credentials.Web.ClientSecret
	}
	syncer := newSleepSync(db, config)
	app := application{db: db, now: time.Now, sync: syncer}
	schedulerCtx, cancelScheduler := context.WithCancel(context.Background())
	defer cancelScheduler()
	go syncer.schedule(schedulerCtx)
	if _, err := syncer.readToken(); err == nil && config.clientID != "" {
		syncer.begin()
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(listen, port))
	if err != nil {
		return err
	}
	defer listener.Close()
	handler := localhostHandler(app.handler())
	if hostedURL != "" {
		u, _ := url.Parse(hostedURL)
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.EqualFold(r.Host, u.Host) {
				http.Error(w, "Invalid host", http.StatusBadRequest)
				return
			}
			app.handler().ServeHTTP(w, r)
		})
	}
	server := http.Server{Handler: logging.Handler(handler, false), ReadHeaderTimeout: 5 * time.Second}
	slog.Info("dashboard listening", "port", port)
	if hostedURL != "" {
		return server.Serve(listener)
	}
	return server.ServeTLS(listener, cert, key)
}

func localhostHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil || (host != "localhost" && host != "127.0.0.1") {
			http.Error(w, "Invalid host", http.StatusBadRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func initialize(db *sql.DB, path string) error {
	// Serialize SQLite access so background writes cannot fail on concurrent dashboard reads.
	db.SetMaxOpenConns(1)
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS app_metadata (key TEXT PRIMARY KEY, value TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS sleep_sessions (source_id TEXT PRIMARY KEY, end_time TEXT NOT NULL, end_offset TEXT NOT NULL, local_date TEXT NOT NULL, minutes_asleep INTEGER, source_json TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS daily_metrics (metric TEXT NOT NULL, local_date TEXT NOT NULL, value REAL NOT NULL, PRIMARY KEY(metric,local_date));`)
	if err != nil {
		return fmt.Errorf("initialize database: %w", err)
	}
	var imported string
	err = db.QueryRow(`SELECT value FROM app_metadata WHERE key = 'sample_imported'`).Scan(&imported)
	if err == nil {
		return importMetrics(db, path)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return importMetrics(db, path)
	}
	if err != nil {
		return fmt.Errorf("open sample: %w", err)
	}
	defer f.Close()
	var data sample
	if err = json.NewDecoder(f).Decode(&data); err != nil {
		return fmt.Errorf("parse sample: %w", err)
	}
	start, err := time.Parse(dateLayout, data.StartDate)
	if err != nil {
		return errors.New("sample has invalid start date")
	}
	end, err := time.Parse(dateLayout, data.EndDate)
	if err != nil || !end.After(start) {
		return errors.New("sample has invalid end date")
	}
	pages, ok := data.Records["sleep"]
	if !ok || pages == nil {
		return errors.New("sample has no sleep records")
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	seen := make(map[string]bool)
	for i, raw := range pages {
		var page sleepPage
		if err = json.Unmarshal(raw, &page); err != nil {
			return fmt.Errorf("invalid sleep page %d", i+1)
		}
		for j, point := range page.DataPoints {
			if seen[point.Name] {
				return fmt.Errorf("duplicate sleep session on page %d", i+1)
			}
			seen[point.Name] = true
			var s sleepSession
			if point.Name == "" || json.Unmarshal(point.Sleep, &s) != nil {
				return fmt.Errorf("invalid sleep session %d on page %d", j+1, i+1)
			}
			t, e := time.Parse(time.RFC3339Nano, s.Interval.EndTime)
			if e != nil {
				return fmt.Errorf("invalid end time for sleep session %d on page %d", j+1, i+1)
			}
			offset, e := time.ParseDuration(s.Interval.EndUTCOffset)
			if e != nil || offset < -24*time.Hour || offset > 24*time.Hour {
				return fmt.Errorf("invalid end offset for sleep session %d on page %d", j+1, i+1)
			}
			date := t.UTC().Add(offset).Format(dateLayout)
			var minutes any
			if n, e := strconv.ParseInt(s.Summary.MinutesAsleep, 10, 64); e == nil && n >= 0 {
				minutes = n
			}
			if _, err = tx.Exec(`INSERT INTO sleep_sessions(source_id,end_time,end_offset,local_date,minutes_asleep,source_json) VALUES(?,?,?,?,?,?) ON CONFLICT(source_id) DO NOTHING`, point.Name, s.Interval.EndTime, s.Interval.EndUTCOffset, date, minutes, string(point.Sleep)); err != nil {
				return fmt.Errorf("save sleep session %d on page %d: %w", j+1, i+1, err)
			}
		}
	}
	for k, v := range map[string]string{"sample_imported": "1", "sample_start": data.StartDate, "sample_end": data.EndDate} {
		if _, err = tx.Exec(`INSERT INTO app_metadata(key,value) VALUES(?,?)`, k, v); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return importMetrics(db, path)
}

func (a application) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		dashboard.Execute(w, nil)
	})
	mux.HandleFunc("GET /api/sleep", a.sleep)
	if a.sync != nil {
		mux.HandleFunc("GET /api/sync", a.sync.status)
		mux.HandleFunc("POST /api/sync", a.sync.start)
		mux.HandleFunc("POST /api/connect", a.sync.connect)
		if a.sync.config.hostedURL != "" {
			mux.HandleFunc("GET /oauth/callback", a.sync.hostedCallback)
		}
	}
	for _, metric := range []string{"steps", "resting-heart-rate", "heart-rate-variability"} {
		m := metric
		mux.HandleFunc("GET /api/"+m, func(w http.ResponseWriter, r *http.Request) { a.metric(w, r, m) })
	}
	return mux
}

func (a application) sleep(w http.ResponseWriter, r *http.Request) {
	today := a.now().In(time.Local)
	today = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	var start time.Time
	end := today
	switch r.URL.Query().Get("range") {
	case "", "30d":
		start = today.AddDate(0, 0, -29)
	case "90d":
		start = today.AddDate(0, 0, -89)
	case "1y":
		start = today.AddDate(-1, 0, 1)
	case "custom":
		var err error
		start, err = time.Parse(dateLayout, r.URL.Query().Get("start"))
		if err != nil || start.Year() < 1 {
			http.Error(w, "Invalid start date", http.StatusBadRequest)
			return
		}
		end, err = time.Parse(dateLayout, r.URL.Query().Get("end"))
		if err != nil || end.Year() < 1 || end.Before(start) || end.After(start.AddDate(100, 0, 0)) {
			http.Error(w, "Invalid end date or date range exceeds 100 years", http.StatusBadRequest)
			return
		}
	case "all":
		var date sql.NullString
		if err := a.db.QueryRow(`SELECT MIN(d) FROM (SELECT value AS d FROM app_metadata WHERE key='sample_start' UNION ALL SELECT local_date AS d FROM sleep_sessions)`).Scan(&date); err != nil {
			http.Error(w, "Cannot load sleep history", 500)
			return
		}
		var err error
		start = today
		if date.Valid {
			start, err = time.Parse(dateLayout, date.String)
			if err != nil {
				http.Error(w, "Cannot load sleep history", 500)
				return
			}
		}
		if start.After(today) {
			start = today
		}
	default:
		http.Error(w, "Invalid range", http.StatusBadRequest)
		return
	}
	rows, err := a.db.Query(`SELECT local_date,SUM(minutes_asleep),COUNT(*)-COUNT(minutes_asleep) FROM sleep_sessions WHERE local_date >= ? AND local_date <= ? GROUP BY local_date`, start.AddDate(0, 0, -6).Format(dateLayout), end.Format(dateLayout))
	if err != nil {
		http.Error(w, "Cannot load sleep history", 500)
		return
	}
	defer rows.Close()
	recorded := map[string]day{}
	for rows.Next() {
		var d day
		var n sql.NullInt64
		var missing int
		if err := rows.Scan(&d.Date, &n, &missing); err != nil {
			http.Error(w, "Cannot load sleep history", 500)
			return
		}
		if n.Valid {
			d.Minutes = &n.Int64
		}
		d.Incomplete = missing > 0
		recorded[d.Date] = d
	}
	if rows.Err() != nil {
		http.Error(w, "Cannot load sleep history", 500)
		return
	}
	result := make([]day, 0)
	for date := start; !date.After(end); date = date.AddDate(0, 0, 1) {
		key := date.Format(dateLayout)
		d := recorded[key]
		d.Date = key
		d.InProgress = date.Equal(today)
		var sum int64
		count := 0
		for i := 0; i < 7; i++ {
			current := date.AddDate(0, 0, -i)
			if !current.Before(today) {
				continue
			}
			v := recorded[current.Format(dateLayout)]
			if v.Minutes != nil && !v.Incomplete {
				sum += *v.Minutes
				count++
			}
		}
		if count >= 4 {
			avg := float64(sum) / float64(count)
			d.Average = &avg
		}
		result = append(result, d)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(result)
}

//go:embed page.html
var pageHTML string

var dashboard = template.Must(template.New("dashboard").Parse(pageHTML))
