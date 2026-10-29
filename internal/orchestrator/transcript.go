package orchestrator

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/events"
)

// transcriptLine is one JSONL line of a conversation's transcript
// (§8 T9): the record of each turn's move, the message it answered, the
// reply sent and the tool calls behind the reply. The file lives under
// TRANSCRIPT_DIR (artifacts/transcripts for `make demo`); the messages and
// agent_turns rows remain the authoritative record.
type transcriptLine struct {
	ConversationID uuid.UUID       `json:"conversation_id"`
	TenantID       uuid.UUID       `json:"tenant_id"`
	Turn           uuid.UUID       `json:"turn"`
	StateBefore    string          `json:"state_before"`
	StateAfter     string          `json:"state_after"`
	InboundText    string          `json:"inbound_text"`
	ReplyText      string          `json:"reply_text"`
	ToolCalls      json.RawMessage `json:"tool_calls"`
	CreatedAt      time.Time       `json:"created_at"`
}

// writeTranscript appends one line per turn to <dir>/<conversation_id>.jsonl,
// best-effort by design (§8 T9): a transcript miss never fails a turn whose
// DB outcome already stands — it is only logged. Empty TranscriptDir
// disables the transcript.
func (h *Handler) writeTranscript(ev events.Event, convID, turnID uuid.UUID, stateBefore, stateAfter, inbound, reply string, calls []agent.ToolCallRecord) {
	if h.TranscriptDir == "" {
		return
	}
	callsJSON, err := json.Marshal(calls)
	if err != nil {
		callsJSON = []byte("[]")
	}
	line, err := json.Marshal(transcriptLine{
		ConversationID: convID,
		TenantID:       ev.TenantID,
		Turn:           turnID,
		StateBefore:    stateBefore,
		StateAfter:     stateAfter,
		InboundText:    inbound,
		ReplyText:      reply,
		ToolCalls:      callsJSON,
		CreatedAt:      time.Now().UTC(),
	})
	if err == nil {
		if err := os.MkdirAll(h.TranscriptDir, 0o755); err == nil {
			path := filepath.Join(h.TranscriptDir, convID.String()+".jsonl")
			var f *os.File
			if f, err = os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				if _, err = f.Write(append(line, '\n')); err == nil {
					err = f.Close()
				} else {
					f.Close()
				}
			}
		}
	}
	if err != nil {
		l := h.Log
		if l == nil {
			l = slog.Default()
		}
		l.Warn("core: transcript write failed (turn outcome unaffected)", "conversation_id", convID, "err", err)
	}
}
