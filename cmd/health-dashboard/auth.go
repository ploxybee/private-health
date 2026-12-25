package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/ploxybee/private-health/internal/logging"
	"golang.org/x/oauth2"
)

const callbackURL = "https://localhost:8080/oauth/callback"
const sleepScope = "https://www.googleapis.com/auth/googlehealth.sleep.readonly"
const activityScope = "https://www.googleapis.com/auth/googlehealth.activity_and_fitness.readonly"
const healthMetricsScope = "https://www.googleapis.com/auth/googlehealth.health_metrics_and_measurements.readonly"

type webCredentials struct {
	Web struct {
		ClientID     string   `json:"client_id"`
		ClientSecret string   `json:"client_secret"`
		RedirectURIs []string `json:"redirect_uris"`
	} `json:"web"`
}

func loadCredentials(path string, redirects ...string) (webCredentials, error) {
	redirect := callbackURL
	if len(redirects) > 0 {
		redirect = redirects[0]
	}
	var c webCredentials
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal(b, &c); err != nil {
		return c, errors.New("invalid OAuth client file")
	}
	if c.Web.ClientID == "" || c.Web.ClientSecret == "" {
		return c, errors.New("invalid OAuth web client")
	}
	for _, v := range c.Web.RedirectURIs {
		if v == redirect {
			return c, nil
		}
	}
	return c, errors.New("OAuth client must include the configured callback URL")
}

func (s *sleepSync) connect(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "Invalid origin", http.StatusForbidden)
		return
	}
	if s.config.clientID == "" || s.config.clientSecret == "" {
		http.Error(w, "OAuth client credentials are unavailable; check the setup instructions", http.StatusServiceUnavailable)
		return
	}
	if s.config.hostedURL == "" {
		if _, err := tls.LoadX509KeyPair(s.config.cert, s.config.key); err != nil {
			http.Error(w, "Cannot load local HTTPS certificate", http.StatusServiceUnavailable)
			return
		}
	}
	stateBytes := make([]byte, 32)
	if _, err := rand.Read(stateBytes); err != nil {
		http.Error(w, "Cannot start authorization", 500)
		return
	}
	state := base64.RawURLEncoding.EncodeToString(stateBytes)
	verifier := oauth2.GenerateVerifier()
	redirect := callbackURL
	if s.config.hostedURL != "" {
		redirect = s.config.hostedURL + "/oauth/callback"
	}
	config := oauth2.Config{ClientID: s.config.clientID, ClientSecret: s.config.clientSecret, RedirectURL: redirect, Scopes: []string{sleepScope, activityScope, healthMetricsScope}, Endpoint: oauth2.Endpoint{AuthURL: s.config.authURL, TokenURL: s.config.tokenURL}}
	if s.config.hostedURL != "" {
		s.mu.Lock()
		s.callbackHandler = s.callback(config, state, verifier, func() {
			s.mu.Lock()
			if s.callbackState == state {
				s.callbackHandler = nil
				s.callbackState = ""
			}
			s.mu.Unlock()
		})
		s.callbackState = state
		s.callbackExpires = time.Now().Add(10 * time.Minute)
		s.mu.Unlock()
	} else {
		listener, err := net.Listen("tcp", "127.0.0.1:8080")
		if err != nil {
			http.Error(w, "Cannot start local authorization callback; is port 8080 already in use?", http.StatusConflict)
			return
		}
		server := &http.Server{ReadHeaderTimeout: 5 * time.Second}
		server.Handler = logging.Handler(s.callback(config, state, verifier, func() {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				_ = server.Shutdown(ctx)
			}()
		}), true)
		go func() { _ = server.ServeTLS(listener, s.config.cert, s.config.key) }()
		go func() { time.Sleep(10 * time.Minute); _ = server.Close() }()
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]string{"url": config.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.ApprovalForce, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("include_granted_scopes", "true"))})
}
func (s *sleepSync) callback(config oauth2.Config, state, verifier string, done func()) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expected, _ := url.Parse(config.RedirectURL)
		if expected == nil || r.Host != expected.Host || r.Method != http.MethodGet || r.URL.Path != "/oauth/callback" || subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("state")), []byte(state)) != 1 {
			http.Error(w, "Invalid authorization request", http.StatusBadRequest)
			return
		}
		defer done()
		if r.URL.Query().Get("error") != "" || r.URL.Query().Get("code") == "" {
			http.Error(w, "Authorization failed. Return to the dashboard and try again.", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if s.config.httpClient != nil {
			ctx = context.WithValue(ctx, oauth2.HTTPClient, s.config.httpClient)
		}
		token, err := config.Exchange(ctx, r.URL.Query().Get("code"), oauth2.VerifierOption(verifier))
		if err != nil || token.RefreshToken == "" {
			http.Error(w, "Authorization did not provide a refresh token. Return to the dashboard and try again.", http.StatusBadRequest)
			return
		}
		granted := config.Scopes
		if scope, ok := token.Extra("scope").(string); ok {
			granted = strings.Fields(scope)
		}
		if _, err := s.readToken(); err == nil {
			previous, _ := tokenScopes(s.config.tokenPath)
			if len(previous) == 0 {
				previous = []string{sleepScope}
			}
			for _, scope := range previous {
				found := false
				for _, current := range granted {
					if current == scope {
						found = true
						break
					}
				}
				if !found {
					http.Error(w, "Some previously granted permissions were not included; the existing connection was retained. Please reconnect and include them.", http.StatusBadRequest)
					return
				}
			}
		}
		client := config.Client(ctx, token)
		client.Timeout = 30 * time.Second
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.config.apiBase+"/users/me/identity", nil)
		resp, err := client.Do(req)
		if err != nil {
			http.Error(w, "Could not verify Google Health. Return to the dashboard and try again.", http.StatusBadGateway)
			return
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			http.Error(w, "Could not verify the linked Google Health account. Return to the dashboard and try again.", http.StatusBadGateway)
			return
		}
		if err = saveRefreshTokenWithScopes(s.config.tokenPath, token.RefreshToken, granted); err != nil {
			http.Error(w, "Could not save authorization", http.StatusInternalServerError)
			return
		}
		s.mu.Lock()
		s.reconnect = false
		s.mu.Unlock()
		fmt.Fprintln(w, "Google Health connected. Return to the dashboard to see sync status.")
		s.begin()
	})
}

func sameOrigin(r *http.Request) bool {
	// Browser form submissions from other origins must not initiate local actions.
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" && !strings.EqualFold(origin, "https://"+r.Host) {
		return false
	}
	return true
}

func (s *sleepSync) hostedCallback(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	h, expires := s.callbackHandler, s.callbackExpires
	s.mu.Unlock()
	if h == nil || time.Now().After(expires) {
		http.Error(w, "Authorization expired. Return to the dashboard and try again.", http.StatusBadRequest)
		return
	}
	h.ServeHTTP(w, r)
}
