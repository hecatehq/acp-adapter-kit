package v2

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"time"
)

// timelineItem keeps an entity at its first position while its snapshot changes.
type timelineItem struct{ update map[string]any }

func (turn *Turn) publish(apply func(*managedSession) (map[string]any, error)) error {
	s := turn.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := turn.checkLocked(); err != nil {
		return err
	}
	update, err := apply(s)
	if err != nil {
		return err
	}
	s.info.UpdatedAt = time.Now().UTC()
	return s.sendLocked(update)
}

// Thought projects provider-reported reasoning separately from the answer.
// The caller's stream key is invocation-local and never used as a wire ID.
func (turn *Turn) Thought(key, text string) error {
	s := turn.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := turn.checkLocked(); err != nil {
		return err
	}
	if turn.thoughts == nil {
		turn.thoughts = map[string]*messageSnapshot{}
	}
	msg := turn.thoughts[key]
	if msg == nil {
		msg = &messageSnapshot{MessageID: newMessageID(), SessionUpdate: "agent_thought", text: &strings.Builder{}}
		turn.thoughts[key] = msg
		s.history = append(s.history, historyEntry{message: msg})
	}
	msg.text.WriteString(text)
	s.info.UpdatedAt = time.Now().UTC()
	return s.sendTextLocked("agent_thought_chunk", msg.MessageID, text)
}

// Usage replaces the current context counters. Resume sends the latest
// counters after replay, never a sequence of historical usage snapshots.
func (turn *Turn) Usage(used, size uint64) error {
	return turn.publish(func(s *managedSession) (map[string]any, error) {
		s.usage = map[string]any{"sessionUpdate": "usage_update", "used": used, "size": size}
		return s.usage, nil
	})
}

type PlanEntry struct {
	Content  string `json:"content"`
	Priority string `json:"priority"`
	Status   string `json:"status"`
}

func (turn *Turn) Plan(id string, entries []PlanEntry) error {
	return turn.plan(id, map[string]any{"type": "items", "planId": id, "entries": append([]PlanEntry{}, entries...)})
}
func (turn *Turn) MarkdownPlan(id, content, path string) error {
	p := map[string]any{"type": "markdown", "planId": id, "content": content}
	if path != "" {
		if !filepath.IsAbs(path) {
			return errors.New("plan path must be absolute")
		}
		p["path"] = path
	}
	return turn.plan(id, p)
}

func (turn *Turn) plan(id string, plan map[string]any) error {
	return turn.publish(func(s *managedSession) (map[string]any, error) {
		if s.plans == nil {
			s.plans = map[string]*timelineItem{}
		}
		item := s.plans[id]
		if item == nil {
			item = &timelineItem{}
			s.plans[id] = item
			s.history = append(s.history, historyEntry{timeline: item})
		} else if item.update == nil {
			return nil, errors.New("plan ID has been removed")
		}
		item.update = map[string]any{"sessionUpdate": "plan_update", "plan": plan}
		return item.update, nil
	})
}
func (turn *Turn) RemovePlan(id string) error {
	return turn.publish(func(s *managedSession) (map[string]any, error) {
		item := s.plans[id]
		if item == nil || item.update == nil {
			return nil, errors.New("unknown plan ID")
		}
		item.update = nil
		return map[string]any{"sessionUpdate": "plan_removed", "planId": id}, nil
	})
}

// Notice is a live-only advisory. It never becomes part of a transcript.
func (turn *Turn) Notice(severity, title, description string) error {
	return turn.publish(func(*managedSession) (map[string]any, error) {
		return map[string]any{"sessionUpdate": "notice", "severity": severity, "title": title, "description": description}, nil
	})
}

func (turn *Turn) Compaction(id, status, detail string) error {
	return turn.publish(func(s *managedSession) (map[string]any, error) {
		if s.compactions == nil {
			s.compactions = map[string]*timelineItem{}
		}
		item := s.compactions[id]
		if item == nil {
			item = &timelineItem{update: map[string]any{"sessionUpdate": "compaction_update", "compactionId": id, "summary": []json.RawMessage{}}}
			s.compactions[id] = item
			s.history = append(s.history, historyEntry{timeline: item})
		} else if item.update["status"] != "in_progress" {
			return nil, errors.New("compaction already finished")
		}
		item.update["status"] = status
		if detail != "" {
			item.update["error"] = detail
		}
		return item.update, nil
	})
}

func (turn *Turn) CompactionChunk(id string, content json.RawMessage) error {
	if !validOutputContent(content) {
		return errors.New("invalid compaction summary")
	}
	block := append(json.RawMessage(nil), content...)
	return turn.publish(func(s *managedSession) (map[string]any, error) {
		item := s.compactions[id]
		if item == nil || item.update["status"] != "in_progress" {
			return nil, errors.New("compaction is not in progress")
		}
		item.update["summary"] = append(item.update["summary"].([]json.RawMessage), block)
		return map[string]any{"sessionUpdate": "compaction_summary_chunk", "compactionId": id, "content": block}, nil
	})
}
