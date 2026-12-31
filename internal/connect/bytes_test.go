package connect

// What a person confirms is what is sent: the hash is over the stored bytes,
// never over the form a page spells out.

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"familyhub/internal/gateway/gwapi"
)

type recordingGateway struct {
	Gateway
	sent [][]byte
}

func (g *recordingGateway) Call(ctx context.Context, r gwapi.CallRequest) (*gwapi.CallResponse, error) {
	g.sent = append(g.sent, append([]byte(nil), r.Arguments...))
	return g.Gateway.Call(ctx, r)
}

func TestConfirmedBytesAreTheSentOnes(t *testing.T) {
	w := newWorld(t)
	g := &recordingGateway{Gateway: w.gw}
	w.use(g)
	shop := newShop(t)
	server := w.server("shop", shop.URL, "none", "household")
	ids := w.approve(server, map[string]string{"order": ClassOrder})
	w.grant(ids["order"], "adam")

	const unseen = "\ufe01\u3164\u2028\u202e\U000E0041\u00a0"
	// Spaces go; everything inside the strings stays as the client wrote it.
	raw := `{ "item` + unseen + `": "milk` + unseen + `<&>", "escaped": "\u202e" }`
	want := `{"item` + unseen + `":"milk` + unseen + `<&>","escaped":"\u202e"}`
	answer, err := w.s.Call(ctx, w.ai("adam"), "shop__order", json.RawMessage(raw))
	w.must(err)
	adam := w.web("adam")
	c, err := w.s.Confirmation(ctx, adam, answer.Confirmation.ID)
	w.must(err)
	if c.Arguments != want || c.Hash != hashArguments([]byte(want)) || strings.Contains(c.Arguments, "[U+") {
		t.Fatalf("stored %q", c.Arguments)
	}
	_, err = w.s.Confirm(ctx, adam, c.ID, c.Hash, false)
	w.must(err)
	if len(g.sent) != 1 || string(g.sent[0]) != want {
		t.Fatalf("sent %q", g.sent)
	}
	calls := shop.seen()
	if len(calls) != 1 {
		t.Fatal(calls)
	}
	_, arrived, _ := strings.Cut(calls[0], " order ")
	var got, expected map[string]any
	w.must(json.Unmarshal([]byte(arrived), &got))
	w.must(json.Unmarshal([]byte(want), &expected))
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("the server got %q", arrived)
	}
	t.Logf("at the server: %q", arrived)
}
