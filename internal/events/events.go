package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// SchemaVersion is the one event schema version this build reads and writes.
const SchemaVersion = 1

// Event types (§7.1). They double as the queue's job kinds.
const (
	TypeMessageIn      = "message.in"
	TypeMessageOut     = "message.out"
	TypeStaffAction    = "staff.action"
	TypeDeliveryUpdate = "delivery.update"
)

// ErrUnsupportedVersion is returned for an event whose schema_version is not
// SchemaVersion: a reader never guesses at a format it does not know.
var ErrUnsupportedVersion = errors.New("events: unsupported schema_version")

// Event is the §7.1 internal event envelope (v1, frozen). Payload holds the
// type's payload as raw JSON; the typed accessors decode it.
type Event struct {
	EventID          uuid.UUID       `json:"event_id"`
	SchemaVersion    int             `json:"schema_version"`
	Type             string          `json:"type"`
	TenantID         uuid.UUID       `json:"tenant_id"`
	ChannelAccountID uuid.UUID       `json:"channel_account_id"`
	DedupeKey        string          `json:"dedupe_key"`
	ReceivedAt       time.Time       `json:"received_at"`
	Payload          json.RawMessage `json:"payload"`
}

// MessageIn is the message.in payload.
type MessageIn struct {
	ConversationRef string  `json:"conversation_ref"` // "psid:<id>"
	Text            string  `json:"text"`
	MediaRef        *string `json:"media_ref"`
}

// MessageOut is the message.out payload (the gateway's send task).
type MessageOut struct {
	ConversationRef string `json:"conversation_ref"`
	Text            string `json:"text"`
}

// Staff actions on a payment verification.
const (
	ActionConfirm = "confirm"
	ActionReject  = "reject"
)

// StaffAction is the staff.action payload.
type StaffAction struct {
	Action         string    `json:"action"` // ActionConfirm or ActionReject
	VerificationID uuid.UUID `json:"verification_id"`
	StaffRef       string    `json:"staff_ref"`
}

// New builds a v1 event of type typ with payload p, a fresh event id and
// received_at = at (UTC).
func New(typ string, tenant, channelAccount uuid.UUID, dedupeKey string, at time.Time, p any) (Event, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return Event{}, fmt.Errorf("events: encode %s payload: %w", typ, err)
	}
	ev := Event{
		EventID:          uuid.New(),
		SchemaVersion:    SchemaVersion,
		Type:             typ,
		TenantID:         tenant,
		ChannelAccountID: channelAccount,
		DedupeKey:        dedupeKey,
		ReceivedAt:       at.UTC(),
		Payload:          raw,
	}
	if err := ev.validate(); err != nil {
		return Event{}, err
	}
	return ev, nil
}

// Encode returns the event's wire form after checking it.
func Encode(ev Event) ([]byte, error) {
	if err := ev.validate(); err != nil {
		return nil, err
	}
	return json.Marshal(ev)
}

// Decode parses and checks an event: the version first (ErrUnsupportedVersion),
// then the type and the envelope fields every event carries.
func Decode(b []byte) (Event, error) {
	var v struct {
		SchemaVersion *int `json:"schema_version"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return Event{}, fmt.Errorf("events: decode: %w", err)
	}
	if v.SchemaVersion == nil || *v.SchemaVersion != SchemaVersion {
		got := "missing"
		if v.SchemaVersion != nil {
			got = fmt.Sprint(*v.SchemaVersion)
		}
		return Event{}, fmt.Errorf("%w: %s", ErrUnsupportedVersion, got)
	}
	var ev Event
	if err := json.Unmarshal(b, &ev); err != nil {
		return Event{}, fmt.Errorf("events: decode: %w", err)
	}
	if err := ev.validate(); err != nil {
		return Event{}, err
	}
	return ev, nil
}

// validate checks the envelope: version, a known type, the ids and the dedupe
// key every event carries (message events also name their channel account),
// and a payload of the type's shape.
func (ev Event) validate() error {
	if ev.SchemaVersion != SchemaVersion {
		return fmt.Errorf("%w: %d", ErrUnsupportedVersion, ev.SchemaVersion)
	}
	switch ev.Type {
	case TypeMessageIn, TypeMessageOut:
		if ev.ChannelAccountID == uuid.Nil {
			return fmt.Errorf("events: %s without channel_account_id", ev.Type)
		}
	case TypeStaffAction, TypeDeliveryUpdate:
	default:
		return fmt.Errorf("events: unknown type %q", ev.Type)
	}
	switch {
	case ev.EventID == uuid.Nil:
		return errors.New("events: missing event_id")
	case ev.TenantID == uuid.Nil:
		return errors.New("events: missing tenant_id")
	case ev.DedupeKey == "":
		return errors.New("events: missing dedupe_key")
	case ev.ReceivedAt.IsZero():
		return errors.New("events: missing received_at")
	}
	if !validKey(ev.Type, ev.ChannelAccountID, ev.DedupeKey) {
		return fmt.Errorf("events: %s dedupe_key %q is not in its §7.1 format", ev.Type, ev.DedupeKey)
	}
	var err error
	switch ev.Type {
	case TypeMessageIn:
		_, err = ev.MessageIn()
	case TypeMessageOut:
		_, err = ev.MessageOut()
	case TypeStaffAction:
		_, err = ev.StaffAction()
	case TypeDeliveryUpdate:
		// §7.1 does not define this payload yet: only an object is required
		// until it is specified (no typed accessor until then).
		var obj map[string]json.RawMessage
		if json.Unmarshal(ev.Payload, &obj) != nil || obj == nil {
			err = errors.New("events: delivery.update payload is not an object")
		}
	}
	return err
}

// validKey checks a dedupe key against its type's §7.1 format, so a producer
// cannot drop the account scope (A3-8) or mix up types.
func validKey(typ string, channelAccount uuid.UUID, key string) bool {
	switch typ {
	case TypeMessageIn:
		channel, rest, ok := strings.Cut(key, ":")
		id, ok2 := strings.CutPrefix(rest, channelAccount.String()+":msg:")
		return ok && ok2 && validName(channel) && id != ""
	case TypeMessageOut:
		return uuidSuffix(key, "out:")
	case TypeStaffAction:
		return uuidSuffix(key, "staff:")
	case TypeDeliveryUpdate:
		rest, ok := strings.CutPrefix(key, "delivery:")
		order, state, ok2 := strings.Cut(rest, ":")
		return ok && ok2 && canonicalUUID(order) && fulfillmentStates[state]
	}
	return false
}

func uuidSuffix(key, prefix string) bool {
	rest, ok := strings.CutPrefix(key, prefix)
	return ok && canonicalUUID(rest)
}

// canonicalUUID accepts only the lowercase hyphenated form the key builders
// write, so one identity has exactly one key string (uuid.Parse alone also
// takes upper case, braces and other spellings, which would defeat dedupe).
func canonicalUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u.String() == s
}

// FulfillmentStates are orders.fulfillment_state's CHECK values (0001,
// CONCEPT §4.3), in DDL order: a delivery.update key names one of them, in
// that spelling. This is the one list — store tests iterate it against the
// CHECK itself, so a state added in DDL and here cannot drift apart. Treat
// as read-only.
var FulfillmentStates = []string{
	"processing", "approved", "packaging", "shipped",
	"delivered", "cancelled", "returned", "failed",
}

var fulfillmentStates = func() map[string]bool {
	m := make(map[string]bool, len(FulfillmentStates))
	for _, s := range FulfillmentStates {
		m[s] = true
	}
	return m
}()

// validName: a channel name in its one spelling — a lowercase letter, then
// lowercase letters, digits and '_' ("mock", "messenger", "whatsapp_cloud").
func validName(c string) bool {
	if c == "" || c[0] < 'a' || c[0] > 'z' {
		return false
	}
	for _, r := range c {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

// MessageIn decodes a message.in payload.
func (ev Event) MessageIn() (MessageIn, error) {
	var p MessageIn
	if err := ev.payload(TypeMessageIn, &p); err != nil {
		return p, err
	}
	if p.ConversationRef == "" {
		return p, errors.New("events: message.in without conversation_ref")
	}
	return p, nil
}

// MessageOut decodes a message.out payload.
func (ev Event) MessageOut() (MessageOut, error) {
	var p MessageOut
	if err := ev.payload(TypeMessageOut, &p); err != nil {
		return p, err
	}
	if p.ConversationRef == "" || p.Text == "" {
		return p, errors.New("events: message.out without conversation_ref or text")
	}
	return p, nil
}

// StaffAction decodes a staff.action payload.
func (ev Event) StaffAction() (StaffAction, error) {
	var p StaffAction
	if err := ev.payload(TypeStaffAction, &p); err != nil {
		return p, err
	}
	if p.Action != ActionConfirm && p.Action != ActionReject {
		return p, fmt.Errorf("events: staff.action with unknown action %q", p.Action)
	}
	if p.VerificationID == uuid.Nil {
		return p, errors.New("events: staff.action without verification_id")
	}
	return p, nil
}

func (ev Event) payload(typ string, p any) error {
	if ev.Type != typ {
		return fmt.Errorf("events: %s event read as %s", ev.Type, typ)
	}
	if err := json.Unmarshal(ev.Payload, p); err != nil {
		return fmt.Errorf("events: decode %s payload: %w", typ, err)
	}
	return nil
}

// Dedupe keys (§7.1, A3-8): channel- and account-scoped for inbound messages,
// since platform message ids are unique only within an account.

// MessageInKey is "<channel>:<channel_account_id>:msg:<channel_msg_id>".
func MessageInKey(channel string, channelAccount uuid.UUID, channelMsgID string) string {
	return fmt.Sprintf("%s:%s:msg:%s", channel, channelAccount, channelMsgID)
}

// MessageOutKey is "out:<message_id>" (the outbound messages row).
func MessageOutKey(messageID uuid.UUID) string { return "out:" + messageID.String() }

// StaffActionKey is "staff:<verification_id>": the first tap wins.
func StaffActionKey(verificationID uuid.UUID) string { return "staff:" + verificationID.String() }

// DeliveryUpdateKey is "delivery:<order_id>:<fulfillment_state>".
func DeliveryUpdateKey(orderID uuid.UUID, fulfillmentState string) string {
	return fmt.Sprintf("delivery:%s:%s", orderID, fulfillmentState)
}
