package main

// PagerDuty calls used by the Responder Drill.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"
)

type DrillService struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Description      string `json:"description"`
	HTMLURL          string `json:"html_url"`
	Teams            []Ref  `json:"teams"`
	EscalationPolicy Ref    `json:"escalation_policy"`
}

type Incident struct {
	ID          string    `json:"id"`
	Status      string    `json:"status"`
	HTMLURL     string    `json:"html_url"`
	IncidentKey string    `json:"incident_key"`
	CreatedAt   time.Time `json:"created_at"`
}

// createService creates a bare service: high urgency, no integrations. Its team
// association follows from the escalation policy.
func (c *Client) createService(ctx context.Context, name, description, epID string) (DrillService, error) {
	in := map[string]any{"service": map[string]any{
		"type":                  "service",
		"name":                  name,
		"description":           description,
		"escalation_policy":     map[string]any{"id": epID, "type": "escalation_policy_reference"},
		"incident_urgency_rule": map[string]any{"type": "constant", "urgency": "high"},
	}}
	var out struct {
		Service DrillService `json:"service"`
	}
	err := c.do(ctx, http.MethodPost, "/services", nil, "", in, &out)
	return out.Service, err
}

func (c *Client) findServices(ctx context.Context, name string) ([]DrillService, error) {
	return fetchAll[DrillService](ctx, c, "/services", url.Values{"query": {name}}, "services")
}

func (c *Client) deleteService(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodDelete, "/services/"+url.PathEscape(id), nil, "", nil, nil)
	if isNotFound(err) {
		return nil // already gone
	}
	return err
}

func (c *Client) createIncident(ctx context.Context, from, serviceID, key, title, details string) (Incident, error) {
	in := map[string]any{"incident": map[string]any{
		"type":         "incident",
		"title":        title,
		"service":      map[string]any{"id": serviceID, "type": "service_reference"},
		"urgency":      "high",
		"incident_key": key,
		"body":         map[string]any{"type": "incident_body", "details": details},
	}}
	var out struct {
		Incident Incident `json:"incident"`
	}
	err := c.do(ctx, http.MethodPost, "/incidents", nil, from, in, &out)
	return out.Incident, err
}

// serviceIncidents lists all incidents on the given services.
func (c *Client) serviceIncidents(ctx context.Context, serviceIDs []string) ([]Incident, error) {
	return fetchAll[Incident](ctx, c, "/incidents", url.Values{"service_ids[]": serviceIDs, "date_range": {"all"}}, "incidents")
}

// rawIncident returns the incident exactly as PagerDuty sent it.
func (c *Client) rawIncident(ctx context.Context, id string) (json.RawMessage, error) {
	var out struct {
		Incident json.RawMessage `json:"incident"`
	}
	err := c.get(ctx, "/incidents/"+url.PathEscape(id), nil, &out)
	return out.Incident, err
}

func (c *Client) logEntries(ctx context.Context, incidentID string) ([]json.RawMessage, error) {
	return fetchAll[json.RawMessage](ctx, c, "/incidents/"+url.PathEscape(incidentID)+"/log_entries",
		url.Values{"is_overview": {"false"}, "include[]": {"channels"}}, "log_entries")
}

func (c *Client) resolveIncident(ctx context.Context, from, id string) error {
	in := map[string]any{"incident": map[string]any{"type": "incident_reference", "status": "resolved"}}
	return c.do(ctx, http.MethodPut, "/incidents/"+url.PathEscape(id), nil, from, in, nil)
}
