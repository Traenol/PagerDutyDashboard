package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const pdBaseURL = "https://api.pagerduty.com"

// pdSem is the shared limiter: every client and every PagerDuty call in the
// process goes through it.
var pdSem = make(chan struct{}, 6)

// Client is a minimal PagerDuty REST client with rate-limit retries.
type Client struct {
	key  string
	base string
	hc   *http.Client
	// delay computes the wait before a retry (replaced by tests).
	delay func(*http.Response, int) time.Duration
}

func NewClient(key string) *Client {
	return &Client{key: key, base: pdBaseURL, hc: &http.Client{Timeout: 60 * time.Second}, delay: retryDelay}
}

// APIError is a non-success response from PagerDuty.
type APIError struct {
	Method, Path string
	Status       int
	Body         string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Body)
}

func isNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

func retryDelay(resp *http.Response, attempt int) time.Duration {
	if resp != nil {
		if n, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && n >= 1 {
			return time.Duration(n) * time.Second
		}
	}
	// Missing/zero Retry-After: back off exponentially instead of hammering.
	d := time.Duration(1<<uint(attempt)) * time.Second
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	return c.do(ctx, http.MethodGet, path, q, "", nil, out)
}

// do performs one API call. GET, PUT and DELETE are retried on network errors,
// 429 and 5xx. POST is only retried on 429 (the request was refused): after any
// other failure it may have taken effect, so the caller must check first.
// Errors are logged; the API key is never part of them.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, from string, in, out any) (err error) {
	defer func() {
		if err != nil && ctx.Err() == nil && !(method == http.MethodDelete && isNotFound(err)) {
			log.Printf("pagerduty: %v", err)
		}
	}()
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var payload []byte
	if in != nil {
		if payload, err = json.Marshal(in); err != nil {
			return err
		}
	}
	var lastErr error
	for attempt := 0; attempt < 8; attempt++ {
		select {
		case pdSem <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		var rd io.Reader
		if payload != nil {
			rd = bytes.NewReader(payload)
		}
		req, e := http.NewRequestWithContext(ctx, method, u, rd)
		if e != nil {
			<-pdSem
			return e
		}
		req.Header.Set("Authorization", "Token token="+c.key)
		req.Header.Set("Accept", "application/vnd.pagerduty+json;version=2")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if from != "" {
			req.Header.Set("From", from)
		}
		resp, e := c.hc.Do(req)
		<-pdSem
		var body []byte
		if e == nil {
			body, e = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		if e != nil {
			lastErr = fmt.Errorf("%s %s: %w", method, path, e)
			if method == http.MethodPost {
				return lastErr
			}
			if e := sleepCtx(ctx, c.delay(nil, attempt)); e != nil {
				return e
			}
			continue
		}
		msg := string(body)
		if len(msg) > 300 {
			msg = msg[:300]
		}
		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			if out == nil || len(body) == 0 {
				return nil
			}
			return json.Unmarshal(body, out)
		case resp.StatusCode == 429 || (resp.StatusCode >= 500 && method != http.MethodPost):
			lastErr = &APIError{method, path, resp.StatusCode, msg}
			log.Printf("pagerduty: %v (retrying)", lastErr)
			if e := sleepCtx(ctx, c.delay(resp, attempt)); e != nil {
				return e
			}
		default:
			return &APIError{method, path, resp.StatusCode, msg}
		}
	}
	return fmt.Errorf("giving up: %w", lastErr)
}

// fetchAll follows classic offset pagination and decodes items under `key`.
func fetchAll[T any](ctx context.Context, c *Client, path string, q url.Values, key string) ([]T, error) {
	var all []T
	for offset := 0; ; offset += 100 {
		qq := url.Values{}
		for k, v := range q {
			qq[k] = v
		}
		qq.Set("limit", "100")
		qq.Set("offset", strconv.Itoa(offset))
		var raw map[string]json.RawMessage
		if err := c.get(ctx, path, qq, &raw); err != nil {
			return nil, err
		}
		var items []T
		if err := json.Unmarshal(raw[key], &items); err != nil {
			return nil, fmt.Errorf("decode %s.%s: %w", path, key, err)
		}
		all = append(all, items...)
		var more bool
		_ = json.Unmarshal(raw["more"], &more)
		if !more {
			return all, nil
		}
	}
}

// ---- API types ----

type Ref struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Summary string `json:"summary"`
	HTMLURL string `json:"html_url"`
}

type ContactMethod struct {
	Type    string `json:"type"`
	Enabled *bool  `json:"enabled"` // absent for push
}

type NotifRule struct {
	Urgency       string `json:"urgency"`
	ContactMethod struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Enabled *bool  `json:"enabled"`
	} `json:"contact_method"`
}

type User struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Email string          `json:"email"`
	Role  string          `json:"role"`
	Rules []NotifRule     `json:"notification_rules"`
	CMs   []ContactMethod `json:"contact_methods"`
}

type Team struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	HTMLURL string `json:"html_url"`
}

type Member struct {
	User Ref    `json:"user"`
	Role string `json:"role"`
}

type Service struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Status           string `json:"status"`
	Teams            []Ref  `json:"teams"`
	EscalationPolicy Ref    `json:"escalation_policy"`
	HTMLURL          string `json:"html_url"`
	Integrations     []Ref  `json:"integrations"`
}

type EscalationPolicy struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	HTMLURL string `json:"html_url"`
	Teams   []Ref  `json:"teams"`
	Rules   []struct {
		Targets []Ref `json:"targets"`
		Delay   int   `json:"escalation_delay_in_minutes"`
	} `json:"escalation_rules"`
	NumLoops int `json:"num_loops"`
}

type Oncall struct {
	EscalationPolicy Ref        `json:"escalation_policy"`
	Level            int        `json:"escalation_level"`
	Schedule         *Ref       `json:"schedule"`
	User             Ref        `json:"user"`
	Start            *time.Time `json:"start"`
	End              *time.Time `json:"end"`
}
