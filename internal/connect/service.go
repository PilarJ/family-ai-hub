// Package connect is the api side of the MCP gateway: the servers the owner
// added, the accounts and their credentials, who may use which tool, the calls
// and the confirmations of orders. It never connects to a foreign server; every
// outbound step goes through the gateway.
package connect

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"familyhub/internal/apps"
	"familyhub/internal/audit"
	"familyhub/internal/domain"
	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/gateway/oauth"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Paths of the Hub that belong to this package.
const (
	CallbackPath       = "/connections/mcp/callback"       // web page calling FinishLink
	ConfirmationPath   = "/connections/mcp/confirmations/" // web page of one confirmation
	ClientMetadataPath = "/oauth/client-metadata.json"     // served by the public listener
)

const baseSetting = "mcp_base_url"

// Gateway is what the package needs from the gateway; *gwapi.Client is one.
type Gateway interface {
	Tools(context.Context, gwapi.ToolsRequest) (*gwapi.ToolsResponse, error)
	Call(context.Context, gwapi.CallRequest) (*gwapi.CallResponse, error)
	Discover(context.Context, gwapi.DiscoverRequest) (*oauth.Discovery, error)
	Register(context.Context, gwapi.RegisterRequest) (*oauth.ClientInfo, error)
	Exchange(context.Context, gwapi.ExchangeRequest) (*oauth.Token, error)
	Refresh(context.Context, gwapi.RefreshRequest) (*oauth.Token, error)
	Revoke(context.Context, gwapi.RevokeRequest) (*gwapi.RevokeResponse, error)
}

// Config sets up the service.
type Config struct {
	Pool      *pgxpool.Pool
	SecretKey []byte // HUB_SECRET_KEY, at least 32 bytes
	Gateway   Gateway
	// BaseURL is where members open the web pages. A process without the pages
	// leaves it empty and reads what the other one announced.
	BaseURL string
	// PublicURL returns the https address of the public listener, "" while
	// there is none. The owner can change it while the process runs.
	PublicURL func() string
	// On tells whether the owner has this part of the Hub switched on; nil
	// means yes. Off, nothing is offered or sent and the data stay.
	On func(context.Context) bool
	// Since is when the part was last switched on: an order made before is not
	// confirmed any more. nil or zero sets no limit.
	Since func(context.Context) time.Time
	// AppDir is settings/host, the exchange with the helper that runs local
	// apps; "" means this process cannot manage them.
	AppDir apps.Dir
}

// Service implements the features; web pages and MCP call it.
type Service struct {
	cfg   Config
	pool  *pgxpool.Pool
	gw    Gateway
	aead  cipher.AEAD
	slots slots

	mu    sync.Mutex
	calls map[string]uint64 // by result, for metrics
	apps  sync.Mutex        // one writer of the helper's files
}

// New checks the configuration.
func New(cfg Config) (*Service, error) {
	if cfg.Pool == nil || cfg.Gateway == nil || len(cfg.SecretKey) < 32 {
		return nil, errors.New(i18n.T("connect: chybí databáze, brána nebo tajný klíč"))
	}
	mac := hmac.New(sha256.New, cfg.SecretKey)
	mac.Write([]byte("family-hub/mcp-credentials/v1"))
	block, err := aes.NewCipher(mac.Sum(nil))
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	return &Service{cfg: cfg, pool: cfg.Pool, gw: cfg.Gateway, aead: aead, calls: map[string]uint64{},
		slots: slots{server: map[string]int{}}}, nil
}

// Announce stores the address of the web pages for the other processes.
func (s *Service) Announce(ctx context.Context) error {
	if s.cfg.BaseURL == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO settings(key,value) VALUES($1,to_jsonb($2::text))
		ON CONFLICT (key) DO UPDATE SET value=excluded.value`, baseSetting, s.cfg.BaseURL)
	return err
}

func (s *Service) base(ctx context.Context) (string, error) {
	if s.cfg.BaseURL != "" {
		return s.cfg.BaseURL, nil
	}
	var base string
	err := s.pool.QueryRow(ctx, `SELECT value #>> '{}' FROM settings WHERE key=$1`, baseSetting).Scan(&base)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return base, err
}

func (s *Service) on(ctx context.Context) bool { return s.cfg.On == nil || s.cfg.On(ctx) }

var errOff = domain.ErrForbidden.WithMessage(i18n.T("Servery pro AI jsou vypnuté. Vlastník je zapne v Nastavení, Části Hubu."))

// publicURL is "" unless there is an https address others can fetch from.
func (s *Service) publicURL() string {
	if s.cfg.PublicURL == nil {
		return ""
	}
	u := strings.TrimRight(s.cfg.PublicURL(), "/")
	if !strings.HasPrefix(u, "https://") {
		return ""
	}
	return u
}

// Errors of this package beyond the shared ones.
var (
	ErrAccountMissing = &domain.Error{Code: "account_missing", Status: http.StatusConflict,
		Message: i18n.T("K tomuto serveru není připojený účet. Připojte ho v Hubu.")}
	ErrNeedsReconnect = &domain.Error{Code: "needs_reconnect", Status: http.StatusConflict,
		Message: i18n.T("Přihlášení k serveru vypršelo nebo bylo zrušeno. Připojte účet znovu.")}
	ErrToolChanged = &domain.Error{Code: gwapi.CodeToolChanged, Status: http.StatusConflict,
		Message: i18n.T("Nástroj se na serveru změnil. Vlastník ho musí znovu schválit; nic se neodeslalo.")}
	ErrToolDiffers = &domain.Error{Code: "tool_differs", Status: http.StatusConflict,
		Message: i18n.T("Server ukazuje vašemu účtu jinou definici nástroje, než vlastník schválil. Nic se neodeslalo; řekněte to vlastníkovi.")}
	ErrBusy = &domain.Error{Code: gwapi.CodeBusy, Status: http.StatusServiceUnavailable,
		Message: i18n.T("Server právě zpracovává příliš mnoho požadavků. Nic se neodeslalo, zkuste to za chvíli.")}
	ErrReauth = &domain.Error{Code: "reauth_required", Status: http.StatusForbidden,
		Message: i18n.T("Pro potvrzení se znovu přihlaste.")}
	ErrLinkRefused = &domain.Error{Code: "link_refused", Status: http.StatusBadRequest,
		Message: i18n.T("Server připojení účtu nepovolil.")}
	ErrLinkFailed = &domain.Error{Code: "link_failed", Status: http.StatusBadRequest,
		Message: i18n.T("Připojení účtu se nepovedlo, zkuste to znovu.")}
	ErrNoRegistration = &domain.Error{Code: "no_registration", Status: http.StatusConflict,
		Message: i18n.T("Server neumí aplikaci zaregistrovat sám. Vlastník musí zadat údaje klienta.")}
)

// gatewayError turns a failure of the gateway into a public error. Its message
// is already Czech text without anything of the foreign server.
func gatewayError(err error) error {
	var e *gwapi.Error
	if !errors.As(err, &e) {
		return err
	}
	if e.Code == "invalid_grant" {
		return ErrNeedsReconnect
	}
	message := i18n.T("Server neodpověděl správně.")
	if first, size := utf8.DecodeRuneInString(e.Message); size > 0 {
		message = string(unicode.ToUpper(first)) + e.Message[size:] + "."
	}
	if e.Outcome == gwapi.OutcomeUnknown {
		message += i18n.T(" Není jisté, zda se operace provedla; neopakujte ji bez ověření.")
	}
	return &domain.Error{Code: e.Code, Status: http.StatusBadGateway, Message: message}
}

func codeOf(err error) string {
	if err == nil {
		return "ok"
	}
	var g *gwapi.Error
	if errors.As(err, &g) {
		return g.Code
	}
	return domain.AsError(err).Code
}

// person is a member signed in to the web pages; an AI token is never one.
func person(actor *domain.Identity) error {
	if actor == nil {
		return domain.ErrUnauthorized
	}
	p := actor.Principal.Profile
	if actor.ConnectionKind != domain.ConnSession || p != domain.ProfileAdult && p != domain.ProfileChild {
		return domain.ErrForbidden
	}
	return nil
}

func owner(actor *domain.Identity) error {
	if err := person(actor); err != nil {
		return err
	}
	if !actor.Principal.IsOwner {
		return domain.ErrForbidden
	}
	return nil
}

func (s *Service) audit(ctx context.Context, id *domain.Identity, op, objType, objID string, result error) {
	if err := audit.Write(context.WithoutCancel(ctx), s.pool, id, op, objType, objID, codeOf(result)); err != nil {
		slog.ErrorContext(ctx, "audit write failed", "operation", op, "err", err)
	}
}

// secret is what is stored encrypted. Which fields are set depends on the use.
type secret struct {
	Value       string            `json:"value,omitempty"` // token or header value
	Access      string            `json:"access,omitempty"`
	Refresh     string            `json:"refresh,omitempty"`
	Issuer      string            `json:"issuer,omitempty"`
	Resource    string            `json:"resource,omitempty"`
	Scope       string            `json:"scope,omitempty"`
	Verifier    string            `json:"verifier,omitempty"`
	RedirectURI string            `json:"redirect_uri,omitempty"`
	Client      *oauth.ClientInfo `json:"client,omitempty"`
	Manual      bool              `json:"manual,omitempty"` // the owner registered the client
}

// seal encrypts a value bound to its row: moved to another row it cannot be
// opened.
func (s *Service) seal(v secret, row ...string) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, s.aead.NonceSize())
	_, _ = rand.Read(nonce) // never fails
	return s.aead.Seal(nonce, nonce, raw, []byte(strings.Join(row, "|"))), nil
}

func (s *Service) open(sealed []byte, row ...string) (secret, error) {
	var v secret
	n := s.aead.NonceSize()
	if len(sealed) < n {
		return v, errors.New("connect: stored credential is damaged")
	}
	raw, err := s.aead.Open(nil, sealed[:n], sealed[n:], []byte(strings.Join(row, "|")))
	if err != nil {
		return v, errors.New("connect: stored credential does not belong to this row")
	}
	return v, json.Unmarshal(raw, &v)
}

// Limits of calls on this side, so that a slow or broken gateway holds only a
// bounded part of the api: it takes no database connection while waiting.
const (
	maxCalls          = 16
	maxCallsPerServer = gwapi.PerServerCalls
	slotWait          = 500 * time.Millisecond
)

type slots struct {
	mu     sync.Mutex
	total  int
	server map[string]int
}

func (l *slots) try(server string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.total >= maxCalls || l.server[server] >= maxCallsPerServer {
		return false
	}
	l.total++
	l.server[server]++
	return true
}

// enter takes a slot and returns how to give it back.
func (s *Service) enter(ctx context.Context, server string) (func(), error) {
	deadline := time.Now().Add(slotWait)
	for !s.slots.try(server) {
		if time.Now().After(deadline) || ctx.Err() != nil {
			return nil, ErrBusy
		}
		time.Sleep(20 * time.Millisecond)
	}
	return func() {
		s.slots.mu.Lock()
		defer s.slots.mu.Unlock()
		s.slots.total--
		s.slots.server[server]--
	}, nil
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrNotFound
	}
	return err
}

// uuid checks an identifier from a form before it reaches the database.
func uuid(id string) error {
	if len(id) != 36 {
		return domain.ErrNotFound
	}
	for i, r := range id {
		dash := i == 8 || i == 13 || i == 18 || i == 23
		if dash != (r == '-') || !dash && !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return domain.ErrNotFound
		}
	}
	return nil
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
