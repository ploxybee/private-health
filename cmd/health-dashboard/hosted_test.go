package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHostedCallbackRequiresActiveAuthorization(t *testing.T) {
	s := newSleepSync(nil, syncConfig{hostedURL: "https://hermes.example.ts.net"})
	r := httptest.NewRequest(http.MethodGet, "https://hermes.example.ts.net/oauth/callback?code=secret&state=wrong", nil)
	w := httptest.NewRecorder()
	s.hostedCallback(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("inactive callback: %d", w.Code)
	}
	called := false
	s.callbackHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true })
	s.callbackExpires = time.Now().Add(-time.Second)
	s.hostedCallback(httptest.NewRecorder(), r)
	if called {
		t.Fatal("expired callback was called")
	}
	s.callbackExpires = time.Now().Add(time.Minute)
	s.hostedCallback(httptest.NewRecorder(), r)
	if !called {
		t.Fatal("active callback not called")
	}
}

func TestHostedOriginValidation(t *testing.T) {
	for _, origin := range []string{"http://example.com", "https://example.com/path", "https://user@example.com", "https://example.com?x=1"} {
		err := runWithHosting("", "", "", "", "8080", "", "", origin, "127.0.0.1")
		if err == nil || !strings.Contains(err.Error(), "hosted-url") {
			t.Fatalf("origin %q: %v", origin, err)
		}
	}
}
