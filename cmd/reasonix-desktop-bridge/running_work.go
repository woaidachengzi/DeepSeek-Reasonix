package main

import (
	"net/http"
	"slices"
	"strconv"
	"sync"

	"reasonix/internal/agent"
	"reasonix/internal/desktopbridge"
)

type runningWorkResponse struct {
	ProtocolVersion int                             `json:"protocolVersion"`
	SessionID       string                          `json:"sessionId"`
	Items           []desktopbridge.RunningWorkItem `json:"items"`
}

func (b *bridgeServer) sessionRunningWork(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	items, err := b.runtimes.RunningWork(sessionID)
	if err != nil {
		b.writeRuntimeError(w, err, "unable to read running work for this session")
		return
	}
	if items == nil {
		items = []desktopbridge.RunningWorkItem{}
	}
	writeJSON(w, http.StatusOK, runningWorkResponse{ProtocolVersion: desktopbridge.ProtocolVersion, SessionID: sessionID, Items: items})
}

func (r *controllerRuntime) RunningWork(sessionPath string) []desktopbridge.RunningWorkItem {
	sessionID := agent.BranchID(sessionPath)
	if sessionID == "" {
		return nil
	}
	var items []desktopbridge.RunningWorkItem
	for _, job := range r.controller.RunningJobsForSession(sessionID) {
		// Background task jobs use the same subagent scheduler. Its slot view
		// includes their queue state and avoids a duplicate row for the job.
		if job.Kind != "task" {
			items = append(items, desktopbridge.RunningWorkItem{ID: job.ID, Kind: "job", Label: job.Label, Status: job.Status, StartedAt: job.StartedAt})
		}
	}
	for _, slot := range r.controller.Executor().SubagentSlots(sessionID) {
		items = append(items, desktopbridge.RunningWorkItem{ID: "subagent-" + strconv.FormatInt(slot.ID, 10), Kind: "subagent", Label: slot.Label, Status: string(slot.Status), StartedAt: slot.StartedAt})
	}
	return items
}

func (r *controllerRuntime) observeRunningWork(sessionPath string) {
	onChange := r.lifecycleSink.runningWorkChanged
	if r.runningWorkStop != nil || onChange == nil {
		return
	}
	// A callback may already have been dequeued when an observer is removed.
	// Serialize publication with retirement so it cannot publish afterward.
	var mu sync.Mutex
	stopped := false
	wasOwned := r.controller.SessionPath() == sessionPath
	sessionID := agent.BranchID(sessionPath)
	executor := r.controller.Executor()
	slots := executor.SubagentSlots(sessionID)
	publish := func(slotChanged bool) {
		mu.Lock()
		defer mu.Unlock()
		if stopped {
			return
		}
		owned := r.controller.SessionPath() == sessionPath
		if !owned {
			if wasOwned {
				onChange()
			}
			wasOwned = false
			return
		}
		next := executor.SubagentSlots(sessionID)
		if !slotChanged || !wasOwned || !slices.Equal(next, slots) {
			onChange()
		}
		wasOwned, slots = true, next
	}
	executor.ObserveSubagentSlots(func() { publish(true) })
	stopJobs := r.controller.ObserveJobs(func() { publish(false) })
	r.runningWorkStop = func() {
		mu.Lock()
		stopped = true
		mu.Unlock()
		executor.ObserveSubagentSlots(nil)
		stopJobs()
	}
}

func (r *controllerRuntime) stopObservingRunningWork() {
	if r.runningWorkStop != nil {
		r.runningWorkStop()
	}
}

func (r *controllerRuntime) closeController() {
	r.stopObservingRunningWork()
	r.controller.Close()
}
