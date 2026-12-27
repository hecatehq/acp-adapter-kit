package v2

import (
	"encoding/json"
	"errors"

	"github.com/hecatehq/acp-adapter-kit/acp"
)

// Leave room for the fixed session/update envelope and the two generated IDs.
// Estimate small snapshots cheaply, accounting for worst-case JSON escaping.
const maxBlockBytes = acp.MaxMessageBytes - 512

func largeBlocks(blocks []json.RawMessage) bool {
	n := 2
	for _, block := range blocks {
		n += len(block) + 1
		if n > textChunkLimit {
			return true
		}
	}
	return false
}

func userMessage(id string, content []json.RawMessage) (*messageSnapshot, error) {
	msg := &messageSnapshot{SessionUpdate: "user_message", MessageID: id, Content: content}
	if !largeBlocks(content) {
		return msg, nil
	}
	var chunks []json.RawMessage
	total := 2
	for _, block := range content {
		// Annotated text keeps its metadata on every piece. Never split a rich
		// block or pass the split representation to the prompt handler.
		if len(block) > textChunkLimit {
			fields := decodeObject(block)
			if kind, _ := requiredString(fields, "type"); kind == "text" {
				text, _ := requiredString(fields, "text")
				if len(text) > textChunkLimit {
					msg.chunked = true
					err := splitText(text, func(part string) error {
						fields["text"], _ = json.Marshal(part)
						raw, err := json.Marshal(fields)
						if err != nil || len(raw) > maxBlockBytes {
							return errors.New("oversized text metadata")
						}
						chunks = append(chunks, raw)
						return nil
					})
					if err != nil {
						return nil, err
					}
					continue
				}
			}
		}
		raw, err := json.Marshal(block)
		if err != nil || len(raw) > maxBlockBytes {
			return nil, errors.New("oversized content block")
		}
		total += len(raw) + 1
		chunks = append(chunks, block)
	}
	if msg.chunked || total > maxBlockBytes {
		msg.chunked = true
		msg.Content = chunks
	}
	return msg, nil
}

func (m *messageSnapshot) sendLocked(s *managedSession, replay bool) error {
	if !m.chunked && (m.text == nil || m.text.Len() <= textChunkLimit) {
		return s.sendLocked(m.replaySnapshot())
	}
	// A session_message carries the participants even on first delivery.
	// Full replay always clears old content before appending chunks.
	if replay || m.SessionUpdate == "session_message" {
		base := *m
		base.Content = []json.RawMessage{}
		if err := s.sendLocked(base); err != nil {
			return err
		}
	}
	kind := m.SessionUpdate + "_chunk"
	if m.text != nil {
		return s.sendTextLocked(kind, m.MessageID, m.text.String())
	}
	for _, block := range m.Content {
		if err := s.sendLocked(map[string]any{"sessionUpdate": kind, "messageId": m.MessageID, "content": block}); err != nil {
			return err
		}
	}
	return nil
}

// Check indivisible updates before publishing or retaining them. Marshal
// large raw values as they will appear on the wire, including HTML escapes.
func fitsBlock(id string, block json.RawMessage) bool {
	if len(id)+len(block) <= textChunkLimit {
		return true
	}
	raw, err := json.Marshal([]any{id, block})
	return err == nil && len(raw) <= maxBlockBytes
}

// All keys here are fixed ASCII protocol names. Tool patches and retained
// fields are already JSON encoded with the transport's escaping policy.
func toolFieldBytes(fields map[string]json.RawMessage) int {
	n := 2
	for k, v := range fields {
		n += len(k) + len(v) + 4
	}
	return n
}

func (s *managedSession) sendToolLocked(patch map[string]json.RawMessage, chunks []json.RawMessage) error {
	if err := s.sendLocked(patch); err != nil {
		return err
	}
	for _, item := range chunks {
		if err := s.sendLocked(map[string]any{"sessionUpdate": "tool_call_content_chunk", "toolCallId": patch["toolCallId"], "content": item}); err != nil {
			return err
		}
	}
	return nil
}

// Check snapshots without a chunked representation before admitting their
// side effects. Optional reserve covers fields added later, such as a
// terminal's retained output. The transport escapes HTML when encoding.
func checkUpdateSize(update any, reserve int) error {
	raw, err := json.Marshal(update)
	if err != nil {
		return err
	}
	if len(raw)+reserve > maxBlockBytes {
		return errors.New("session update exceeds the message limit")
	}
	return nil
}
