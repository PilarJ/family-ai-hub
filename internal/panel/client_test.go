package panel_test

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/httpapi"
	"familyhub/internal/identity"
	"familyhub/internal/modules"
	"familyhub/internal/panelgate"
	"familyhub/internal/tlsgen"
)

// The client of the Home Assistant integration against the private listener:
// TLS with a pinned certificate, a panel token and the real operations.
func TestIntegrationClientAgainstHub(t *testing.T) {
	clientAgainstHub(t, false)
}

// The same client, writes and revocation included, through the panel gate,
// pinned to the certificate the gate publishes for the page Nástěnka.
func TestIntegrationClientThroughTheGate(t *testing.T) {
	clientAgainstHub(t, true)
}

func clientAgainstHub(t *testing.T, gated bool) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed: the Home Assistant integration was NOT tested")
	}
	w := famtest.New(t, modules.Catalog)
	for _, m := range []string{domain.ModTodo, domain.ModLists, domain.ModCalendar} {
		w.Publish("panel", m)
	}
	// The first list is made by a person; a panel cannot.
	famtest.Do[map[string]any](w, "adam", "list_create", args{"name": "Nákup", "space": "family"})
	task(w, "adam", "Vynést koš", "2026-12-30", "family")
	famtest.Do[map[string]any](w, "adam", "event_create", args{"title": "Výlet", "start": "2027-01-01", "end": "2027-01-02", "space": "family"})

	accounts := identity.New(w.Pool)
	token, connection, err := accounts.CreatePAT(t.Context(), nil, w.IDs["panel"].Principal.Name, "Home Assistant")
	w.Must(err)
	personal, _, err := accounts.CreatePAT(t.Context(), nil, w.IDs["adam"].Principal.Name, "notebook")
	w.Must(err)

	srv := httptest.NewUnstartedServer(nil)
	base := "https://" + srv.Listener.Addr().String()
	srv.Config.Handler = httpapi.NewPrivate(httpapi.Deps{Auth: accounts, Modules: w.Runner, Audience: domain.AudiencePrivate, BaseURL: base})
	srv.StartTLS()
	defer srv.Close()

	run := func(address, fingerprint string, extra ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), python, "-B", filepath.FromSlash("../../deploy/ha-integration/tests/against_hub.py"))
		cmd.Env = append(append(os.Environ(), "HUB_URL="+address, "HUB_TOKEN="+token, "HUB_FINGERPRINT="+fingerprint), extra...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	cert := filepath.Join(t.TempDir(), "tls.crt")
	w.Must(os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600))
	direct, err := tlsgen.Fingerprint(cert)
	w.Must(err)

	address, pinned := base, direct
	if gated {
		address, pinned = gate(t, w, base)
	}
	run(address, pinned)

	// A personal token is good at home and not through the gate.
	ask := func(address, bearer string) int {
		t.Helper()
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		req, err := http.NewRequest(http.MethodGet, address+"/v1/me", nil)
		w.Must(err)
		req.Header.Set("Authorization", "Bearer "+bearer)
		res, err := client.Do(req)
		w.Must(err)
		defer res.Body.Close()
		return res.StatusCode
	}
	want := http.StatusOK
	if gated {
		want = http.StatusUnauthorized
	}
	if got := ask(address, personal); got != want {
		t.Errorf("personal token: %d, want %d", got, want)
	}

	w.Must(accounts.RevokeConnection(t.Context(), nil, connection.ID))
	run(address, pinned, "HUB_REVOKED=1")
}

// gate starts the panel gate in front of the Hub at upstream and returns its
// address and the fingerprint of the certificate it publishes.
func gate(t *testing.T, w *famtest.World, upstream string) (address, fingerprint string) {
	t.Helper()
	handler, err := panelgate.New(upstream)
	w.Must(err)
	published := filepath.Join(t.TempDir(), "tls.crt")
	own, err := panelgate.Certificate(t.TempDir(), published, time.Now())
	w.Must(err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	w.Must(err)
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- panelgate.Serve(ctx, listener, own, handler) }()
	t.Cleanup(func() {
		stop()
		if err := <-served; err != nil {
			t.Error(err)
		}
	})
	fingerprint, err = tlsgen.Fingerprint(published)
	w.Must(err)
	return "https://" + listener.Addr().String(), fingerprint
}

// The entity classes of the integration, driven with stand-ins for Home
// Assistant (deploy/ha-integration/tests/stubs).
func TestIntegrationEntities(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	cmd := exec.CommandContext(t.Context(), python, "-B", "-m", "unittest", "discover", "-s", filepath.FromSlash("../../deploy/ha-integration/tests"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
