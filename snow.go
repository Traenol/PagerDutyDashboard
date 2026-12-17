package main

// A read-only ServiceNow client for the Health page. It can only GET rows from
// the Table API: there is no method that writes, and the credentials of the
// service account are sent only to the configured instance.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SNowTable says where one kind of record lives in ServiceNow and which field
// holds its PagerDuty ID.
type SNowTable struct {
	Table      string `json:"table"`       // blank: this check is off
	IDField    string `json:"id_field"`    // holds the PagerDuty ID
	MatchField string `json:"match_field"` // compared with PagerDuty: email for users, name otherwise
	Query      string `json:"query"`       // encoded query, e.g. active=true
}

type SNowConfig struct {
	URL      string    `json:"url"` // https://instance.service-now.com
	User     string    `json:"user"`
	Password string    `json:"password"`
	Users    SNowTable `json:"users"`  // sys_user  <-> PagerDuty users
	Groups   SNowTable `json:"groups"` // sys_user_group <-> PagerDuty teams
	CIs      SNowTable `json:"cis"`    // a CI table <-> PagerDuty services
}

func defaultSNowConfig() SNowConfig {
	return SNowConfig{
		Users:  SNowTable{"sys_user", "u_pagerduty_id", "email", "active=true"},
		Groups: SNowTable{"sys_user_group", "u_pagerduty_id", "name", "active=true"},
		CIs:    SNowTable{"", "u_pagerduty_id", "name", ""}, // the CI class is for the operator to choose
	}
}

func (c SNowConfig) configured() bool { return c.URL != "" && c.User != "" && c.Password != "" }

var snowName = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// check refuses a configuration that could send the credentials elsewhere or
// build a malformed request.
func (c SNowConfig) check() error {
	if c.URL == "" {
		return nil // not set up yet
	}
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" {
		return errors.New("the ServiceNow URL is not valid")
	}
	local := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1"
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return errors.New("the ServiceNow URL must start with https://")
	}
	if u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.User != nil {
		return errors.New("the ServiceNow URL must be only the instance address, such as https://example.service-now.com")
	}
	for label, t := range map[string]SNowTable{"users": c.Users, "assignment groups": c.Groups, "CIs": c.CIs} {
		if t.Table == "" {
			continue
		}
		if !snowName.MatchString(t.Table) || !snowName.MatchString(t.IDField) || (t.MatchField != "" && !snowName.MatchString(t.MatchField)) {
			return fmt.Errorf("the %s table and field names may only contain letters, digits and underscores", label)
		}
	}
	return nil
}

// SNowStore keeps the configuration in a file only the user can read.
type SNowStore struct {
	mu   sync.Mutex
	path string
	c    SNowConfig
}

func NewSNowStore(path string) *SNowStore {
	st := &SNowStore{path: path, c: defaultSNowConfig()}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &st.c)
	}
	return st
}

func (s *SNowStore) Get() SNowConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.c
}

// Set saves a new configuration. A blank password keeps the saved one.
func (s *SNowStore) Set(n SNowConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	n.URL, n.User = strings.TrimRight(strings.TrimSpace(n.URL), "/"), strings.TrimSpace(n.User)
	if n.Password == "" {
		n.Password = s.c.Password
	}
	if err := n.check(); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(n, "", "  ")
	if err := os.WriteFile(s.path, b, 0o600); err != nil {
		return err
	}
	s.c = n
	return nil
}

// snSem limits ServiceNow calls in flight.
var snSem = make(chan struct{}, 4)

type SNowClient struct {
	base  *url.URL
	user  string
	pass  string
	hc    *http.Client
	delay func(*http.Response, int) time.Duration
}

func NewSNowClient(c SNowConfig) (*SNowClient, error) {
	if !c.configured() {
		return nil, errors.New("ServiceNow is not set up: enter the URL, user and password under Settings")
	}
	if err := c.check(); err != nil {
		return nil, err
	}
	u, _ := url.Parse(c.URL)
	return &SNowClient{base: u, user: c.User, pass: c.Password, delay: retryDelay,
		hc: &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			if req.URL.Host != u.Host { // never carry the credentials to another host
				return errors.New("ServiceNow redirected to another host")
			}
			return nil
		}}}, nil
}

// get performs one GET with retries on 429 and 5xx. Errors never contain the
// password.
func (c *SNowClient) get(ctx context.Context, path string, q url.Values, out any) error {
	u := *c.base
	u.Path, u.RawQuery = path, q.Encode()
	var last error
	for attempt := 0; attempt < 5; attempt++ {
		select {
		case snSem <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			<-snSem
			return err
		}
		req.SetBasicAuth(c.user, c.pass)
		req.Header.Set("Accept", "application/json")
		resp, err := c.hc.Do(req)
		var body []byte
		if err == nil {
			body, err = io.ReadAll(io.LimitReader(resp.Body, 64<<20))
			resp.Body.Close()
		}
		<-snSem
		if err != nil {
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err // drop the URL
			}
			last = fmt.Errorf("servicenow %s: %w", path, err)
			if e := sleepCtx(ctx, c.delay(nil, attempt)); e != nil {
				return e
			}
			continue
		}
		msg := strings.TrimSpace(string(body))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			return json.Unmarshal(body, out)
		case resp.StatusCode == 401:
			return errors.New("servicenow: the user name or password was refused (HTTP 401)")
		case resp.StatusCode == 403:
			return fmt.Errorf("servicenow %s: the account may not read this table (HTTP 403)", path)
		case resp.StatusCode == 429 || resp.StatusCode >= 500:
			last = fmt.Errorf("servicenow %s: HTTP %d", path, resp.StatusCode)
			log.Printf("%v (retrying)", last)
			if e := sleepCtx(ctx, c.delay(resp, attempt)); e != nil {
				return e
			}
		default:
			return fmt.Errorf("servicenow %s: HTTP %d: %s", path, resp.StatusCode, msg)
		}
	}
	return fmt.Errorf("giving up: %w", last)
}

const snowPage = 1000

// Rows reads every row of t, with sys_id, the ID field, the match field and name.
func (c *SNowClient) Rows(ctx context.Context, t SNowTable) ([]map[string]string, error) {
	fields := []string{"sys_id", t.IDField}
	for _, f := range []string{t.MatchField, "name"} {
		if f != "" {
			fields = append(fields, f)
		}
	}
	var out []map[string]string
	for offset := 0; ; offset += snowPage {
		q := url.Values{"sysparm_fields": {strings.Join(fields, ",")}, "sysparm_limit": {strconv.Itoa(snowPage)}, "sysparm_offset": {strconv.Itoa(offset)},
			"sysparm_exclude_reference_link": {"true"}, "sysparm_display_value": {"false"}}
		if t.Query != "" {
			q.Set("sysparm_query", t.Query)
		}
		var resp struct {
			Result []map[string]any `json:"result"`
		}
		if err := c.get(ctx, "/api/now/table/"+t.Table, q, &resp); err != nil {
			return nil, err
		}
		for _, r := range resp.Result {
			row := map[string]string{}
			for k, v := range r {
				switch x := v.(type) {
				case string:
					row[k] = x
				case map[string]any: // a reference field: {"value": ..}
					if s, ok := x["value"].(string); ok {
						row[k] = s
					}
				}
			}
			out = append(out, row)
		}
		if len(resp.Result) < snowPage {
			return out, nil
		}
	}
}

// Ping checks the address and the account with a one-row read.
func (c *SNowClient) Ping(ctx context.Context) error {
	var resp struct {
		Result []map[string]any `json:"result"`
	}
	return c.get(ctx, "/api/now/table/sys_user", url.Values{"sysparm_limit": {"1"}, "sysparm_fields": {"sys_id"}}, &resp)
}
