// Package oauth is the client side of MCP authorization: discovery, client
// registration, PKCE, code exchange, refresh and revocation. It keeps no state;
// the api stores what has to survive. Every request goes through the given
// client, which in production is a netguard client.
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"familyhub/internal/netguard"
)

const maxDocument = 64 << 10

// Error carries a code from a fixed set. Its text never contains anything a
// foreign server sent; the cause is kept for classification only.
type Error struct {
	Code  string
	cause error
}

func (e *Error) Error() string { return "oauth: " + e.Code }
func (e *Error) Unwrap() error { return e.cause }

func fail(code string, cause ...error) error {
	e := &Error{Code: code}
	if len(cause) > 0 {
		e.cause = cause[0]
	}
	return e
}

// Client talks to authorization servers.
type Client struct {
	HTTP *http.Client
	// Allow mirrors the owner's exception of the network policy. It matters for
	// the authorization endpoint, which the member's browser opens.
	Allow func(hostport string) bool
}

// endpoint accepts an https URL, or http for a permitted local host.
func (c *Client) endpoint(raw string) (*url.URL, bool) {
	u, err := netguard.ParseURL(raw)
	if err != nil || u.Scheme == "http" && (c.Allow == nil || !c.Allow(netguard.HostPort(u))) {
		return nil, false
	}
	return u, true
}

// do sends a request and reads a bounded answer.
func (c *Client) do(req *http.Request) (*http.Response, []byte, error) {
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxDocument+1))
	limit := netguard.JSONLimit{MaxValues: 2000, MaxDepth: 32}
	if err == nil && (len(body) > maxDocument || !limit.Allow(body)) {
		err = netguard.ErrTooLarge
	}
	return res, body, err
}

func (c *Client) getJSON(ctx context.Context, target string, out any) error {
	if _, ok := c.endpoint(target); !ok {
		return fail("discovery_failed", netguard.ErrInsecure)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return fail("discovery_failed", err)
	}
	req.Header.Set("Accept", "application/json")
	res, body, err := c.do(req)
	if err != nil {
		return fail("discovery_failed", err)
	}
	if res.StatusCode != http.StatusOK || json.Unmarshal(body, out) != nil {
		return fail("discovery_failed")
	}
	return nil
}

func randomString() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails since Go 1.24
	return base64.RawURLEncoding.EncodeToString(b)
}

// NewState returns a value the api binds to the session and the member.
func NewState() string { return randomString() }

// NewPKCE returns a verifier and its S256 challenge.
func NewPKCE() (verifier, challenge string) {
	verifier = randomString()
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// AuthRequest describes the redirect of the member's browser.
type AuthRequest struct {
	Endpoint, ClientID, RedirectURI, State, Challenge, Resource string
	Scopes                                                      []string
}

// AuthorizationURL builds the address the member's browser is sent to. Endpoint
// comes from Discover, which already validated it.
func AuthorizationURL(r AuthRequest) (string, error) {
	u, err := netguard.ParseURL(r.Endpoint)
	if err != nil {
		return "", fail("discovery_failed", err)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", r.ClientID)
	q.Set("redirect_uri", r.RedirectURI)
	q.Set("state", r.State)
	q.Set("code_challenge", r.Challenge)
	q.Set("code_challenge_method", "S256")
	if r.Resource != "" {
		q.Set("resource", r.Resource)
	}
	if len(r.Scopes) > 0 {
		q.Set("scope", strings.Join(r.Scopes, " "))
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// CheckIssuer compares the iss parameter of the callback with the issuer the
// authorization started at (RFC 9207). required is the server's promise to send it.
func CheckIssuer(issuer, iss string, required bool) error {
	if iss != issuer && (iss != "" || required) {
		return fail("iss_mismatch")
	}
	return nil
}
