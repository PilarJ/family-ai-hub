package home

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"

	"familyhub/internal/ops"
)

// The only service of Home Assistant the Hub ever calls on its own: a
// notification to one phone. Nothing else can be named.
var phoneService = regexp.MustCompile(`^mobile_app_[a-z0-9_]{1,100}$`)

var errConflict = errors.New("adapter status 409")

const maxPush = 8 << 10

func pushServices(client *http.Client) func(http.ResponseWriter, *http.Request, string, string, []Entity) {
	return func(w http.ResponseWriter, r *http.Request, base, token string, _ []Entity) {
		res, err := haGet(r.Context(), client, base+"/api/services", token)
		if err != nil {
			slog.Warn("home assistant services not read", "err", failure(err))
			http.Error(w, "unavailable", http.StatusBadGateway)
			return
		}
		defer res.Body.Close()
		var list []struct {
			Domain   string                     `json:"domain"`
			Services map[string]json.RawMessage `json:"services"`
		}
		if err := json.NewDecoder(io.LimitReader(res.Body, 1<<25)).Decode(&list); err != nil {
			http.Error(w, "unavailable", http.StatusBadGateway)
			return
		}
		phones := []string{}
		for _, d := range list {
			if d.Domain != "notify" {
				continue
			}
			for name := range d.Services {
				if phoneService.MatchString(name) {
					phones = append(phones, name)
				}
			}
		}
		slices.Sort(phones)
		writeJSON(w, ops.Phones{Instance: instanceOf(base, token), Services: phones})
	}
}

// instanceOf tells connections apart without revealing the address or the token.
func instanceOf(base, token string) string {
	sum := sha256.Sum256([]byte("instance\x00" + base + "\x00" + token))
	return hex.EncodeToString(sum[:16])
}

func push(client *http.Client) func(http.ResponseWriter, *http.Request, string, string, []Entity) {
	return func(w http.ResponseWriter, r *http.Request, base, token string, _ []Entity) {
		var m ops.PushMessage
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPush)).Decode(&m); err != nil || !phoneService.MatchString(m.Service) {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if m.Instance != instanceOf(base, token) {
			http.Error(w, "other home", http.StatusConflict)
			return
		}
		actions := []map[string]any{}
		for _, a := range m.Actions {
			actions = append(actions, map[string]any{"action": a.ID, "title": a.Label})
		}
		data := map[string]any{"tag": m.Tag, "actions": actions}
		if m.URL != "" { // url is read by iOS, clickAction by Android
			data["url"], data["clickAction"] = m.URL, m.URL
		}
		raw, err := json.Marshal(map[string]any{"title": m.Title, "message": m.Body, "data": data})
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, base+"/api/services/notify/"+m.Service, bytes.NewReader(raw))
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err == nil {
			res.Body.Close()
			if res.StatusCode != http.StatusOK {
				err = errors.New("status " + strconv.Itoa(res.StatusCode)) // the words may repeat what was sent
			}
		}
		if err != nil {
			var u *url.Error
			if errors.As(err, &u) {
				err = u.Err // the address names the phone
			}
			slog.Warn("notification not sent", "err", failure(err)) // neither the phone nor the text
			http.Error(w, "unavailable", http.StatusBadGateway)
			return
		}
		writeJSON(w, map[string]bool{"sent": true})
	}
}

// PushServices lists the phones Home Assistant knows.
func (s *Service) PushServices(ctx context.Context) (ops.Phones, error) {
	var out ops.Phones
	err := s.call(ctx, http.MethodGet, "/v1/push", nil, &out)
	return out, err
}

// Push sends one notification.
func (s *Service) Push(ctx context.Context, m ops.PushMessage) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	var out map[string]bool
	err = s.call(ctx, http.MethodPost, "/v1/push", bytes.NewReader(raw), &out)
	if errors.Is(err, errConflict) {
		return ops.ErrOtherHome
	}
	return err
}
