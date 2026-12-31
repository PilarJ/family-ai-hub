package home

// The part of the fake Home Assistant that loads automations and scripts and
// answers the WebSocket commands automation/config and script/config, as Home
// Assistant does: with the configuration it has loaded, not with the files.

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// SetBroken makes a loaded automation or script unavailable, as Home Assistant
// does when its configuration is invalid; the configuration is still reported.
func (s *Sim) SetBroken(entityID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken == nil {
		s.broken = map[string]bool{}
	}
	s.broken[entityID] = true
}

type simLoaded struct {
	automations map[string]map[string]any // by id
	scripts     map[string]map[string]any // by object id
}

// SetConfigDir loads dir now and again on every reload of automations or scripts.
func (s *Sim) SetConfigDir(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configDir = dir
	s.load()
}

// SetIgnoreReload makes reload calls answer 200 without loading anything.
func (s *Sim) SetIgnoreReload(ignore bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ignoreReload = ignore
}

func (s *Sim) reload() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ignoreReload {
		s.load()
	}
}

// load reads the files the way the default configuration includes them.
func (s *Sim) load() {
	// A removed entity stays in the registry and shows as a restored state.
	if s.removed == nil {
		s.removed = map[string]string{}
	}
	for _, old := range s.loadedStates() {
		id, _ := old.Attributes["id"].(string)
		s.removed[old.EntityID] = id
	}
	defer func() {
		for _, st := range s.loadedStates() {
			delete(s.removed, st.EntityID)
		}
	}()
	s.loaded = simLoaded{automations: map[string]map[string]any{}, scripts: map[string]map[string]any{}}
	if s.configDir == "" {
		return
	}
	root := os.DirFS(s.configDir)
	read := func(name string, out any) {
		if raw, err := fs.ReadFile(root, name); err == nil {
			_ = yaml.Unmarshal(raw, out)
		}
	}
	automations := func(list []map[string]any) {
		for _, a := range list {
			if id, ok := a["id"].(string); ok {
				s.loaded.automations[id] = a
			}
		}
	}
	scripts := func(m map[string]map[string]any) {
		for k, v := range m {
			s.loaded.scripts[k] = v
		}
	}
	var list []map[string]any
	read("automations.yaml", &list)
	automations(list)
	var own map[string]map[string]any
	read("scripts.yaml", &own)
	scripts(own)
	packages, _ := fs.Glob(root, "packages/*.yaml")
	for _, name := range packages {
		var pkg map[string]yaml.Node
		read(name, &pkg)
		for key, node := range pkg {
			switch domain, _, _ := strings.Cut(key, " "); domain {
			case "automation":
				var l []map[string]any
				if node.Decode(&l) == nil {
					automations(l)
				}
			case "script":
				var m map[string]map[string]any
				if node.Decode(&m) == nil {
					scripts(m)
				}
			}
		}
	}
}

// loadedStates lists the loaded automations and scripts as entity states.
func (s *Sim) loadedStates() []haState {
	now := time.Now().UTC()
	var out []haState
	for id := range s.loaded.automations {
		out = append(out, haState{EntityID: "automation.sim_" + id, State: "on",
			Attributes: map[string]any{"id": id}, LastUpdated: now, LastReported: now})
	}
	for key := range s.loaded.scripts {
		out = append(out, haState{EntityID: "script." + key, State: "off",
			Attributes: map[string]any{}, LastUpdated: now, LastReported: now})
	}
	for i := range out {
		if s.broken[out[i].EntityID] {
			out[i].State = "unavailable"
		}
	}
	return out
}

func (s *Sim) loadedConfig(kind, entityID string) (map[string]any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cfg map[string]any
	var ok bool
	switch kind {
	case "automation/config":
		id, found := strings.CutPrefix(entityID, "automation.sim_")
		cfg, ok = s.loaded.automations[id]
		ok = ok && found
	case "script/config":
		key, found := strings.CutPrefix(entityID, "script.")
		cfg, ok = s.loaded.scripts[key]
		ok = ok && found
	}
	return cfg, ok
}

// websocket speaks just enough RFC 6455 for one authenticated client.
func (s *Sim) websocket(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Sec-WebSocket-Key")
	hijacker, ok := w.(http.Hijacker)
	if key == "" || !ok || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "websocket expected", http.StatusBadRequest)
		return
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	_, _ = io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+
		base64.StdEncoding.EncodeToString(sum[:])+"\r\n\r\n")
	if rw.Flush() != nil {
		return
	}
	send := func(v any) bool { return writeFrame(conn, v) == nil }
	if !send(map[string]any{"type": "auth_required", "ha_version": "sim"}) {
		return
	}
	authed := false
	for {
		var msg struct {
			ID       int    `json:"id"`
			Type     string `json:"type"`
			Token    string `json:"access_token"`
			EntityID string `json:"entity_id"`
		}
		if readFrame(rw.Reader, &msg) != nil {
			return
		}
		switch {
		case !authed && msg.Type == "auth" && msg.Token == s.token:
			authed = true
			send(map[string]any{"type": "auth_ok"})
		case !authed:
			send(map[string]any{"type": "auth_invalid"})
			return
		default:
			if cfg, ok := s.loadedConfig(msg.Type, msg.EntityID); ok {
				send(map[string]any{"id": msg.ID, "type": "result", "success": true, "result": map[string]any{"config": cfg}})
			} else {
				send(map[string]any{"id": msg.ID, "type": "result", "success": false, "error": map[string]any{"code": "not_found"}})
			}
		}
	}
}

// writeFrame sends one unmasked text frame (server to client).
func writeFrame(conn net.Conn, v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	head := []byte{0x81}
	switch n := len(payload); {
	case n < 126:
		head = append(head, byte(n))
	case n <= 0xffff:
		head = binary.BigEndian.AppendUint16(append(head, 126), uint16(n))
	default:
		head = binary.BigEndian.AppendUint64(append(head, 127), uint64(n))
	}
	_, err = conn.Write(append(head, payload...))
	return err
}

// readFrame reads one masked, unfragmented text frame from the client.
func readFrame(r *bufio.Reader, v any) error {
	var head [2]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return err
	}
	if head[0] != 0x81 || head[1]&0x80 == 0 {
		return errors.New("unexpected frame " + strconv.Itoa(int(head[0])))
	}
	n := uint64(head[1] & 0x7f)
	if n >= 126 {
		ext := make([]byte, map[uint64]int{126: 2, 127: 8}[n])
		if _, err := io.ReadFull(r, ext); err != nil {
			return err
		}
		n = 0
		for _, b := range ext {
			n = n<<8 | uint64(b)
		}
	}
	if n > 1<<16 {
		return errors.New("frame too large")
	}
	data := make([]byte, 4+n)
	if _, err := io.ReadFull(r, data); err != nil {
		return err
	}
	payload := data[4:]
	for i := range payload {
		payload[i] ^= data[i%4]
	}
	return json.Unmarshal(slices.Clip(payload), v)
}
