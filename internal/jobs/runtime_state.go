package jobs

import "sync"

// RuntimeState counts operational work, including cancelled processes which
// have not exited. Revisions order updates from concurrent jobs in a manager.
type RuntimeState struct {
	SessionID string
	JobID     string
	Revision  uint64
	Running   int
}

type runtimeObservers struct {
	mu        sync.Mutex
	revision  uint64
	next      uint64
	listeners map[uint64]*runtimeSubscription
}

type runtimeSubscription struct {
	mu           sync.Mutex
	session      string
	boundSession func() string
	callback     func(RuntimeState)
	pending      *RuntimeState
	draining     bool
	closed       bool
}

func (s *runtimeSubscription) enqueue(state RuntimeState) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.pending = &state
	if s.draining {
		s.mu.Unlock()
		return
	}
	s.draining = true
	s.mu.Unlock()
	go func() {
		for {
			s.mu.Lock()
			if s.closed || s.pending == nil {
				s.draining = false
				s.mu.Unlock()
				return
			}
			state := *s.pending
			s.pending = nil
			s.mu.Unlock()
			s.callback(state)
		}
	}()
}

// SubscribeRuntime registers before reading, so a completion cannot disappear
// in the subscribe/read gap. Callbacks run off-lock with one pending snapshot.
func (m *Manager) SubscribeRuntime(session string, callback func(RuntimeState)) (RuntimeState, func()) {
	return m.subscribeRuntime(&runtimeSubscription{session: session, callback: callback})
}

// SubscribeBoundRuntime delivers job changes scoped to the host's current
// session. Filtering before enqueue prevents old-session changes from replacing
// pending current-session changes. The binding lookup runs under the observer
// registry lock and must not call back into the manager.
func (m *Manager) SubscribeBoundRuntime(boundSession func() string, callback func(RuntimeState)) func() {
	_, unsubscribe := m.subscribeRuntime(&runtimeSubscription{boundSession: boundSession, callback: callback})
	return unsubscribe
}

func (m *Manager) subscribeRuntime(sub *runtimeSubscription) (RuntimeState, func()) {
	m.runtimeObservers.mu.Lock()
	defer m.runtimeObservers.mu.Unlock()
	m.runtimeObservers.next++
	id := m.runtimeObservers.next
	if m.runtimeObservers.listeners == nil {
		m.runtimeObservers.listeners = map[uint64]*runtimeSubscription{}
	}
	m.runtimeObservers.listeners[id] = sub
	initial := RuntimeState{SessionID: sub.session, Revision: m.runtimeObservers.revision}
	if sub.boundSession == nil {
		initial.Running = len(m.RunningForSession(sub.session))
	}
	return initial, func() {
		m.runtimeObservers.mu.Lock()
		delete(m.runtimeObservers.listeners, id)
		m.runtimeObservers.mu.Unlock()
		sub.mu.Lock()
		sub.closed = true
		sub.pending = nil
		sub.mu.Unlock()
	}
}

// notifyRuntime runs only after committing a start or closing done. Notices
// still precede done to protect DrainCompletedNote; they are not state signals.
func (m *Manager) notifyRuntime(session, jobID string) {
	m.runtimeObservers.mu.Lock()
	defer m.runtimeObservers.mu.Unlock()
	m.runtimeObservers.revision++
	for _, sub := range m.runtimeObservers.listeners {
		scope := sub.session
		switch {
		case sub.boundSession != nil:
			scope = sub.boundSession()
			// A binding notification has no job or originating session. Deliver
			// it with the new scope so the host can clear its previous view.
			bindingChanged := session == "" && jobID == ""
			if scope == "" || (scope != session && !bindingChanged) {
				continue
			}
		case scope != "" && session != "" && scope != session:
			continue
		}
		sub.enqueue(RuntimeState{SessionID: scope, JobID: jobID, Revision: m.runtimeObservers.revision, Running: len(m.RunningForSession(scope))})
	}
}
