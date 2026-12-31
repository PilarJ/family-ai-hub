package oauth

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"familyhub/internal/netguard"
)

// Metadata is the part of authorization server metadata the Hub uses.
type Metadata struct {
	Issuer                    string   `json:"issuer"`
	AuthorizationEndpoint     string   `json:"authorization_endpoint"`
	TokenEndpoint             string   `json:"token_endpoint"`
	RegistrationEndpoint      string   `json:"registration_endpoint,omitempty"`
	RevocationEndpoint        string   `json:"revocation_endpoint,omitempty"`
	ChallengeMethods          []string `json:"code_challenge_methods_supported,omitempty"`
	TokenAuthMethods          []string `json:"token_endpoint_auth_methods_supported,omitempty"`
	IssParameterSupported     bool     `json:"authorization_response_iss_parameter_supported,omitempty"`
	ClientIDMetadataSupported bool     `json:"client_id_metadata_document_supported,omitempty"`
}

// Discovery is what the api needs to start an authorization.
type Discovery struct {
	// Resource is the RFC 8707 resource indicator of the MCP server.
	Resource string   `json:"resource"`
	Scopes   []string `json:"scopes,omitempty"`
	Metadata
}

type resourceMetadata struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported"`
}

// Discover finds the authorization server of an MCP server. The resource the
// server announces must be its own address; a parent of it, which would make the
// tokens valid for more, only when the owner confirmed that.
func (c *Client) Discover(ctx context.Context, serverURL string, allowWider bool) (*Discovery, error) {
	server, ok := c.endpoint(serverURL)
	if !ok {
		return nil, fail("discovery_failed", netguard.ErrInsecure)
	}
	hint, scopes, err := c.challenge(ctx, serverURL)
	if err != nil {
		return nil, fail("discovery_failed", err)
	}
	origin := server.Scheme + "://" + server.Host
	candidates := []string{origin + "/.well-known/oauth-protected-resource"}
	if path := strings.TrimSuffix(server.EscapedPath(), "/"); path != "" {
		candidates = append([]string{candidates[0] + path}, candidates...)
	}
	if hint != "" {
		candidates = []string{hint}
	}
	var prm resourceMetadata
	for _, candidate := range candidates {
		prm = resourceMetadata{}
		if err = c.getJSON(ctx, candidate, &prm); err == nil {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	switch covers(prm.Resource, server) {
	case unrelated:
		return nil, fail("resource_mismatch")
	case wider:
		if !allowWider {
			return nil, fail("resource_wider")
		}
	}
	if len(prm.AuthorizationServers) == 0 {
		return nil, fail("discovery_failed")
	}
	md, err := c.ServerMetadata(ctx, prm.AuthorizationServers[0])
	if err != nil {
		return nil, err
	}
	if len(scopes) == 0 {
		scopes = prm.ScopesSupported
	}
	if len(scopes) > 64 || len(strings.Join(scopes, " ")) > 2048 {
		return nil, fail("discovery_failed")
	}
	return &Discovery{Resource: prm.Resource, Scopes: scopes, Metadata: *md}, nil
}

// challenge asks the MCP server without credentials and reads what it says in
// WWW-Authenticate. A server that says nothing is found by the well-known paths.
func (c *Client) challenge(ctx context.Context, serverURL string) (metadataURL string, scopes []string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, serverURL,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := c.HTTP.Do(req)
	if err != nil {
		return "", nil, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxDocument))
	res.Body.Close()
	challenges, err := oauthex.ParseWWWAuthenticate(res.Header.Values("WWW-Authenticate"))
	if err != nil {
		return "", nil, nil
	}
	for _, ch := range challenges {
		if ch.Scheme == "bearer" {
			return ch.Params["resource_metadata"], strings.Fields(ch.Params["scope"]), nil
		}
	}
	return "", nil, nil
}

type scope int

const (
	unrelated scope = iota
	same
	wider // a parent of the server's address
)

// covers compares the announced resource with the address of the server.
func covers(resource string, server *url.URL) scope {
	r, err := netguard.ParseURL(resource)
	if err != nil || netguard.Origin(r) != netguard.Origin(server) || r.RawQuery != "" && r.RawQuery != server.RawQuery {
		return unrelated
	}
	parent := strings.TrimSuffix(r.EscapedPath(), "/")
	path := strings.TrimSuffix(server.EscapedPath(), "/")
	switch {
	case path == parent && r.RawQuery == server.RawQuery:
		return same
	case path == parent || strings.HasPrefix(path, parent+"/"):
		return wider
	}
	return unrelated
}

// ServerMetadata reads and verifies the metadata of one issuer. Every later
// step goes through it, so endpoints cannot be swapped between steps.
func (c *Client) ServerMetadata(ctx context.Context, issuer string) (*Metadata, error) {
	u, ok := c.endpoint(issuer)
	if !ok || u.RawQuery != "" {
		return nil, fail("discovery_failed")
	}
	origin := u.Scheme + "://" + u.Host
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	candidates := []string{
		origin + "/.well-known/oauth-authorization-server" + path,
		origin + "/.well-known/openid-configuration" + path,
	}
	if path != "" {
		candidates = append(candidates, origin+path+"/.well-known/openid-configuration")
	}
	var md Metadata
	var err error
	for _, candidate := range candidates {
		md = Metadata{}
		if err = c.getJSON(ctx, candidate, &md); err == nil {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	if md.Issuer != issuer {
		return nil, fail("issuer_mismatch")
	}
	if !slices.Contains(md.ChallengeMethods, "S256") {
		return nil, fail("no_pkce")
	}
	for _, e := range []struct {
		url      string
		required bool
	}{{md.AuthorizationEndpoint, true}, {md.TokenEndpoint, true}, {md.RegistrationEndpoint, false}, {md.RevocationEndpoint, false}} {
		if e.url == "" && !e.required {
			continue
		}
		if _, ok := c.endpoint(e.url); !ok {
			return nil, fail("discovery_failed")
		}
	}
	return &md, nil
}
