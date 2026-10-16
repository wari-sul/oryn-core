package events_test

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/wari-sul/orhis-agent-v2-backend/internal/events"
)

var (
	tenant = uuid.MustParse("a0000000-0000-4000-8000-000000000001")
	acct   = uuid.MustParse("a0000000-0000-4000-8000-000000000c01")
	at     = time.Date(2026, 10, 16, 9, 30, 0, 123456789, time.FixedZone("BDT", 6*3600))
)

func TestRoundTripAllTypes(t *testing.T) {
	media := "img:1"
	msgID, verID, orderID := uuid.New(), uuid.New(), uuid.New()
	for _, tc := range []struct {
		typ     string
		acct    uuid.UUID
		key     string
		payload any
		decode  func(events.Event) (any, error)
	}{
		{events.TypeMessageIn, acct, events.MessageInKey("mock", acct, "m-1"),
			events.MessageIn{ConversationRef: "psid:42", Text: "lal shirt ase?", MediaRef: &media},
			func(e events.Event) (any, error) { return e.MessageIn() }},
		{events.TypeMessageOut, acct, events.MessageOutKey(msgID),
			events.MessageOut{ConversationRef: "psid:42", Text: "Ji ase!"},
			func(e events.Event) (any, error) { return e.MessageOut() }},
		{events.TypeStaffAction, uuid.Nil, events.StaffActionKey(verID),
			events.StaffAction{Action: events.ActionConfirm, VerificationID: verID, StaffRef: "staff:7"},
			func(e events.Event) (any, error) { return e.StaffAction() }},
		{events.TypeDeliveryUpdate, uuid.Nil, events.DeliveryUpdateKey(orderID, "shipped"),
			map[string]any{"order_id": orderID.String()}, // §7.1 leaves this payload open
			func(e events.Event) (any, error) {
				var m map[string]any
				err := json.Unmarshal(e.Payload, &m)
				return m, err
			}},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			ev, err := events.New(tc.typ, tenant, tc.acct, tc.key, at, tc.payload)
			if err != nil {
				t.Fatal(err)
			}
			b, err := events.Encode(ev)
			if err != nil {
				t.Fatal(err)
			}
			got, err := events.Decode(b)
			if err != nil {
				t.Fatal(err)
			}
			if got.EventID != ev.EventID || got.Type != tc.typ || got.TenantID != tenant || got.ChannelAccountID != tc.acct ||
				got.DedupeKey != tc.key || got.SchemaVersion != 1 || !got.ReceivedAt.Equal(at) {
				t.Fatalf("envelope changed in round trip: %+v → %+v", ev, got)
			}
			p, err := tc.decode(got)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(p, tc.payload) {
				t.Fatalf("payload %+v, want %+v", p, tc.payload)
			}
		})
	}
}

// The wire form is the frozen §7.1 shape: exactly these field names, UTC
// RFC3339 received_at, media_ref present as null when absent.
func TestWireFormat(t *testing.T) {
	ev, err := events.New(events.TypeMessageIn, tenant, acct, events.MessageInKey("mock", acct, "m-1"), at,
		events.MessageIn{ConversationRef: "psid:42", Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := events.Encode(ev)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		t.Fatal(err)
	}
	want := []string{"channel_account_id", "dedupe_key", "event_id", "payload", "received_at", "schema_version", "tenant_id", "type"}
	if got := slices.Sorted(maps.Keys(top)); !slices.Equal(got, want) {
		t.Fatalf("envelope fields %v, want %v", got, want)
	}
	var received string
	if err := json.Unmarshal(top["received_at"], &received); err != nil {
		t.Fatal(err)
	}
	if ts, err := time.Parse(time.RFC3339, received); err != nil || !strings.HasSuffix(received, "Z") || !ts.Equal(at) {
		t.Fatalf("received_at %q: want UTC RFC3339 of %s (%v)", received, at, err)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(top["payload"], &payload); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(payload)); !slices.Equal(got, []string{"conversation_ref", "media_ref", "text"}) {
		t.Fatalf("message.in payload fields %v", got)
	}
	if string(payload["media_ref"]) != "null" {
		t.Fatalf("media_ref = %s, want null", payload["media_ref"])
	}
}

func TestVersionGuard(t *testing.T) {
	good, err := events.New(events.TypeMessageIn, tenant, acct, events.MessageInKey("mock", acct, "m-1"), at, events.MessageIn{ConversationRef: "psid:1"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := events.Encode(good)
	for name, version := range map[string]string{"zero": "0", "next": "2", "missing": "", "null": "null", "string": `"1"`} {
		t.Run(name, func(t *testing.T) {
			var m map[string]json.RawMessage
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			if version == "" {
				delete(m, "schema_version")
			} else {
				m["schema_version"] = json.RawMessage(version)
			}
			raw, _ := json.Marshal(m)
			_, err := events.Decode(raw)
			if name == "string" { // not a number at all: a decode error, never accepted
				if err == nil {
					t.Fatal("accepted a string schema_version")
				}
				return
			}
			if !errors.Is(err, events.ErrUnsupportedVersion) {
				t.Fatalf("schema_version %s: err = %v, want ErrUnsupportedVersion", version, err)
			}
		})
	}
	// Writing is guarded too.
	bad := good
	bad.SchemaVersion = 2
	if _, err := events.Encode(bad); !errors.Is(err, events.ErrUnsupportedVersion) {
		t.Fatalf("Encode v2: %v", err)
	}
}

func TestRejectsMalformed(t *testing.T) {
	base := func() events.Event {
		ev, err := events.New(events.TypeMessageOut, tenant, acct, events.MessageOutKey(uuid.New()), at, events.MessageOut{ConversationRef: "psid:1", Text: "hi"})
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}
	for name, mutate := range map[string]func(*events.Event){
		"unknown type":            func(e *events.Event) { e.Type = "message.edit" },
		"no event_id":             func(e *events.Event) { e.EventID = uuid.Nil },
		"no tenant":               func(e *events.Event) { e.TenantID = uuid.Nil },
		"no dedupe_key":           func(e *events.Event) { e.DedupeKey = "" },
		"no received_at":          func(e *events.Event) { e.ReceivedAt = time.Time{} },
		"message without account": func(e *events.Event) { e.ChannelAccountID = uuid.Nil },
		"payload of another shape": func(e *events.Event) {
			e.Payload = json.RawMessage(`{"conversation_ref":"psid:1"}`) // message.out needs text
		},
		"payload not an object":   func(e *events.Event) { e.Payload = json.RawMessage(`"hi"`) },
		"key of another type":     func(e *events.Event) { e.DedupeKey = events.StaffActionKey(uuid.New()) },
		"key not a uuid":          func(e *events.Event) { e.DedupeKey = "out:x" },
		"message.in key unscoped": func(e *events.Event) { e.Type, e.DedupeKey = events.TypeMessageIn, "m-1" },
		"message.in key of another account": func(e *events.Event) {
			e.Type, e.DedupeKey = events.TypeMessageIn, events.MessageInKey("mock", uuid.New(), "m-1")
			e.Payload = json.RawMessage(`{"conversation_ref":"psid:1","text":"","media_ref":null}`)
		},
		"staff action unknown verb": func(e *events.Event) {
			e.Type, e.ChannelAccountID, e.DedupeKey = events.TypeStaffAction, uuid.Nil, events.StaffActionKey(uuid.New())
			e.Payload = json.RawMessage(`{"action":"approve","verification_id":"` + uuid.NewString() + `","staff_ref":"s"}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ev := base()
			mutate(&ev)
			if _, err := events.Encode(ev); err == nil {
				t.Fatal("Encode accepted it")
			}
			raw, _ := json.Marshal(ev) // bypass Encode's check: Decode must refuse it too
			if _, err := events.Decode(raw); err == nil {
				t.Fatal("Decode accepted it")
			}
		})
	}
	// Reading a payload as another type is refused.
	if _, err := base().MessageIn(); err == nil {
		t.Fatal("message.out read as message.in")
	}
}

func TestDedupeKeyFormats(t *testing.T) {
	id := uuid.MustParse("11111111-2222-4333-8444-555555555555")
	for _, tc := range []struct{ got, want string }{
		{events.MessageInKey("mock", acct, "m-1"), "mock:a0000000-0000-4000-8000-000000000c01:msg:m-1"},
		{events.MessageInKey("messenger", acct, "mid.$abc"), "messenger:a0000000-0000-4000-8000-000000000c01:msg:mid.$abc"},
		{events.MessageOutKey(id), "out:11111111-2222-4333-8444-555555555555"},
		{events.StaffActionKey(id), "staff:11111111-2222-4333-8444-555555555555"},
		{events.DeliveryUpdateKey(id, "shipped"), "delivery:11111111-2222-4333-8444-555555555555:shipped"},
	} {
		if tc.got != tc.want {
			t.Errorf("key %q, want %q", tc.got, tc.want)
		}
	}
	// Account-scoped: the same platform message id on two accounts never collides.
	other := uuid.New()
	if events.MessageInKey("mock", acct, "m-1") == events.MessageInKey("mock", other, "m-1") {
		t.Fatal("message.in keys collide across accounts")
	}
}
