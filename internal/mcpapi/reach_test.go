package mcpapi

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"familyhub/internal/connect"
	"familyhub/internal/invisible"
)

// The answer to an order says truthfully who can open the address, and carries
// nothing of the other server.
func TestConfirmationAnswer(t *testing.T) {
	const unseen = "\ufe01\u3164\u2028\u202e\U000E0041"
	for url, local := range map[string]bool{"http://127.0.0.1:8470/c": true, "https://hub.lan:8470/c": false} {
		out := foreignResult(&connect.Answer{Server: "Obchod" + unseen,
			Confirmation: &connect.Waiting{ID: "c1", URL: url, Expires: time.Now()}})
		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		if strings.ContainsFunc(string(raw), invisible.Rune) || strings.Contains(string(raw), "Obchod") {
			t.Errorf("foreign text in the answer: %q", raw)
		}
		onlyHere := strings.Contains(string(raw), "jen na počítači, kde Hub běží")
		if onlyHere != local || strings.Contains(string(raw), "v domácí síti (z internetu") == local ||
			local && !strings.Contains(string(raw), "Zpřístupnění v domácí síti") {
			t.Errorf("%s: %s", url, raw)
		}
	}
}
