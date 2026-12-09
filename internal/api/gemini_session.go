package api

import (
	"encoding/json"
	"sync"
	"time"
)

// Gemini repeats full native history upstream. This short-lived, process-local
// cache is protocol state, not a persistent Responses object. A missed parent
// is a hard error; partial context must never turn into a new generation.
type geminiSession struct {
	keyID, accountID int64
	model, subject   string
	instructions     string
	native           []byte
	outputIDs        map[string]int
	expires          time.Time
}

type geminiSessions struct {
	mu    sync.Mutex
	rows  map[string]geminiSession
	total int
}

const (
	geminiMaxParentBytes  = 2 << 20
	geminiMaxHistoryBytes = 32 << 20
	geminiMaxParents      = 128
	geminiParentTTL       = 30 * time.Minute
)

func (s *geminiSessions) get(id string, keyID int64) (geminiSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.rows[id]
	if !ok || rec.keyID != keyID {
		return geminiSession{}, false
	}
	if !time.Now().Before(rec.expires) {
		s.remove(id, rec)
		return geminiSession{}, false
	}
	return rec, true
}

func (s *geminiSessions) put(id string, rec geminiSession, history []map[string]any) {
	raw, err := json.Marshal(history)
	size := len(raw) + len(rec.instructions)
	if err != nil || size > geminiMaxParentBytes {
		return
	}
	now := time.Now()
	rec.native, rec.expires = raw, now.Add(geminiParentTTL)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows == nil {
		s.rows = make(map[string]geminiSession)
	}
	for k, existing := range s.rows {
		if !now.Before(existing.expires) || k == id {
			s.remove(k, existing)
		}
	}
	for len(s.rows) >= geminiMaxParents || s.total+size > geminiMaxHistoryBytes {
		oldID := ""
		var oldest geminiSession
		for k, existing := range s.rows {
			if oldID == "" || existing.expires.Before(oldest.expires) {
				oldID, oldest = k, existing
			}
		}
		s.remove(oldID, oldest)
	}
	s.rows[id] = rec
	s.total += size
}

func (s *geminiSessions) remove(id string, rec geminiSession) {
	delete(s.rows, id)
	s.total -= len(rec.native) + len(rec.instructions)
}

func geminiOutputIndex(output any, inputLength, nativeLength int) map[string]int {
	items, err := asGeminiSteps(output)
	if err != nil || len(items) != nativeLength {
		return nil
	}
	out := make(map[string]int)
	for i, item := range items {
		typ := stringField(item, "type")
		id := stringField(item, "id")
		if id != "" && (typ == "reasoning" || typ == "function_call") {
			out[id] = inputLength + i
		}
	}
	return out
}

func (s *geminiSessions) replay(input any, keyID int64, model string) (map[string]map[string]any, int64, string) {
	items, _ := input.([]any)
	if len(items) == 0 {
		return nil, 0, ""
	}
	wanted := make(map[string]bool)
	for _, entry := range items {
		item, _ := entry.(map[string]any)
		typ := stringField(item, "type")
		if id := geminiReplayID(item); id != "" && (typ == "reasoning" || typ == "function_call") {
			wanted[id] = true
		}
	}
	if len(wanted) == 0 {
		return nil, 0, ""
	}
	s.mu.Lock()
	now := time.Now()
	matches := make([]geminiSession, 0)
	for id, rec := range s.rows {
		if !now.Before(rec.expires) {
			s.remove(id, rec)
			continue
		}
		if rec.keyID != keyID || rec.model != model {
			continue
		}
		for item := range wanted {
			if _, ok := rec.outputIDs[item]; ok {
				matches = append(matches, rec)
				break
			}
		}
	}
	s.mu.Unlock()
	out := make(map[string]map[string]any)
	var accountID int64
	var subject string
	for _, rec := range matches {
		if accountID != 0 && (rec.accountID != accountID || rec.subject != subject) {
			return nil, -1, ""
		}
		var steps []map[string]any
		if decodeGeminiJSON(rec.native, &steps) != nil {
			continue
		}
		accountID, subject = rec.accountID, rec.subject
		for item := range wanted {
			if index, ok := rec.outputIDs[item]; ok && index >= 0 && index < len(steps) {
				out[item] = steps[index]
			}
		}
	}
	return out, accountID, subject
}

func (s *geminiSessions) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.rows[id]; ok {
		s.remove(id, rec)
	}
}
