package couchdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// authorizer gives each request its Authorization header.
type authorizer interface {
	header(ctx context.Context) (string, error)
	// renewable says whether a 401 may be cured by fetching a new token.
	renewable() bool
	invalidate()
}

// staticAuth is a fixed header (Basic).
type staticAuth string

func (a staticAuth) header(context.Context) (string, error) { return string(a), nil }
func (staticAuth) renewable() bool                          { return false }
func (staticAuth) invalidate()                              {}

// iamAuth exchanges an IBM Cloud API key for a bearer token, which lasts an
// hour; it is renewed five minutes before it runs out.
type iamAuth struct {
	url string
	key string
	hc  *http.Client
	now func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

const iamMargin = 5 * time.Minute

func (a *iamAuth) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *iamAuth) renewable() bool { return true }

func (a *iamAuth) invalidate() {
	a.mu.Lock()
	a.token = ""
	a.mu.Unlock()
}

func (a *iamAuth) header(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && a.clock().Add(iamMargin).Before(a.expires) {
		return "Bearer " + a.token, nil
	}
	form := url.Values{"grant_type": {"urn:ibm:params:oauth:grant-type:apikey"}, "apikey": {a.key}}
	req, err := http.NewRequestWithContext(ctx, "POST", a.url, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := a.hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("IBM Cloud IAM: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("IBM Cloud IAM: %w", err)
	}
	var r struct {
		AccessToken  string `json:"access_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Expiration   int64  `json:"expiration"`
		ErrorMessage string `json:"errorMessage"`
	}
	json.Unmarshal(data, &r)
	if resp.StatusCode >= 400 || r.AccessToken == "" {
		msg := r.ErrorMessage
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return "", errors.New("IBM Cloud IAM refused the API key: " + msg)
	}
	a.token = r.AccessToken
	switch {
	case r.Expiration > 0:
		a.expires = time.Unix(r.Expiration, 0)
	case r.ExpiresIn > 0:
		a.expires = a.clock().Add(time.Duration(r.ExpiresIn) * time.Second)
	default:
		a.expires = a.clock().Add(time.Hour)
	}
	return "Bearer " + a.token, nil
}
