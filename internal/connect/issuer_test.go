package connect

// The client the owner registered belongs to one authorization server.

import (
	"context"
	"strings"
	"testing"

	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/gateway/oauth"
)

// during runs a hook once inside a request to the gateway: the time in which a
// link and the owner, or two links, meet.
type during struct {
	Gateway
	discover, register func()
}

func (d *during) Discover(ctx context.Context, r gwapi.DiscoverRequest) (*oauth.Discovery, error) {
	found, err := d.Gateway.Discover(ctx, r)
	if hook := d.discover; hook != nil {
		d.discover = nil
		hook()
	}
	return found, err
}

func (d *during) Register(ctx context.Context, r gwapi.RegisterRequest) (*oauth.ClientInfo, error) {
	info, err := d.Gateway.Register(ctx, r)
	if hook := d.register; hook != nil {
		d.register = nil
		hook()
	}
	return info, err
}

func (w *world) shopServer(a *authShop, clientID string) string {
	w.t.Helper()
	secret := ""
	if clientID != "" {
		secret = "s3cret"
	}
	id, err := w.s.AddServer(ctx, w.web("adam"), ServerInput{Slug: "shop", Name: "Shop", Kind: "remote", URL: a.front.URL + "/mcp",
		AllowPrivate: true, Auth: "oauth", AccountMode: "household", ClientID: clientID, ClientSecret: secret})
	w.must(err)
	return id
}

func (w *world) boundTo(s *Service) string {
	w.t.Helper()
	list, err := s.Servers(ctx, w.web("adam"))
	w.must(err)
	return list[0].ClientIssuer
}

// clientID is the client the next sign-in would use.
func (w *world) clientID(s *Service, server string) string {
	w.t.Helper()
	to, err := s.StartLink(ctx, w.web("adam"), server)
	w.must(err)
	_, rest, _ := strings.Cut(to, "client_id=")
	id, _, _ := strings.Cut(rest, "&")
	return id
}

func refusesMoved(w *world, s *Service, a *authShop, server string) {
	w.t.Helper()
	a.moved = "/other"
	to, err := s.StartLink(ctx, w.web("adam"), server)
	wantCode(w.t, err, "state_conflict")
	if to != "" || a.stray != 0 || w.boundTo(s) != a.front.URL {
		w.t.Error("another authorization server", to, a.stray, w.boundTo(s))
	}
}

func TestAClientEnteredAgainStaysBoundToItsIssuer(t *testing.T) {
	for name, key := range map[string]string{"readable": string(secretKey), "changed key": otherKey} {
		t.Run(name, func(t *testing.T) {
			w, a := newWorld(t), newAuthShop(t)
			owner := w.web("adam")
			server := w.shopServer(a, "mine")
			if w.boundTo(w.s) != "" {
				t.Error("bound before any link")
			}
			if w.clientID(w.s, server) != "mine" || w.boundTo(w.s) != a.front.URL {
				t.Fatal("the first link does not bind", w.boundTo(w.s))
			}
			s := w.withKey(key, "")
			if w.boundTo(s) != a.front.URL {
				t.Error("the binding is lost with the key")
			}
			w.must(s.SetClient(ctx, owner, server, "mine2", "new-secret"))
			refusesMoved(w, s, a, server)
			a.moved = ""
			if w.clientID(s, server) != "mine2" {
				t.Error("the new client is not used")
			}
		})
	}
}

// A registration of the Hub's own tells where the owner's one belongs too.
func TestAClientEnteredAfterARegistrationIsBound(t *testing.T) {
	w, a := newWorld(t), newAuthShop(t)
	server := w.shopServer(a, "")
	if w.clientID(w.s, server) != "registered" {
		t.Fatal("not registered")
	}
	w.must(w.s.SetClient(ctx, w.web("adam"), server, "mine", "s3cret"))
	refusesMoved(w, w.s, a, server)
}

func TestOfTwoFirstLinksOnlyOneIssuerIsBound(t *testing.T) {
	w, a := newWorld(t), newAuthShop(t)
	server := w.shopServer(a, "mine")
	first := w.s
	gw := &during{Gateway: w.gw}
	first.gw = gw
	gw.discover = func() { // this one was told A; meanwhile another binds B
		a.moved = "/other"
		if w.clientID(first, server) != "mine" {
			t.Error("second link")
		}
	}
	_, err := first.StartLink(ctx, w.web("adam"), server)
	wantCode(t, err, "state_conflict")
	if got := w.boundTo(first); got != a.front.URL+"/other" {
		t.Error("bound", got)
	}
}

func TestALinkDoesNotOverwriteAClientEnteredMeanwhile(t *testing.T) {
	for _, client := range []string{"mine", ""} { // the owner's, and a registration
		w, a := newWorld(t), newAuthShop(t)
		server := w.shopServer(a, client)
		owner := w.web("adam")
		gw := &during{Gateway: w.gw}
		w.s.gw = gw
		enter := func() { w.must(w.s.SetClient(ctx, owner, server, "newer", "new-secret")) }
		if client == "" {
			gw.register = enter
		} else {
			gw.discover = enter
		}
		_, err := w.s.StartLink(ctx, owner, server)
		w.must(err)
		if got := w.clientID(w.s, server); got != "newer" {
			t.Errorf("after a link with %q the client is %q", client, got)
		}
	}
}
