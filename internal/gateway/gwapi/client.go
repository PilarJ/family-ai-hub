package gwapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"familyhub/internal/gateway/oauth"
	"familyhub/internal/i18n"
)

// Client calls the gateway.
type Client struct {
	base, key string
	http      *http.Client
}

// New returns a client for the gateway at baseURL with the shared key.
func New(baseURL, key string) *Client {
	return &Client{base: strings.TrimRight(baseURL, "/"), key: key, http: &http.Client{
		Timeout:       (MaxTimeout + 15) * time.Second,
		Transport:     &http.Transport{MaxIdleConnsPerHost: 8, IdleConnTimeout: time.Minute},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Tools lists the tools of a server.
func (c *Client) Tools(ctx context.Context, r ToolsRequest) (*ToolsResponse, error) {
	var out ToolsResponse
	return &out, c.post(ctx, PathTools, r, &out, false)
}

// Call runs one tool, once. Look at Error.Outcome before doing anything again.
func (c *Client) Call(ctx context.Context, r CallRequest) (*CallResponse, error) {
	var out CallResponse
	return &out, c.post(ctx, PathCall, r, &out, true)
}

// Discover finds the authorization server of an MCP server.
func (c *Client) Discover(ctx context.Context, r DiscoverRequest) (*oauth.Discovery, error) {
	var out oauth.Discovery
	return &out, c.post(ctx, PathDiscover, r, &out, false)
}

// Register registers the Hub at an authorization server.
func (c *Client) Register(ctx context.Context, r RegisterRequest) (*oauth.ClientInfo, error) {
	var out oauth.ClientInfo
	return &out, c.post(ctx, PathRegister, r, &out, false)
}

// Exchange trades an authorization code for tokens.
func (c *Client) Exchange(ctx context.Context, r ExchangeRequest) (*oauth.Token, error) {
	var out oauth.Token
	return &out, c.post(ctx, PathExchange, r, &out, false)
}

// Refresh renews an access token.
func (c *Client) Refresh(ctx context.Context, r RefreshRequest) (*oauth.Token, error) {
	var out oauth.Token
	return &out, c.post(ctx, PathRefresh, r, &out, false)
}

// Revoke revokes a token.
func (c *Client) Revoke(ctx context.Context, r RevokeRequest) (*RevokeResponse, error) {
	var out RevokeResponse
	return &out, c.post(ctx, PathRevoke, r, &out, false)
}

// post returns *Error for every failure. call marks a request whose loss leaves
// the outcome unknown.
func (c *Client) post(ctx context.Context, path string, in, out any, call bool) error {
	// No HTML escaping: it would change and inflate the arguments of a call.
	var raw bytes.Buffer
	enc := json.NewEncoder(&raw)
	enc.SetEscapeHTML(false)
	if enc.Encode(in) != nil {
		return &Error{Code: CodeInvalidRequest, Message: i18n.T("neplatný požadavek"), Outcome: OutcomeNotSent}
	}
	down := &Error{Code: CodeGatewayDown, Message: i18n.T("brána MCP neodpovídá"), Outcome: OutcomeNotSent}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(raw.Bytes()))
	if err != nil {
		return down
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)
	res, err := c.http.Do(req)
	if err != nil {
		var op *net.OpError
		if call && !(errors.As(err, &op) && op.Op == "dial") {
			down.Outcome = OutcomeUnknown
		}
		return down
	}
	defer res.Body.Close()
	if call {
		down.Outcome = OutcomeUnknown
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, MaxListResponse+1))
	if err != nil || len(body) > MaxListResponse {
		return down
	}
	if res.StatusCode != http.StatusOK {
		var e ErrorBody
		if json.Unmarshal(body, &e) != nil || e.Error.Code == "" {
			return down
		}
		return &e.Error
	}
	if json.Unmarshal(body, out) != nil {
		return down
	}
	return nil
}
