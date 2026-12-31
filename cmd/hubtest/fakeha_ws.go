package main

// What the fake Home Assistant has "loaded": the configuration as of the last
// reload, reported through /api/states and the two WebSocket commands the
// applier confirms a deployment with.

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// load reads one domain from the target, as a reload does. The caller holds
// the lock. A file that cannot be parsed leaves nothing of that domain loaded.
func (f *fakeHA) load(domain string) {
	for entity := range f.loaded {
		if strings.HasPrefix(entity, domain+".") {
			delete(f.loaded, entity)
		}
	}
	raw, err := f.target.ReadFile(domain + "s.yaml")
	if err != nil {
		return
	}
	switch domain {
	case "automation":
		var list []map[string]any
		if yaml.Unmarshal(raw, &list) != nil {
			return
		}
		for _, c := range list {
			f.loaded["automation."+fmt.Sprint(c["id"])] = c
		}
	case "script":
		var scripts map[string]map[string]any
		if yaml.Unmarshal(raw, &scripts) != nil {
			return
		}
		for key, c := range scripts {
			f.loaded["script."+key] = c
		}
	}
}

func (f *fakeHA) states() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []map[string]any{}
	for entity, c := range f.loaded {
		attributes := map[string]any{}
		if id, ok := c["id"]; ok {
			attributes["id"] = fmt.Sprint(id)
		}
		out = append(out, map[string]any{"entity_id": entity, "state": "on", "attributes": attributes})
	}
	slices.SortFunc(out, func(a, b map[string]any) int {
		return strings.Compare(a["entity_id"].(string), b["entity_id"].(string))
	})
	return out
}

// socket serves /api/websocket: authentication, automation/config and
// script/config. Only unfragmented text frames, which is what the applier sends.
func (f *fakeHA) socket(w http.ResponseWriter, r *http.Request) {
	hijacker, ok := w.(http.Hijacker)
	key := r.Header.Get("Sec-WebSocket-Key")
	if !ok || key == "" {
		http.Error(w, "expected a WebSocket", http.StatusBadRequest)
		return
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n",
		base64.StdEncoding.EncodeToString(sum[:]))
	send := func(v any) bool {
		payload, err := json.Marshal(v)
		if err != nil {
			return false
		}
		head := []byte{0x81}
		if n := len(payload); n < 126 {
			head = append(head, byte(n))
		} else if n <= 0xffff {
			head = binary.BigEndian.AppendUint16(append(head, 126), uint16(n))
		} else {
			head = binary.BigEndian.AppendUint64(append(head, 127), uint64(n))
		}
		_, err = rw.Write(append(head, payload...))
		return errors.Join(err, rw.Flush()) == nil
	}
	if !send(map[string]any{"type": "auth_required"}) {
		return
	}
	for {
		var msg struct {
			Type   string `json:"type"`
			ID     int    `json:"id"`
			Entity string `json:"entity_id"`
		}
		if err := readFrame(rw.Reader, &msg); err != nil {
			return
		}
		var answer map[string]any
		switch msg.Type {
		case "auth":
			answer = map[string]any{"type": "auth_ok"}
		case "automation/config", "script/config":
			f.mu.Lock()
			config, found := f.loaded[msg.Entity]
			f.mu.Unlock()
			answer = map[string]any{"type": "result", "id": msg.ID, "success": found, "result": map[string]any{"config": config}}
			if !found {
				answer["error"] = map[string]any{"code": "not_found"}
			}
		default:
			f.unknown("WS " + msg.Type)
			answer = map[string]any{"type": "result", "id": msg.ID, "success": false, "error": map[string]any{"code": "unknown_command"}}
		}
		if !send(answer) {
			return
		}
	}
}

// readFrame reads one masked client frame holding a JSON message.
func readFrame(r *bufio.Reader, v any) error {
	var head [2]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return err
	}
	if head[0] != 0x81 || head[1]&0x80 == 0 {
		return errors.New("unexpected frame")
	}
	n := uint64(head[1] & 0x7f)
	if n >= 126 {
		ext := make([]byte, 2)
		if n == 127 {
			ext = make([]byte, 8)
		}
		if _, err := io.ReadFull(r, ext); err != nil {
			return err
		}
		n = 0
		for _, b := range ext {
			n = n<<8 | uint64(b)
		}
	}
	if n > 1<<20 {
		return errors.New("frame too large")
	}
	raw := make([]byte, 4+n)
	if _, err := io.ReadFull(r, raw); err != nil {
		return err
	}
	for i := range raw[4:] {
		raw[4+i] ^= raw[i%4]
	}
	return json.Unmarshal(raw[4:], v)
}
