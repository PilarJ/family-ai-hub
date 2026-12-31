// Package worker is the outbound side of the task queue: a client of
// /v1/work/*, a polling loop, and the handlers that run on nodes (demo
// simulator, applier, Home Assistant bridge).
package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

const requestTimeout = 15 * time.Second

// Client talks to the worker API with a node token.
type Client struct {
	base  string
	token string
	http  *http.Client
}

// directTransport ignores HTTP_PROXY and HTTPS_PROXY: a bearer token goes to
// the configured address only.
func directTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return t
}

// NewClient validates the address. Redirects are never followed so that the
// node token cannot leak to another host.
func NewClient(baseURL, token string) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, errors.New(i18n.T("neplatná adresa Hubu (očekávám http://host:port)"))
	}
	if token == "" {
		return nil, errors.New(i18n.T("chybí token uzlu"))
	}
	return &Client{
		base:  strings.TrimRight(baseURL, "/"),
		token: token,
		http: &http.Client{
			Timeout:       requestTimeout,
			Transport:     directTransport(),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Claim returns nil, nil when there is nothing to do.
func (c *Client) Claim(ctx context.Context, req domain.ClaimRequest) (*domain.Assignment, error) {
	var a domain.Assignment
	status, err := c.post(ctx, "/v1/work/claim", req, &a)
	if err != nil || status == http.StatusNoContent {
		return nil, err
	}
	if a.TaskID == "" || a.LeaseID == "" {
		return nil, errors.New(i18n.T("neúplné přidělení úkolu"))
	}
	return &a, nil
}

func (c *Client) Heartbeat(ctx context.Context, taskID string, req domain.HeartbeatRequest) (domain.HeartbeatResponse, error) {
	var res domain.HeartbeatResponse
	_, err := c.post(ctx, "/v1/work/"+url.PathEscape(taskID)+"/heartbeat", req, &res)
	return res, err
}

func (c *Client) Result(ctx context.Context, taskID string, res domain.WorkResult) error {
	_, err := c.post(ctx, "/v1/work/"+url.PathEscape(taskID)+"/result", res, nil)
	return err
}

// Start asks the Hub to confirm the first write of a deployment.
func (c *Client) Start(ctx context.Context, taskID, leaseID string) error {
	_, err := c.post(ctx, "/v1/work/"+url.PathEscape(taskID)+"/start", domain.StartRequest{LeaseID: leaseID}, nil)
	return err
}

// post returns a *domain.Error for API error responses.
func (c *Client) post(ctx context.Context, path string, in, out any) (int, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf(i18n.T("Hub nedostupný: %w"), err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4*domain.MaxProposalBytes))
	if err != nil {
		return res.StatusCode, err
	}
	switch {
	case res.StatusCode == http.StatusNoContent:
	case res.StatusCode >= 200 && res.StatusCode < 300:
		if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				return res.StatusCode, errors.New(i18n.T("nečitelná odpověď Hubu"))
			}
		}
	default:
		var e struct {
			Error domain.Error `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Error.Code == "" {
			e.Error.Code = "http_" + http.StatusText(res.StatusCode)
		}
		e.Error.Status = res.StatusCode
		return res.StatusCode, &e.Error
	}
	return res.StatusCode, nil
}

// permanent reports that repeating the same request cannot succeed.
func permanent(err error) bool {
	var e *domain.Error
	return errors.As(err, &e) && e.Status >= 400 && e.Status < 500 && e.Status != http.StatusTooManyRequests
}
