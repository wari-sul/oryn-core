package orchestrator

import (
	"fmt"
)

// Conversation states are the FROZEN §7.3 names (BUILD-PLAN §4 rule 1): the 10
// main-path states plus the 5 branch ones, spelled exactly as the schema CHECK
// (0001) and every audit record spell them — never alter, abbreviate or add.
type State string

const (
	StateNew                  State = "new"
	StateGreeting             State = "greeting"
	StateProductLookup        State = "product_lookup"
	StateVariantSelect        State = "variant_select"
	StateAvailability         State = "availability"
	StateCheckoutCollect      State = "checkout_collect"
	StateOrderCommitted       State = "order_committed"
	StatePaymentRoute         State = "payment_route"
	StateAwaitingVerification State = "awaiting_verification" // §7.3 spelling
	StateConfirmed            State = "confirmed"

	StateSoldOut       State = "sold_out"
	StateWaitlistOffer State = "waitlist_offer"
	StateClosedSoldout State = "closed_soldout"

	StateEscalated     State = "escalated"
	StateClosedTimeout State = "closed_timeout"
)

// TerminalStates is the §7.3 terminal set (for flow reporting and for deciding
// when a conversation is over — Flow B opens a new one after these, T9).
func TerminalStates() map[State]bool {
	return map[State]bool{
		StateConfirmed:     true,
		StateClosedSoldout: true,
		StateEscalated:     true,
		StateClosedTimeout: true,
	}
}

// Event is a state-machine trigger (an enum): tool results, classified intents,
// staff actions and timers surface as one of these. The LLM never moves states;
// it only proposes what T7 maps to these events.
type Event string

const (
	EventGreeted            Event = "greeted"
	EventProductFound             = "product_found"
	EventVariantSelected    Event = "variant_selected"
	EventInStock                  = "in_stock"
	EventOutOfStock               = "out_of_stock"
	EventCheckoutCollected  Event = "checkout_collected"
	EventOrderCommitted           = "order_committed"
	EventPaymentRouteNone         = "payment_route_none"   // plain COD → confirmed
	EventPaymentRoutePrepay       = "payment_route_prepay" // prepay (or COD with prepaid charge) → awaiting_verification
	EventPaymentConfirmed         = "payment_confirmed"
	EventPaymentRejected          = "payment_rejected" // T10: staff reject / expiry → closed_timeout (stock released by the caller)
	EventEscalate                 = "escalate"
	EventTimeout                  = "timeout" // TTL timer (§7.3 closed_timeout; the waitlist offer too)
	EventWaitlistJoined           = "waitlist_joined"
)

// Transition is one row of the table: the state the conversation moves to.
type Transition struct {
	To State
}

// transitions states, for each state, the state its events lead to. Every
// §7.3 state appears as a key; unlisted (state, event) pairs are illegal and
// Apply refuses them.
var transitions = map[State]map[Event]State{
	// Main path: new → greeting → product_lookup → variant_select →
	// availability → checkout_collect → order_committed → payment_route →
	// awaiting_verification → confirmed.
	StateNew:           {EventGreeted: StateGreeting},
	StateGreeting:      {EventProductFound: StateProductLookup},
	StateProductLookup: {EventVariantSelected: StateVariantSelect},
	StateVariantSelect: {
		EventInStock:    StateAvailability,
		EventOutOfStock: StateSoldOut,
	},
	StateAvailability:    {EventCheckoutCollected: StateCheckoutCollect},
	StateCheckoutCollect: {EventOrderCommitted: StateOrderCommitted},
	StateOrderCommitted: {
		EventPaymentRouteNone:   StateConfirmed,
		EventPaymentRoutePrepay: StateAwaitingVerification,
	},
	StateAwaitingVerification: {
		EventPaymentConfirmed: StateConfirmed,
		EventPaymentRejected:  StateClosedTimeout, // T10: rejected/expired verification closes the conversation; the order fails and stock releases beside it
	},

	// Sold-out branch: sold_out → waitlist_offer → closed_soldout.
	StateSoldOut:       {EventWaitlistJoined: StateWaitlistOffer},
	StateWaitlistOffer: {EventTimeout: StateClosedSoldout},

	// Timers: closed_timeout is TTL-driven, reachable from any non-terminal
	// state (the waitlist offer instead expires into closed_soldout above).
	// escalated is reachable from any non-terminal state as well, and is
	// terminal: a person takes over and further messages are recorded without
	// an agent reply (§7.4).
}

func init() {
	// Escalate and timeout from every non-terminal state not already listed.
	// §7.3: escalated is reachable from ANY state (the waitlist offer too,
	// while its expiry takes it to closed_soldout above); closed_timeout is
	// reachable from every non-terminal state but the waitlist offer's own
	// row (its timer branch is that closed_soldout row).
	for _, s := range States() {
		m, ok := transitions[s]
		if !ok {
			m = map[Event]State{}
			transitions[s] = m
		}
		if TerminalStates()[s] {
			continue
		}
		if _, dup := m[EventEscalate]; !dup {
			m[EventEscalate] = StateEscalated
		}
		if s != StateWaitlistOffer {
			if _, dup := m[EventTimeout]; !dup {
				m[EventTimeout] = StateClosedTimeout
			}
		}
	}
}

// States lists every §7.3 state name in table order.
func States() []State {
	return []State{
		StateNew, StateGreeting, StateProductLookup, StateVariantSelect,
		StateAvailability, StateCheckoutCollect, StateOrderCommitted,
		StatePaymentRoute, StateAwaitingVerification, StateConfirmed,
		StateSoldOut, StateWaitlistOffer, StateClosedSoldout,
		StateEscalated, StateClosedTimeout,
	}
}

// TransitionError says a trigger is not valid in that state (an illegal
// transition): the machine never guesses and never silently ignores one.
type TransitionError struct {
	From  State
	Event Event
}

func (e *TransitionError) Error() string {
	return fmt.Sprintf("orchestrator: illegal transition %s + %s", e.From, e.Event)
}
func (e *TransitionError) Is(target error) bool {
	_, ok := target.(*TransitionError)
	return ok
}

// Apply looks up the transition for (from, event). An unknown pair is an
// *TransitionError and the state is left untouched; the caller persists the
// result under its own version check (conv.go).
func Apply(from State, ev Event) (State, error) {
	to, ok := transitions[from][ev]
	if !ok {
		return from, &TransitionError{From: from, Event: ev}
	}
	return to, nil
}

// Valid reports whether (from, event) is a legal transition.
func Valid(from State, ev Event) bool {
	_, ok := transitions[from][ev]
	return ok
}
