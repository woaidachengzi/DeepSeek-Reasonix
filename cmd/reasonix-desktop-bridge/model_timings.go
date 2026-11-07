package main

import (
	"encoding/json"
	"reasonix/internal/provider"
	"sync"
)

const modelTimingLimit = 256

// Each controller owns its buffer, so replacement cannot merge two sessions.
// The rows contain numbers and protocol categories, never request contents.
type modelTimingBuffer struct {
	mu   sync.Mutex
	rows []provider.ModelTiming
}

func (b *modelTimingBuffer) add(sample provider.ModelTiming) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.rows) == modelTimingLimit {
		copy(b.rows, b.rows[1:])
		b.rows = b.rows[:modelTimingLimit-1]
	}
	b.rows = append(b.rows, sample)
}

func (b *modelTimingBuffer) snapshot() []provider.ModelTiming {
	if b == nil {
		return []provider.ModelTiming{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]provider.ModelTiming{}, b.rows...)
}

func (r *controllerRuntime) ModelTimings() (json.RawMessage, error) {
	return json.Marshal(map[string]any{"recentModelTimings": r.modelTimings.snapshot()})
}
