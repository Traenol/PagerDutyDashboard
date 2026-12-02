package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const pdBaseURL = "https://api.pagerduty.com"

// Client is a minimal read-only PagerDuty REST client with rate-limit retries.
type Client struct {
	key string
	hc  *http.Client
	sem chan struct{}
}

func NewClient(key string) *Client {
	return &Client{key: key, hc: &http.Client{Timeout: 60 * time.Second}, sem: make(chan struct{}, 6)}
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
	u := pdBaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var lastErr error
	for attempt := 0; attempt < 8; attempt++ {
		select {
		case c.sem <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		req.Header.Set("Authorization", "Token token="+c.key)
		req.Header.Set("Accept", "application/vnd.pagerduty+json;version=2")
		resp, err := c.hc.Do(req)
		<-c.sem
		if err != nil {
			lastErr = err
			if e := sleepCtx(ctx, retryDelay(nil, attempt)); e != nil {
				return e
			}
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		switch {
		case resp.StatusCode == 200:
			return json.Unmarshal(body, out)
		case resp.StatusCode == 429 || resp.StatusCode >= 500:
			lastErr = fmt.Errorf("GET %s: HTTP %d", path, resp.StatusCode)
			if e := sleepCtx(ctx, retryDelay(resp, attempt)); e != nil {
				return e
			}
		default:
			msg := string(body)
			if len(msg) > 300 {
				msg = msg[:300]
			}
			return fmt.Errorf("GET %s: HTTP %d: %s", path, resp.StatusCode, msg)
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

type NotifRule struct {
	Urgency       string `json:"urgency"`
	ContactMethod struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Enabled *bool  `json:"enabled"`
	} `json:"contact_method"`
}

type User struct {
	ID    string      `json:"id"`
	Name  string      `json:"name"`
	Email string      `json:"email"`
	Role  string      `json:"role"`
	Rules []NotifRule `json:"notification_rules"`
	CMs   []Ref       `json:"contact_methods"`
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
	} `json:"escalation_rules"`
}

type Oncall struct {
	EscalationPolicy Ref        `json:"escalation_policy"`
	Level            int        `json:"escalation_level"`
	Schedule         *Ref       `json:"schedule"`
	User             Ref        `json:"user"`
	Start            *time.Time `json:"start"`
	End              *time.Time `json:"end"`
}
