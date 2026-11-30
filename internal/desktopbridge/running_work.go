package desktopbridge

import (
	"encoding/json"
	"fmt"
)

// RunningWorkItem exposes an activity's display label and current state.
type RunningWorkItem struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Label     string `json:"label"`
	Status    string `json:"status"`
	StartedAt int64  `json:"startedAt"`
}

type runtimeRunningWorkProvider interface {
	RunningWork(sessionPath string) []RunningWorkItem
}

func (m *RuntimeManager) RunningWork(sessionID string) ([]RunningWorkItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	if m.runtime == nil || sessionID == "" || m.view.ID != sessionID {
		return nil, ErrSessionNotFound
	}
	provider, ok := m.runtime.(runtimeRunningWorkProvider)
	if !ok {
		return nil, fmt.Errorf("%w: running work unavailable", ErrSessionConflict)
	}
	if m.runtime.SessionPath() != m.view.Path {
		return nil, fmt.Errorf("%w: running work owner changed", ErrSessionConflict)
	}
	items := provider.RunningWork(m.view.Path)
	if m.runtime.SessionPath() != m.view.Path {
		return nil, fmt.Errorf("%w: running work owner changed", ErrSessionConflict)
	}
	return items, nil
}

func (p *RuntimePool) RunningWork(sessionID string) ([]RunningWorkItem, error) {
	slot, err := p.slot(sessionID)
	if err != nil {
		return nil, err
	}
	return slot.RunningWork(sessionID)
}

// RunningWorkChanged invalidates a host view after a committed job or slot
// change. The frame carries no activity details or transcript data.
func (s *EventStream) RunningWorkChanged(sessionID string) {
	s.publish(Event{EventKind: "running_work_changed", SessionID: sessionID, Payload: json.RawMessage(`{}`)})
}
