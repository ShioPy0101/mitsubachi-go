package audioanalysis

import (
	"encoding/json"
	"time"
)

// Exchange is what the Gateway reported about one provider request besides
// its body: it is only recorded, for a system administrator to trace the
// request. No decision of the worker reads it.
type Exchange struct {
	ProviderRequestID string     `json:"provider_request_id,omitempty"`
	SentAt            *time.Time `json:"sent_at,omitempty"`
	RespondedAt       *time.Time `json:"responded_at,omitempty"`
	ProviderStatus    int        `json:"provider_status,omitempty"`
	// ProviderState is the state the provider gave inside its answer.
	ProviderState string `json:"provider_state,omitempty"`
	// Validation says which check of the Gateway refused the answer.
	Validation json.RawMessage `json:"validation,omitempty"`
	// GatewayStatus and the tokens are the worker's to add.
	GatewayStatus int  `json:"gateway_status,omitempty"`
	InputTokens   *int `json:"input_tokens,omitempty"`
	OutputTokens  *int `json:"output_tokens,omitempty"`
}

// maximumValidation bounds the check names and paths a Gateway may report.
const maximumValidation = 8 << 10

// ReadExchange reads the Gateway's report, or nothing: a Gateway that does
// not send one, or sends one that cannot be read, must not fail the work.
func ReadExchange(raw json.RawMessage, gatewayStatus int) *Exchange {
	var exchange Exchange
	if len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &exchange) != nil {
		return nil
	}
	exchange.Validation = CleanValidation(exchange.Validation)
	exchange.GatewayStatus = gatewayStatus
	exchange.InputTokens, exchange.OutputTokens = nil, nil
	return &exchange
}

// CleanValidation keeps a validation report that is a small object.
func CleanValidation(raw json.RawMessage) json.RawMessage {
	var object map[string]any
	if len(raw) == 0 || len(raw) > maximumValidation || json.Unmarshal(raw, &object) != nil || len(object) == 0 {
		return nil
	}
	return raw
}
