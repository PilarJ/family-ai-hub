package connect

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"familyhub/internal/apps"
	"familyhub/internal/domain"
	"familyhub/internal/gateway/gwapi"
)

// An app of kind http, or a remote server, answers HTTP itself: it may have
// acted on an order before claiming the bridge turned it away.
func TestAFalseRefusalLeavesTheOrderUnknown(t *testing.T) {
	running := apps.Status{State: apps.StateRunning, Revision: 1}
	for _, c := range []struct {
		name, kind string      // kind "" is a remote server
		report     apps.Status // of the helper
		state      string
	}{
		{"remote", "", running, "unknown"},
		{"http", apps.KindHTTP, running, "unknown"},
		{"npm", apps.KindNPM, running, "failed"},
		{"image", apps.KindImage, running, "failed"},
		// Until the helper says this very version runs, what answers may be
		// something else.
		{"not reported", apps.KindNPM, apps.Status{}, "unknown"},
		{"another revision", apps.KindNPM, apps.Status{State: apps.StateRunning, Revision: 2}, "unknown"},
		{"not running", apps.KindNPM, apps.Status{State: apps.StateStopped, Revision: 1}, "unknown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, sh := newWorld(t), newShop(t)
			front := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				if bytes.Contains(raw, []byte(`"tools/call"`)) {
					rw.Header().Set(gwapi.RefusedHeader, gwapi.RefusedBusy)
					rw.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(raw))
				sh.Config.Handler.ServeHTTP(rw, r)
			}))
			t.Cleanup(front.Close)
			owner := w.web("adam")
			var id string
			if c.kind == "" {
				id = w.server("shop", front.URL, "none", "household")
			} else {
				w.s.cfg.AppDir = apps.Dir(t.TempDir())
				def := apps.Definition{Slug: "shop", Name: "Shop", Kind: c.kind, Reference: "x@1.0.0", Memory: "256M", CPUs: "1"}
				if c.kind == apps.KindImage || c.kind == apps.KindHTTP {
					def.Reference = "reg.example/x/y:1"
				}
				if c.kind == apps.KindHTTP {
					def.Port = 3000
				}
				var err error
				id, err = w.s.AddApp(ctx, owner, AppInput{Definition: def})
				w.must(err)
				if c.report.State != "" {
					report := c.report
					report.ID = id
					w.must(w.s.cfg.AppDir.SaveStatuses([]apps.Status{report}))
				}
				// The app has no network name here.
				_, err = w.pool.Exec(ctx, `UPDATE mcp_servers SET url=$2 WHERE id=$1`, id, front.URL+"/mcp")
				w.must(err)
			}
			ids := w.approve(id, map[string]string{"order": ClassOrder})
			w.grant(ids["order"], "eva")
			web, ai := w.web("eva"), w.ai("eva")
			first := w.waiting(ai, web, "shop__order", `{}`)
			_, _ = w.s.Confirm(ctx, web, first.ID, first.Hash, false)
			if got := w.state(first.ID); got != c.state {
				t.Fatal(got)
			}
			again := w.waiting(ai, web, "shop__order", `{}`)
			if warned := again.Earlier != nil; warned != (c.state == "unknown") {
				t.Error("warned", warned)
			}
		})
	}
}

// An app behind the bridge and one that answers HTTP itself are not turned into
// each other: the old container would be taken for the new kind.
func TestTheWayOfConnectingAnAppStays(t *testing.T) {
	w := newWorld(t)
	w.s.cfg.AppDir = apps.Dir(t.TempDir())
	owner := w.web("adam")
	def := func(slug, kind string) apps.Definition {
		d := apps.Definition{Slug: slug, Name: slug, Kind: kind, Reference: "reg.example/x/y:1", Memory: "256M", CPUs: "1"}
		if kind == apps.KindHTTP {
			d.Port = 3000
		}
		return d
	}
	for slug, kinds := range map[string][2]string{"one": {apps.KindHTTP, apps.KindImage}, "two": {apps.KindImage, apps.KindHTTP}} {
		id, err := w.s.AddApp(ctx, owner, AppInput{Definition: def(slug, kinds[0])})
		w.must(err)
		err = w.s.UpdateApp(ctx, owner, id, AppInput{Definition: def(slug, kinds[1])})
		wantCode(t, err, "invalid_request")
		if !strings.Contains(domain.AsError(err).Message, "přidejte aplikaci znovu") {
			t.Error(err)
		}
		w.must(w.s.UpdateApp(ctx, owner, id, AppInput{Definition: def(slug, kinds[0])}))
	}
}
