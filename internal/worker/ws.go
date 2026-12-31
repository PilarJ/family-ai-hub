package worker

// A minimal WebSocket client (RFC 6455) for the two Home Assistant commands that
// report the loaded configuration. net/http performs the upgrade.

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"familyhub/internal/i18n"
)

const maxWSMessage = 8 << 20

type haSocket struct {
	conn io.ReadWriteCloser
	stop func() bool
	id   int
}

func dialHA(ctx context.Context, apiURL, token string) (*haSocket, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+"/api/websocket", nil)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", base64Std(nonce))
	transport := directTransport()
	transport.ForceAttemptHTTP2 = false // HTTP/2 cannot upgrade
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	res, err := transport.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("Home Assistant WebSocket nedostupný: %w"), err)
	}
	conn, ok := res.Body.(io.ReadWriteCloser)
	if res.StatusCode != http.StatusSwitchingProtocols || !ok {
		res.Body.Close()
		return nil, fmt.Errorf(i18n.T("Home Assistant WebSocket: stav %d"), res.StatusCode)
	}
	s := &haSocket{conn: conn, stop: context.AfterFunc(ctx, func() { conn.Close() })}
	if err := s.authenticate(token); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

func (s *haSocket) close() {
	s.stop()
	s.conn.Close()
}

type haMessage struct {
	ID      int    `json:"id"`
	Type    string `json:"type"`
	Success bool   `json:"success"`
	Result  struct {
		Config map[string]any `json:"config"`
	} `json:"result"`
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}

func (s *haSocket) authenticate(token string) error {
	var m haMessage
	if err := s.receive(&m); err != nil || m.Type != "auth_required" {
		return errors.New(i18n.T("Home Assistant WebSocket: neočekávaný začátek spojení"))
	}
	if err := s.send(map[string]any{"type": "auth", "access_token": token}); err != nil {
		return err
	}
	if err := s.receive(&m); err != nil || m.Type != "auth_ok" {
		return errors.New(i18n.T("Home Assistant WebSocket: přihlášení se nezdařilo"))
	}
	return nil
}

// loadedConfig asks for the configuration an entity runs with. found is false
// when no such entity is loaded.
func (s *haSocket) loadedConfig(command, entity string) (config map[string]any, found bool, err error) {
	s.id++
	if err := s.send(map[string]any{"id": s.id, "type": command, "entity_id": entity}); err != nil {
		return nil, false, err
	}
	var m haMessage
	for {
		if err := s.receive(&m); err != nil {
			return nil, false, err
		}
		if m.Type == "result" && m.ID == s.id {
			break
		}
	}
	switch {
	case m.Success:
		return m.Result.Config, true, nil
	case m.Error.Code == "not_found":
		return nil, false, nil
	}
	return nil, false, fmt.Errorf(i18n.T("Home Assistant odmítl příkaz %s (%q)"), command, truncate(m.Error.Code, 40))
}

func (s *haSocket) send(v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.frame(0x1, payload)
}

// frame writes one final, masked frame, as a client must.
func (s *haSocket) frame(opcode byte, payload []byte) error {
	head := []byte{0x80 | opcode}
	switch n := len(payload); {
	case n < 126:
		head = append(head, 0x80|byte(n))
	case n <= 0xffff:
		head = binary.BigEndian.AppendUint16(append(head, 0x80|126), uint16(n))
	default:
		head = binary.BigEndian.AppendUint64(append(head, 0x80|127), uint64(n))
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	head = append(head, mask[:]...)
	for i, b := range payload {
		head = append(head, b^mask[i%4])
	}
	_, err := s.conn.Write(head)
	return err
}

// receive reads one message, joining fragments and answering pings.
func (s *haSocket) receive(v any) error {
	var message []byte
	for {
		var head [2]byte
		if _, err := io.ReadFull(s.conn, head[:]); err != nil {
			return errors.New(i18n.T("Home Assistant WebSocket: spojení skončilo"))
		}
		if head[1]&0x80 != 0 {
			return errors.New(i18n.T("Home Assistant WebSocket: neplatný rámec"))
		}
		n := uint64(head[1] & 0x7f)
		if n >= 126 {
			ext := make([]byte, 2)
			if n == 127 {
				ext = make([]byte, 8)
			}
			if _, err := io.ReadFull(s.conn, ext); err != nil {
				return errors.New(i18n.T("Home Assistant WebSocket: spojení skončilo"))
			}
			n = 0
			for _, b := range ext {
				n = n<<8 | uint64(b)
			}
		}
		if n > maxWSMessage || uint64(len(message))+n > maxWSMessage {
			return errors.New(i18n.T("Home Assistant WebSocket: zpráva je příliš velká"))
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(s.conn, payload); err != nil {
			return errors.New(i18n.T("Home Assistant WebSocket: spojení skončilo"))
		}
		switch opcode := head[0] & 0x0f; opcode {
		case 0x0, 0x1:
			if message = append(message, payload...); head[0]&0x80 == 0 {
				continue
			}
			if err := json.Unmarshal(message, v); err != nil {
				return errors.New(i18n.T("Home Assistant WebSocket: nečitelná zpráva"))
			}
			return nil
		case 0x9:
			if err := s.frame(0xA, payload); err != nil {
				return err
			}
		case 0xA:
		default:
			return errors.New(i18n.T("Home Assistant WebSocket: spojení uzavřeno"))
		}
	}
}
