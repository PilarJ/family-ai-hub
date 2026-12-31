package oauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"familyhub/internal/netguard"
)

// ClientInfo is the Hub's registration at one authorization server.
type ClientInfo struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret,omitempty"`
	// AuthMethod is none, client_secret_basic or client_secret_post.
	AuthMethod string `json:"token_endpoint_auth_method,omitempty"`
}

// RegisterRequest asks for dynamic client registration.
type RegisterRequest struct {
	Issuer      string `json:"issuer"`
	RedirectURI string `json:"redirect_uri"`
	ClientName  string `json:"client_name"`
	Scope       string `json:"scope,omitempty"`
}

// ExchangeRequest trades the code of the callback for tokens. Iss is the iss
// parameter of the callback, empty when it had none.
type ExchangeRequest struct {
	Issuer      string     `json:"issuer"`
	Client      ClientInfo `json:"client"`
	Code        string     `json:"code"`
	Verifier    string     `json:"code_verifier"`
	RedirectURI string     `json:"redirect_uri"`
	Resource    string     `json:"resource,omitempty"`
	Iss         string     `json:"iss,omitempty"`
}

// RefreshRequest renews an access token at the issuer it came from.
type RefreshRequest struct {
	Issuer       string     `json:"issuer"`
	Client       ClientInfo `json:"client"`
	RefreshToken string     `json:"refresh_token"`
	Resource     string     `json:"resource,omitempty"`
	Scope        string     `json:"scope,omitempty"`
}

// RevokeRequest revokes one token. Hint is access_token or refresh_token.
type RevokeRequest struct {
	Issuer string     `json:"issuer"`
	Client ClientInfo `json:"client"`
	Token  string     `json:"token"`
	Hint   string     `json:"token_type_hint,omitempty"`
}

// Token is an answer of the token endpoint.
type Token struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	Scope        string `json:"scope,omitempty"`
	// ExpiresIn is in seconds; zero means the server did not say.
	ExpiresIn int64 `json:"expires_in,omitempty"`
}

// Register performs dynamic client registration (RFC 7591) as a public client.
func (c *Client) Register(ctx context.Context, r RegisterRequest) (ClientInfo, error) {
	md, err := c.ServerMetadata(ctx, r.Issuer)
	if err != nil {
		return ClientInfo{}, err
	}
	if md.RegistrationEndpoint == "" {
		return ClientInfo{}, fail("no_registration")
	}
	redirect, err := netguard.ParseURL(r.RedirectURI)
	if err != nil {
		return ClientInfo{}, fail("registration_failed", err)
	}
	kind := "web"
	if h := redirect.Hostname(); h == "localhost" || h == "127.0.0.1" || h == "::1" {
		kind = "native"
	}
	body := map[string]any{
		"client_name": r.ClientName, "redirect_uris": []string{r.RedirectURI}, "application_type": kind,
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
		"token_endpoint_auth_method": "none",
	}
	if r.Scope != "" {
		body["scope"] = r.Scope
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return ClientInfo{}, fail("registration_failed", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, md.RegistrationEndpoint, strings.NewReader(string(raw)))
	if err != nil {
		return ClientInfo{}, fail("registration_failed", err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, answer, err := c.do(req)
	if err != nil {
		return ClientInfo{}, fail("registration_failed", err)
	}
	var out ClientInfo
	if res.StatusCode/100 != 2 || json.Unmarshal(answer, &out) != nil || out.ClientID == "" ||
		len(out.ClientID) > 2048 || len(out.ClientSecret) > 2048 {
		return ClientInfo{}, fail("registration_failed")
	}
	if !slices.Contains([]string{"", "none", "client_secret_basic", "client_secret_post"}, out.AuthMethod) {
		return ClientInfo{}, fail("registration_failed")
	}
	return out, nil
}

// Exchange finishes the authorization code flow.
func (c *Client) Exchange(ctx context.Context, r ExchangeRequest) (*Token, error) {
	md, err := c.ServerMetadata(ctx, r.Issuer)
	if err != nil {
		return nil, err
	}
	if err := CheckIssuer(md.Issuer, r.Iss, md.IssParameterSupported); err != nil {
		return nil, err
	}
	return c.token(ctx, md, r.Client, url.Values{
		"grant_type": {"authorization_code"}, "code": {r.Code}, "code_verifier": {r.Verifier},
		"redirect_uri": {r.RedirectURI},
	}, r.Resource)
}

// Refresh renews the access token. The api keeps the old refresh token when the
// answer has none.
func (c *Client) Refresh(ctx context.Context, r RefreshRequest) (*Token, error) {
	md, err := c.ServerMetadata(ctx, r.Issuer)
	if err != nil {
		return nil, err
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {r.RefreshToken}}
	if r.Scope != "" {
		form.Set("scope", r.Scope)
	}
	return c.token(ctx, md, r.Client, form, r.Resource)
}

// Revoke reports false when the server offers no revocation.
func (c *Client) Revoke(ctx context.Context, r RevokeRequest) (bool, error) {
	md, err := c.ServerMetadata(ctx, r.Issuer)
	if err != nil {
		return false, err
	}
	if md.RevocationEndpoint == "" {
		return false, nil
	}
	form := url.Values{"token": {r.Token}}
	if r.Hint != "" {
		form.Set("token_type_hint", r.Hint)
	}
	res, _, err := c.post(ctx, md, md.RevocationEndpoint, r.Client, form)
	if err != nil || res.StatusCode != http.StatusOK {
		return false, fail("revocation_failed", err)
	}
	return true, nil
}

// post sends a form with the client's authentication.
func (c *Client) post(ctx context.Context, md *Metadata, endpoint string, client ClientInfo, form url.Values) (*http.Response, []byte, error) {
	method := client.AuthMethod
	if method == "" && client.ClientSecret != "" {
		method = "client_secret_basic"
		if len(md.TokenAuthMethods) > 0 && !slices.Contains(md.TokenAuthMethods, method) {
			method = "client_secret_post"
		}
	}
	switch method {
	case "client_secret_post":
		form.Set("client_id", client.ClientID)
		form.Set("client_secret", client.ClientSecret)
	case "client_secret_basic":
	default:
		form.Set("client_id", client.ClientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if method == "client_secret_basic" {
		req.SetBasicAuth(url.QueryEscape(client.ClientID), url.QueryEscape(client.ClientSecret))
	}
	return c.do(req)
}

// errorCodes are the only values of the server's answer that leave this package.
var errorCodes = []string{"invalid_grant", "invalid_client", "invalid_request", "invalid_scope",
	"invalid_target", "unauthorized_client", "unsupported_grant_type"}

func (c *Client) token(ctx context.Context, md *Metadata, client ClientInfo, form url.Values, resource string) (*Token, error) {
	if resource != "" {
		form.Set("resource", resource)
	}
	res, body, err := c.post(ctx, md, md.TokenEndpoint, client, form)
	if err != nil {
		return nil, fail("token_failed", err)
	}
	var out struct {
		Token
		Type  string `json:"token_type"`
		Error string `json:"error"`
	}
	parsed := json.Unmarshal(body, &out) == nil
	if res.StatusCode != http.StatusOK {
		if i := slices.Index(errorCodes, out.Error); parsed && i >= 0 {
			return nil, fail(errorCodes[i])
		}
		return nil, fail("token_failed")
	}
	if !parsed || !strings.EqualFold(out.Type, "bearer") || !usable(out.AccessToken) ||
		out.RefreshToken != "" && !usable(out.RefreshToken) || len(out.Scope) > 4096 {
		return nil, fail("token_failed")
	}
	out.ExpiresIn = max(out.ExpiresIn, 0)
	return &out.Token, nil
}

// usable rejects values that cannot travel in a header.
func usable(token string) bool {
	return token != "" && len(token) <= 16<<10 && !strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' })
}
