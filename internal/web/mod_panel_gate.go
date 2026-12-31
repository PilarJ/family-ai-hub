package web

// The panel gate: the small service through which Home Assistant in the home
// network reaches the Hub. The web records the choice; the helper on the host
// starts and stops the container and reports back.

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/settings"
	"familyhub/internal/tlsgen"
)

type gateView struct {
	hostState
	Able, On bool
	// Up and Down: what a current report says of the gate. Neither: unknown.
	Up, Down bool
	// Chosen: switched at some time, so off may still have its port open.
	Chosen      bool
	Address     string // https://…:port for Home Assistant
	Fingerprint string
	Problem     string
}

func (u *UI) gateState(ctx context.Context) gateView {
	if !u.settingsEnabled() {
		return gateView{}
	}
	v := gateView{Able: true, hostState: u.hostState(ctx), On: u.cfg.Settings.PanelOn()}
	v.Chosen = u.cfg.Settings.PanelChosen()
	if p := v.Status.Panel; p != nil && v.Running {
		// While something waits or runs, the report is older than the choice.
		if !v.Busy {
			v.Up, v.Down, v.Problem = p.Running, !p.Running, p.Problem
		}
		if p.Address != "" && p.Port != 0 {
			v.Address = "https://" + net.JoinHostPort(p.Address, strconv.Itoa(p.Port))
		}
	}
	if v.On && u.cfg.PanelCertFile != "" {
		// Not there until the gate has started once.
		fp, err := tlsgen.Fingerprint(u.cfg.PanelCertFile)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.WarnContext(ctx, "panel certificate fingerprint", "err", err)
		}
		v.Fingerprint = fp
	}
	return v
}

var noGateHelper = i18n.T("Pomocník na počítači s Hubem neběží. Zapněte ho příkazem ./hub update-agent enable, nebo bránu zapněte přímo tam: ./hub panel on. Nic se neuložilo.")

// panelGate switches the gate. Off is saved at once: the Hub refuses what comes
// through the gate from then on, and the helper removes the container.
func (u *UI) panelGate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.settingsEnabled() {
		u.fail(w, r, id, domain.ErrNotFound)
		return
	}
	state := r.PostFormValue("state")
	if state != "on" && state != "off" {
		u.fail(w, r, id, domain.ErrInvalid)
		return
	}
	if !u.stepUp(w, r, id, panelPath) {
		return
	}
	on := state == "on"
	host := u.hostState(r.Context())
	// A waiting request is never replaced: it may be an update.
	away := !host.Running || host.Busy
	if on && away {
		why := noGateHelper
		if host.Running {
			why = alreadyBusy + i18n.T(" Nic se neuložilo.")
		}
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(why))
		return
	}
	if err := u.cfg.Settings.SavePanel(on); err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.audited(r, id, "panel.gate", state)
	if !away {
		if _, err := u.cfg.Settings.SaveRequest(settings.ActionPanel, "", time.Now()); err != nil {
			u.fail(w, r, id, err)
			return
		}
	}
	redirect(w, r, panelPath+"?msg=saved")
}
