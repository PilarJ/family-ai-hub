package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"

	"familyhub/internal/audit"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/identity"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	maxRedirectURIs    = 5
	maxURILength       = 512
	maxDynamicClients  = 200
	maxDocumentBytes   = 64 << 10
	documentTimeout    = 5 * time.Second
	registerLock       = 7224190003
	dynamicClientStart = "hubcl_"
)

type client struct {
	ID           string
	Name         string
	RedirectURIs []string
	SecretHash   []byte // set only for pre-registered confidential clients
}

func (c client) static() bool { return c.SecretHash != nil }

var errUnknownClient = domain.ErrInvalid.WithMessage(i18n.T("Neznámá aplikace (client_id)."))

func (s *Server) storedClient(ctx context.Context, id string) (c client, err error) {
	err = s.cfg.Pool.QueryRow(ctx, `SELECT id, name, redirect_uris, secret_hash FROM oauth_clients WHERE id=$1`, id).
		Scan(&c.ID, &c.Name, &c.RedirectURIs, &c.SecretHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, errUnknownClient
	}
	return c, err
}

// cleanName makes a self-chosen client name safe to show.
func cleanName(name string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		// Format characters include the bidirectional overrides.
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, name))
	if r := []rune(name); len(r) > 80 {
		name = string(r[:80])
	}
	if name == "" {
		return i18n.T("Neznámá aplikace")
	}
	return name
}

func parseRedirect(raw string) (*url.URL, bool) {
	if len(raw) > maxURILength || strings.ContainsRune(raw, '#') {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Host == "" || u.Opaque != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, false
	}
	return u, true
}

func isLoopbackHost(h string) bool { return h == "localhost" || h == "127.0.0.1" || h == "::1" }

// allowedRedirect is the policy for clients nobody vetted by hand.
func (s *Server) allowedRedirect(raw string) bool {
	u, ok := parseRedirect(raw)
	if !ok {
		return false
	}
	if u.Scheme == "http" {
		return isLoopbackHost(u.Hostname())
	}
	return isLoopbackHost(u.Hostname()) ||
		(slices.Contains(s.cfg.RedirectHosts, strings.ToLower(u.Hostname())) && (u.Port() == "" || u.Port() == "443"))
}

func (s *Server) redirectMatches(c client, uri string) bool {
	if c.static() {
		return slices.Contains(c.RedirectURIs, uri)
	}
	if !s.allowedRedirect(uri) {
		return false
	}
	got, _ := url.Parse(uri)
	return slices.ContainsFunc(c.RedirectURIs, func(registered string) bool {
		if registered == uri {
			return true
		}
		want, err := url.Parse(registered)
		// Native apps pick a free loopback port for every login.
		return err == nil && isLoopbackHost(want.Hostname()) && want.Scheme == got.Scheme &&
			want.Hostname() == got.Hostname() && want.EscapedPath() == got.EscapedPath() && want.RawQuery == got.RawQuery
	})
}

// CreateClient pre-registers a confidential client (for example Home
// Assistant). Its redirect URIs are matched exactly; the secret is shown once.
func CreateClient(ctx context.Context, pool *pgxpool.Pool, name string, redirectURIs []string) (id, secret string, err error) {
	if strings.TrimSpace(name) == "" || len(redirectURIs) == 0 || len(redirectURIs) > maxRedirectURIs {
		return "", "", domain.ErrInvalid.WithMessage(i18n.T("Zadejte název a 1 až 5 přesměrovacích adres."))
	}
	for _, u := range redirectURIs {
		if _, ok := parseRedirect(u); !ok {
			return "", "", domain.ErrInvalid.WithMessage(i18n.T("Přesměrovací adresa musí být http(s) URL bez fragmentu."))
		}
	}
	id, secret = identity.NewToken("hubapp_"), identity.NewToken("hubsec_")
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO oauth_clients(id,name,redirect_uris,secret_hash,auth_method)
			VALUES($1,$2,$3,$4,'client_secret_post')`, id, cleanName(name), redirectURIs, identity.HashToken(secret)); err != nil {
			return err
		}
		return audit.Write(ctx, tx, nil, "oauth.client_create", "oauth_client", id, "ok")
	})
	if err != nil {
		return "", "", err
	}
	return id, secret, nil
}

// register implements dynamic client registration (RFC 7591) for public clients.
func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	if !s.registerLimit.allow(s.clientIP(r)) {
		w.Header().Set("Retry-After", "30")
		oauthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many registrations")
		return
	}
	var in struct {
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
		GrantTypes   []string `json:"grant_types"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON")
		return
	}
	if len(in.RedirectURIs) == 0 || len(in.RedirectURIs) > maxRedirectURIs ||
		slices.ContainsFunc(in.RedirectURIs, func(u string) bool { return !s.allowedRedirect(u) }) {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect URI is not allowed")
		return
	}
	if len(in.GrantTypes) > 0 && !slices.Contains(in.GrantTypes, "authorization_code") {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "authorization_code grant is required")
		return
	}
	ctx := r.Context()
	id, name := identity.NewToken(dynamicClientStart), cleanName(in.ClientName)
	full := false
	err := pgx.BeginFunc(ctx, s.cfg.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", registerLock); err != nil {
			return err
		}
		// Clients that completed an authorization are never removed.
		if _, err := tx.Exec(ctx, `DELETE FROM oauth_clients WHERE last_used_at IS NULL AND secret_hash IS NULL
			AND created_at < now() - interval '24 hours'`); err != nil {
			return err
		}
		var n int
		count := `SELECT count(*) FROM oauth_clients WHERE secret_hash IS NULL AND starts_with(id,$1)`
		if err := tx.QueryRow(ctx, count, dynamicClientStart).Scan(&n); err != nil {
			return err
		}
		if n >= maxDynamicClients {
			tag, err := tx.Exec(ctx, `DELETE FROM oauth_clients WHERE id IN (SELECT id FROM oauth_clients
				WHERE last_used_at IS NULL AND secret_hash IS NULL AND created_at < now() - interval '15 minutes'
				ORDER BY created_at LIMIT $1)`, n-maxDynamicClients+1)
			if err != nil {
				return err
			}
			if n-int(tag.RowsAffected()) >= maxDynamicClients {
				full = true
				return nil
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO oauth_clients(id,name,redirect_uris) VALUES($1,$2,$3)`, id, name, in.RedirectURIs); err != nil {
			return err
		}
		return audit.Write(ctx, tx, nil, "oauth.register", "oauth_client", id, "ok")
	})
	switch {
	case err != nil:
		internalError(w, r, err)
	case full:
		oauthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "client registry is full")
	default:
		writeJSON(w, http.StatusCreated, map[string]any{
			"client_id":                  id,
			"client_id_issued_at":        time.Now().Unix(),
			"client_name":                name,
			"redirect_uris":              in.RedirectURIs,
			"grant_types":                []string{"authorization_code", "refresh_token"},
			"response_types":             []string{"code"},
			"token_endpoint_auth_method": "none",
		})
	}
}

// ---- client ID metadata documents ----

var blockedNets = func() (out []netip.Prefix) {
	for _, p := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"::/96", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16", "fec0::/10",
	} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

// publicIP reports whether an address is an ordinary public unicast address.
func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	// IsPrivate covers RFC 1918 and ULA; IsGlobalUnicast excludes loopback,
	// link-local, multicast and unspecified.
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	return !slices.ContainsFunc(blockedNets, func(p netip.Prefix) bool { return p.Contains(ip) })
}

func isDocumentURL(id string) bool { return strings.HasPrefix(id, "https://") }

func (s *Server) documentClient() *http.Client {
	dialer := &net.Dialer{
		// Control sees the address actually being connected to, so DNS
		// rebinding cannot get around the check.
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !s.allowIP(ap.Addr()) {
				return errors.New("address is not public")
			}
			return nil
		},
	}
	return &http.Client{
		Timeout: documentTimeout,
		Transport: &http.Transport{
			Proxy: nil, DialContext: dialer.DialContext, TLSClientConfig: s.cimdTLS,
			DisableKeepAlives: true, ForceAttemptHTTP2: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (s *Server) fetchDocument(ctx context.Context, id string) (c client, err error) {
	u, err := url.Parse(id)
	if err != nil || len(id) > maxURILength || u.Scheme != "https" || u.Host == "" || u.User != nil ||
		u.Path == "" || u.Path == "/" || strings.ContainsRune(id, '#') {
		return c, fmt.Errorf("invalid client_id URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	if err != nil {
		return c, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := s.documentClient().Do(req)
	if err != nil {
		return c, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return c, fmt.Errorf("status %d", res.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxDocumentBytes+1))
	if err != nil || len(raw) > maxDocumentBytes {
		return c, fmt.Errorf("document unreadable or too large")
	}
	var doc struct {
		ClientID     string   `json:"client_id"`
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
		AuthMethod   string   `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return c, err
	}
	// private_key_jwt documents (ChatGPT) are served as public clients, which
	// is what they fall back to when the server offers no JWT authentication.
	if doc.ClientID != id || !slices.Contains([]string{"", "none", "private_key_jwt"}, doc.AuthMethod) {
		return c, fmt.Errorf("document does not describe a public client with this client_id")
	}
	c = client{ID: id, Name: cleanName(doc.ClientName)}
	for _, uri := range doc.RedirectURIs {
		if s.allowedRedirect(uri) && len(c.RedirectURIs) < 20 {
			c.RedirectURIs = append(c.RedirectURIs, uri)
		}
	}
	if len(c.RedirectURIs) == 0 {
		return c, fmt.Errorf("no allowed redirect URI")
	}
	return c, nil
}

// documentBackedClient fetches the metadata document and stores what it said,
// so that the consent post and the token endpoint need no further fetch.
func (s *Server) documentBackedClient(ctx context.Context, id string) (client, error) {
	c, err := s.fetchDocument(ctx, id)
	if err != nil {
		return c, errUnknownClient.WithMessage(i18n.T("Metadata aplikace se nepodařilo bezpečně načíst."))
	}
	_, err = s.cfg.Pool.Exec(ctx, `INSERT INTO oauth_clients(id,name,redirect_uris) VALUES($1,$2,$3)
		ON CONFLICT (id) DO UPDATE SET name=$2, redirect_uris=$3 WHERE oauth_clients.secret_hash IS NULL`,
		c.ID, c.Name, c.RedirectURIs)
	return c, err
}
