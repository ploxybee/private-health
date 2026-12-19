package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func mockClient(h http.HandlerFunc) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := &capture{header: make(http.Header)}
		h(w, r)
		return &http.Response{StatusCode: 200, Header: w.header, Body: io.NopCloser(strings.NewReader(w.body.String()))}, nil
	})}
}

type capture struct {
	header http.Header
	body   strings.Builder
}

func (w *capture) Header() http.Header         { return w.header }
func (w *capture) Write(b []byte) (int, error) { return w.body.Write(b) }
func (w *capture) WriteHeader(int)             {}

func TestFetchPaginatesAndFiltersSteps(t *testing.T) {
	calls := 0
	client := mockClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/users/me/dataTypes/steps/dataPoints:reconcile" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		want := `steps.interval.civil_start_time >= "2026-11-20T00:00:00" AND steps.interval.civil_start_time < "2026-12-20T00:00:00"`
		if got := r.URL.Query().Get("filter"); got != want {
			t.Errorf("filter = %q, want %q", got, want)
		}
		if calls == 1 {
			fmt.Fprint(w, `{"dataPoints":[{"id":"first"}],"nextPageToken":"next"}`)
			return
		}
		if r.URL.Query().Get("pageToken") != "next" {
			t.Error("missing page token")
		}
		fmt.Fprint(w, `{"dataPoints":[{"id":"second"}]}`)
	}))
	pages, err := fetch(context.Background(), client, "https://example.test", queries[1], "2026-11-20", "2026-12-20")
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 2 || calls != 2 || !strings.Contains(string(pages[1]), "second") {
		t.Fatalf("unexpected pages or calls: %d, %d", len(pages), calls)
	}
}
func TestFetchRejectsRepeatedPageToken(t *testing.T) {
	client := mockClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"nextPageToken":"same"}`) }))
	_, err := fetch(context.Background(), client, "https://example.test", queries[0], "2026-11-20", "2026-12-20")
	if err == nil || !strings.Contains(err.Error(), "repeated") {
		t.Fatalf("expected repeated token error, got %v", err)
	}
}

func TestFetchRetriesUnavailable(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{StatusCode: 503, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"dataPoints":[]}`))}, nil
	})}
	_, err := fetch(context.Background(), client, "https://example.test", queries[1], "2026-11-20", "2026-12-20")
	if err != nil || calls != 2 {
		t.Fatalf("expected a successful retry, calls=%d err=%v", calls, err)
	}
}

func TestDailyStepsRollupPaginates(t *testing.T) {
	calls := 0
	client := mockClient(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodPost || r.URL.Path != "/users/me/dataTypes/steps/dataPoints:dailyRollUp" {
			t.Errorf("wrong request: %s %s", r.Method, r.URL.Path)
		}
		var body struct {
			Range struct {
				Start struct {
					Date struct{ Year, Month, Day int }
				}
				End struct {
					Date struct{ Year, Month, Day int }
				}
			}
			WindowSizeDays int
			PageToken      string
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.Range.Start.Date.Day != 1 || body.Range.End.Date.Day != 11 || body.WindowSizeDays != 1 {
			t.Errorf("wrong range: %+v", body)
		}
		if calls == 1 {
			fmt.Fprint(w, `{"rollupDataPoints":[],"nextPageToken":"next"}`)
			return
		}
		if body.PageToken != "next" {
			t.Error("missing page token")
		}
		fmt.Fprint(w, `{"rollupDataPoints":[]}`)
	})
	pages, err := fetchDailySteps(context.Background(), client, "https://example.test", "2026-01-01", "2026-01-11")
	if err != nil || len(pages) != 2 || calls != 2 {
		t.Fatalf("pages=%d calls=%d err=%v", len(pages), calls, err)
	}
}
