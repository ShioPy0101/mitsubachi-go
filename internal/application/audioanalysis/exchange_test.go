package audioanalysis

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReadExchangeNeverFailsTheWork(t *testing.T) {
	for name, raw := range map[string]string{
		"older gateway": "", "null": "null", "not an object": `"text"`, "unreadable time": `{"sent_at":"yesterday"}`,
	} {
		if got := ReadExchange(json.RawMessage(raw), 200); got != nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
	got := ReadExchange(json.RawMessage(`{"sent_at":"2026-12-28T00:00:00.000Z","provider_status":200,"provider_state":"incomplete",
		"validation":{"stage":"schema"},"gateway_status":999,"input_tokens":7}`), 422)
	if got == nil || got.ProviderState != "incomplete" || got.GatewayStatus != 422 || got.InputTokens != nil || string(got.Validation) != `{"stage":"schema"}` {
		t.Fatalf("exchange: %+v", got)
	}
}

func TestCleanValidationKeepsOnlySmallObjects(t *testing.T) {
	large := `{"detail":"` + strings.Repeat("a", maximumValidation) + `"}`
	for _, raw := range []string{"", "null", "{}", "[1]", `"text"`, large} {
		if got := CleanValidation(json.RawMessage(raw)); got != nil {
			t.Errorf("kept %.20s", raw)
		}
	}
}
