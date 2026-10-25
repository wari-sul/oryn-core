package gateway

import (
	"context"
	"encoding/json"
	"net/url"
)

// MockChannel is the channel name of the mock adapter.
const MockChannel = "mock"

// MockAdapter is the mock channel: one message per request (MockWebhook), a
// per-account secret, no GET handshake. Its outbound is the JSON-lines sink,
// written by Outbound itself (a sink line carries event fields a Send
// cannot see), so Send is refused.
type MockAdapter struct{}

func (MockAdapter) Channel() string  { return MockChannel }
func (MockAdapter) Signing() Signing { return SigningPerAccount }

// Limits: the mock keeps the gateway-wide body cap and no database bound.
func (MockAdapter) Limits() Limits { return Limits{MaxBody: MaxBodyBytes} }

func (MockAdapter) VerifyWebhook(url.Values) (string, error) { return "", ErrNoHandshake }

// ParseWebhook reads the single message. The sender and message ids are checked
// by the route after the signature, as before; the account id is needed first
// to find the secret that verifies the body.
func (MockAdapter) ParseWebhook(body []byte) ([]InboundMessage, error) {
	var w MockWebhook
	if err := json.Unmarshal(body, &w); err != nil || w.AccountID == "" || len(w.AccountID) > MaxIDBytes {
		return nil, ErrBadWebhook
	}
	return []InboundMessage{{
		AccountExternalID: w.AccountID, SenderID: w.SenderID, MessageID: w.MessageID, Text: w.Text, MediaRef: w.MediaRef,
	}}, nil
}

func (MockAdapter) Send(context.Context, string, string, string) error {
	return &SendError{Permanent: true, Msg: "the mock channel is delivered to the sink by Outbound"}
}
