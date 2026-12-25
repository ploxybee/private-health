package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/ploxybee/private-health/internal/logging"
	"golang.org/x/oauth2"
)

const redirectURI = "https://localhost:8080/oauth/callback"

var scopes = []string{
	"https://www.googleapis.com/auth/googlehealth.activity_and_fitness.readonly",
	"https://www.googleapis.com/auth/googlehealth.health_metrics_and_measurements.readonly",
	"https://www.googleapis.com/auth/googlehealth.sleep.readonly",
}

type credentials struct {
	Web struct {
		ClientID     string   `json:"client_id"`
		ClientSecret string   `json:"client_secret"`
		RedirectURIs []string `json:"redirect_uris"`
	} `json:"web"`
}
type result struct {
	GeneratedAt      time.Time                    `json:"generated_at"`
	StartDate        string                       `json:"start_date"`
	EndDateExclusive string                       `json:"end_date_exclusive"`
	Records          map[string][]json.RawMessage `json:"records"`
}
type query struct{ name, field string }

var queries = []query{{"sleep", "sleep.interval.civil_end_time"}, {"steps", "steps.interval.civil_start_time"}, {"daily-resting-heart-rate", "daily_resting_heart_rate.date"}, {"daily-heart-rate-variability", "daily_heart_rate_variability.date"}}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}
func run() (runErr error) {
	credPath := flag.String("credentials", "private/client_secret.json", "Google OAuth web client JSON")
	cert := flag.String("cert", "private/localhost.pem", "trusted localhost TLS certificate")
	key := flag.String("key", "private/localhost-key.pem", "localhost TLS private key")
	output := flag.String("output", "private/health-data.json", "output JSON path (must not exist)")
	dailyFrom := flag.String("daily-steps-from", "", "fetch daily steps for the date range of an existing sample")
	logDir := flag.String("log-dir", "log", "directory for application logs")
	flag.Parse()
	closeLogs := logging.Setup(*logDir)
	defer func() {
		if runErr != nil {
			slog.Error("fetch stopped", "reason", "operation failed")
		}
		closeLogs()
	}()
	http.DefaultTransport = logging.Transport{Base: http.DefaultTransport}
	slog.Info("fetch started")
	b, err := os.ReadFile(*credPath)
	if err != nil {
		return fmt.Errorf("read credentials: %w", err)
	}
	var c credentials
	if err = json.Unmarshal(b, &c); err != nil {
		return fmt.Errorf("parse credentials: %w", err)
	}
	if c.Web.ClientID == "" || c.Web.ClientSecret == "" {
		return errors.New("credentials must be a Google OAuth web client JSON")
	}
	found := false
	for _, uri := range c.Web.RedirectURIs {
		if uri == redirectURI {
			found = true
		}
	}
	if !found {
		return fmt.Errorf("credentials JSON must include redirect URI %s; download it again after adding the URI", redirectURI)
	}
	config := oauth2.Config{ClientID: c.Web.ClientID, ClientSecret: c.Web.ClientSecret, RedirectURL: redirectURI, Scopes: scopes, Endpoint: oauth2.Endpoint{AuthURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: "https://oauth2.googleapis.com/token"}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	token, err := authorize(ctx, &config, *cert, *key)
	if err != nil {
		return err
	}
	client := config.Client(ctx, token)
	client.Timeout = 30 * time.Second
	if err := checkIdentity(ctx, client); err != nil {
		return err
	}
	now := time.Now()
	end := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
	start := end.AddDate(0, 0, -30)
	out := result{GeneratedAt: now.UTC(), StartDate: start.Format("2006-01-02"), EndDateExclusive: end.Format("2006-01-02"), Records: make(map[string][]json.RawMessage)}
	if *dailyFrom != "" {
		b, err := os.ReadFile(*dailyFrom)
		if err != nil {
			return fmt.Errorf("read sample date range: %w", err)
		}
		var existing result
		if err := json.Unmarshal(b, &existing); err != nil {
			return errors.New("invalid sample date range")
		}
		out.StartDate, out.EndDateExclusive = existing.StartDate, existing.EndDateExclusive
		pages, err := fetchDailySteps(ctx, client, "https://health.googleapis.com/v4", out.StartDate, out.EndDateExclusive)
		if err != nil {
			return fmt.Errorf("daily steps: %w", err)
		}
		out.Records["daily-steps"] = pages
	} else {
		for _, q := range queries {
			fmt.Fprintln(os.Stderr, "Fetching", q.name)
			pages, err := fetch(ctx, client, "https://health.googleapis.com/v4", q, out.StartDate, out.EndDateExclusive)
			if err != nil {
				return fmt.Errorf("%s: %w", q.name, err)
			}
			out.Records[q.name] = pages
		}
	}
	if err := os.MkdirAll(filepath.Dir(*output), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(*output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("create output: %w", err)
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	err = enc.Encode(out)
	closeErr := f.Close()
	if err != nil {
		os.Remove(*output)
		return err
	}
	if closeErr != nil {
		os.Remove(*output)
		return closeErr
	}
	fmt.Println("Saved health data to", *output)
	return nil
}
func authorize(ctx context.Context, config *oauth2.Config, cert, key string) (*oauth2.Token, error) {
	stateBytes := make([]byte, 32)
	if _, err := rand.Read(stateBytes); err != nil {
		return nil, err
	}
	state := base64.RawURLEncoding.EncodeToString(stateBytes)
	verifier := oauth2.GenerateVerifier()
	type response struct {
		code string
		err  error
	}
	received := make(chan response, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/callback", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("state")), []byte(state)) != 1 {
			http.Error(w, "Invalid request", http.StatusBadRequest)
			return
		}
		if r.URL.Query().Get("error") != "" {
			select {
			case received <- response{err: errors.New("Google authorization was denied")}:
			default:
			}
			http.Error(w, "Authorization was denied. You can close this window.", http.StatusBadRequest)
			return
		}
		code := r.URL.Query().Get("code")
		if code == "" {
			http.Error(w, "Missing authorization code", http.StatusBadRequest)
			return
		}
		select {
		case received <- response{code: code}:
		default:
		}
		fmt.Fprintln(w, "Authorization received. You can close this window.")
	})
	listener, err := net.Listen("tcp", "127.0.0.1:8080")
	if err != nil {
		return nil, fmt.Errorf("listen on localhost:8080: %w", err)
	}
	server := &http.Server{Handler: logging.Handler(mux, true), ReadHeaderTimeout: 5 * time.Second}
	serverErr := make(chan error, 1)
	go func() { serverErr <- server.ServeTLS(listener, cert, key) }()
	defer server.Close()
	fmt.Fprintln(os.Stderr, "Open this URL in your browser and grant read access to sleep, activity, and health metrics:")
	fmt.Fprintln(os.Stderr, config.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier)))
	select {
	case <-ctx.Done():
		return nil, errors.New("authorization timed out")
	case err := <-serverErr:
		return nil, fmt.Errorf("start HTTPS callback (check certificate and key): %w", err)
	case res := <-received:
		if res.err != nil {
			return nil, res.err
		}
		token, err := config.Exchange(ctx, res.code, oauth2.VerifierOption(verifier))
		if err != nil {
			return nil, errors.New("OAuth token exchange failed; check the client credentials and try again")
		}
		return token, nil
	}
}
func checkIdentity(ctx context.Context, client *http.Client) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://health.googleapis.com/v4/users/me/identity", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("verify Google Health account: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("verify Google Health account: HTTP %d; check that your personal account is linked and has granted access", resp.StatusCode)
	}
	return nil
}
func fetch(ctx context.Context, client *http.Client, base string, q query, start, end string) ([]json.RawMessage, error) {
	pages := []json.RawMessage{}
	pageToken := ""
	seen := map[string]bool{}
	for {
		u, err := url.Parse(base + "/users/me/dataTypes/" + q.name + "/dataPoints:reconcile")
		if err != nil {
			return nil, err
		}
		params := u.Query()
		if q.name == "steps" {
			if len(start) == 10 {
				start += "T00:00:00"
				end += "T00:00:00"
			}
		}
		params.Set("filter", fmt.Sprintf("%s >= %q AND %s < %q", q.field, start, q.field, end))
		if pageToken != "" {
			params.Set("pageToken", pageToken)
		}
		u.RawQuery = params.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		resp, err := getWithRetry(ctx, client, req)
		if err != nil {
			return nil, fmt.Errorf("request failed: %w", err)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				return nil, fmt.Errorf("Google Health returned HTTP %d; check API access and granted permissions", resp.StatusCode)
			}
			return nil, fmt.Errorf("Google Health returned HTTP %d; the request did not succeed", resp.StatusCode)
		}
		var page struct {
			NextPageToken string `json:"nextPageToken"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("invalid API response: %w", err)
		}
		pages = append(pages, json.RawMessage(body))
		if page.NextPageToken == "" {
			return pages, nil
		}
		if seen[page.NextPageToken] {
			return nil, errors.New("API repeated a page token")
		}
		seen[page.NextPageToken] = true
		pageToken = page.NextPageToken
	}
}

// Retry transient service errors without logging response bodies or credentials.
func getWithRetry(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		attemptReq := req.Clone(ctx)
		if attempt > 0 && req.GetBody != nil {
			var err error
			attemptReq.Body, err = req.GetBody()
			if err != nil {
				return nil, err
			}
		}
		resp, err := client.Do(attemptReq)
		if err != nil {
			return nil, err
		}
		if (resp.StatusCode != http.StatusServiceUnavailable && resp.StatusCode != http.StatusTooManyRequests) || attempt >= 2 {
			return resp, nil
		}
		resp.Body.Close()
		// Full jitter, up to one then two seconds.
		limit := int64(time.Second) << attempt
		n, err := rand.Int(rand.Reader, big.NewInt(limit))
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(os.Stderr, "Google Health returned HTTP %d; retrying (%d/2)\n", resp.StatusCode, attempt+1)
		timer := time.NewTimer(time.Duration(n.Int64()))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// fetchDailySteps retrieves Google's reconciled daily totals, including true zeroes.
func fetchDailySteps(ctx context.Context, client *http.Client, base, start, end string) ([]json.RawMessage, error) {
	from, err := time.Parse("2006-01-02", start)
	if err != nil {
		return nil, errors.New("invalid start date")
	}
	until, err := time.Parse("2006-01-02", end)
	if err != nil || !until.After(from) {
		return nil, errors.New("invalid end date")
	}
	type civil struct {
		Date struct {
			Year  int `json:"year"`
			Month int `json:"month"`
			Day   int `json:"day"`
		} `json:"date"`
		Time struct{} `json:"time"`
	}
	makeCivil := func(t time.Time) civil {
		var c civil
		c.Date.Year, c.Date.Month, c.Date.Day = t.Year(), int(t.Month()), t.Day()
		return c
	}
	var pages []json.RawMessage
	for from.Before(until) {
		next := from.AddDate(0, 0, 90)
		if next.After(until) {
			next = until
		}
		token := ""
		seen := map[string]bool{}
		for {
			body, _ := json.Marshal(struct {
				Range struct {
					Start civil `json:"start"`
					End   civil `json:"end"`
				} `json:"range"`
				Window    int    `json:"windowSizeDays"`
				PageToken string `json:"pageToken,omitempty"`
			}{Range: struct {
				Start civil `json:"start"`
				End   civil `json:"end"`
			}{makeCivil(from), makeCivil(next)}, Window: 1, PageToken: token})
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/users/me/dataTypes/steps/dataPoints:dailyRollUp", bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := getWithRetry(ctx, client, req)
			if err != nil {
				return nil, err
			}
			data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
			resp.Body.Close()
			if err != nil {
				return nil, err
			}
			if resp.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("Google Health returned HTTP %d", resp.StatusCode)
			}
			var page struct {
				Next string `json:"nextPageToken"`
			}
			if json.Unmarshal(data, &page) != nil {
				return nil, errors.New("invalid daily rollup response")
			}
			pages = append(pages, json.RawMessage(data))
			if page.Next == "" {
				break
			}
			if seen[page.Next] {
				return nil, errors.New("API repeated a page token")
			}
			seen[page.Next] = true
			token = page.Next
		}
		from = next
	}
	return pages, nil
}
