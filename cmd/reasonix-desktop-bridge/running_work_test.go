package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"reasonix/internal/control"
	"reasonix/internal/desktopbridge"
	"reasonix/internal/event"
	"reasonix/internal/jobs"
)

type runningWorkTestRuntime struct {
	*bridgeTestRuntime
	items []desktopbridge.RunningWorkItem
}

func (r *runningWorkTestRuntime) RunningWork(string) []desktopbridge.RunningWorkItem { return r.items }

func TestSessionRunningWorkIsAuthenticatedAndScoped(t *testing.T) {
	item := desktopbridge.RunningWorkItem{ID: "subagent-1", Kind: "subagent", Label: "review", Status: "queued", StartedAt: 1234}
	pool := desktopbridge.NewRuntimePool(desktopbridge.RuntimeFactoryFunc(func(_ context.Context, req desktopbridge.OpenRequest) (desktopbridge.Runtime, error) {
		runtime := &runningWorkTestRuntime{bridgeTestRuntime: &bridgeTestRuntime{path: "/sessions/" + req.SessionID + ".jsonl", state: "idle"}}
		if req.SessionID == "a" {
			runtime.items = []desktopbridge.RunningWorkItem{item}
		}
		return runtime, nil
	}))
	defer pool.Shutdown()
	for _, id := range []string{"a", "b"} {
		if _, err := pool.Open(t.Context(), desktopbridge.OpenRequest{SessionID: id}); err != nil {
			t.Fatal(err)
		}
	}
	handler := newBridgeServer(testToken, "running-work", pool).handler()
	read := func(id string, authorized bool, wantStatus int) runningWorkResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/sessions/"+id+"/running-work", nil)
		if authorized {
			req.Header.Set("Authorization", "Bearer "+testToken)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		if recorder.Code != wantStatus {
			t.Fatalf("GET for %s returned %d, want %d: %s", id, recorder.Code, wantStatus, recorder.Body)
		}
		var result runningWorkResponse
		if wantStatus == http.StatusOK {
			if err := json.NewDecoder(recorder.Body).Decode(&result); err != nil {
				t.Fatal(err)
			}
			if result.SessionID != id || result.ProtocolVersion != desktopbridge.ProtocolVersion || result.Items == nil {
				t.Fatalf("invalid running work envelope: %+v", result)
			}
		}
		return result
	}
	read("a", false, http.StatusUnauthorized)
	read("missing", true, http.StatusNotFound)
	if result := read("a", true, http.StatusOK); len(result.Items) != 1 || result.Items[0] != item {
		t.Fatalf("session a activity = %+v", result.Items)
	}
	if result := read("b", true, http.StatusOK); len(result.Items) != 0 {
		t.Fatalf("session b received another session's activity: %+v", result.Items)
	}
}

func TestSessionRunningWorkChangesFollowCommittedJobState(t *testing.T) {
	root := t.TempDir()
	t.Setenv("REASONIX_HOME", root)
	t.Setenv("REASONIX_STATE_HOME", root)
	stream := desktopbridge.NewEventStream(16)
	blocked := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(blocked) })
	var firstChange sync.Once
	sink := &bridgeLifecycleSink{
		inner: event.Discard,
		runningWorkChanged: func() {
			stream.RunningWorkChanged("a")
			firstChange.Do(func() { <-blocked })
		},
	}
	manager := jobs.NewManager(sink)
	controller := control.New(control.Options{Jobs: manager, Sink: sink, SessionDir: root})
	controller.SetSessionPath(filepath.Join(root, "a.jsonl"))
	runtime := &controllerRuntime{controller: controller, lifecycleSink: sink}
	runtime.observeRunningWork(controller.SessionPath())
	defer runtime.closeController()
	defer unblock()
	_, _, frames, unsubscribe := stream.Subscribe(0)
	defer unsubscribe()
	jobStates := make(chan jobs.RuntimeState, 4)
	_, unobserveJobs := manager.SubscribeRuntime("a", func(state jobs.RuntimeState) { jobStates <- state })
	defer unobserveJobs()
	startJob := func(label string) (string, func()) {
		stop := make(chan struct{})
		job := manager.StartForSession("a", "bash", label, func(ctx context.Context, _ io.Writer) (string, error) {
			select {
			case <-stop:
				return "done", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		})
		return job.ID, func() { close(stop) }
	}
	waitForChange := func() desktopbridge.Event {
		t.Helper()
		select {
		case frame := <-frames:
			if frame.EventKind != "running_work_changed" || frame.SessionID != "a" || string(frame.Payload) != "{}" {
				t.Fatalf("unexpected job invalidation: %+v", frame)
			}
			return frame
		case <-time.After(5 * time.Second):
			t.Fatal("missing job invalidation")
			return desktopbridge.Event{}
		}
	}
	firstID, stopFirst := startJob("build")
	started := waitForChange()
	awaitOwnedCommand(t, jobStates)
	if got := runtime.RunningWork(controller.SessionPath()); len(got) != 1 || got[0].Label != "build" || got[0].Kind != "job" || got[0].Status != "running" {
		t.Fatalf("job list after start = %+v", got)
	}
	// Force the bridge observer to see a single pending notification when one
	// job replaces another. Its last published count and the current count are
	// both one, but the consumer must receive the new job identity and label.
	stopFirst()
	if state := awaitOwnedCommand(t, jobStates); state.JobID != firstID || state.Running != 0 {
		t.Fatalf("first job did not finish: %+v", state)
	}
	secondID, stopSecond := startJob("verify")
	unblock()
	replaced := waitForChange()
	if got := runtime.RunningWork(controller.SessionPath()); len(got) != 1 || got[0].ID != secondID || got[0].Label != "verify" || replaced.Sequence <= started.Sequence {
		t.Fatalf("job list and sequence after replacement = %+v, %d after %d", got, replaced.Sequence, started.Sequence)
	}
	awaitOwnedCommand(t, jobStates)
	stopSecond()
	finished := waitForChange()
	if got := runtime.RunningWork(controller.SessionPath()); len(got) != 0 || finished.Sequence <= replaced.Sequence {
		t.Fatalf("job list and completion sequence = %+v, %d after replacement %d", got, finished.Sequence, replaced.Sequence)
	}
}

func TestSessionRunningWorkObserverFollowsControllerReplacement(t *testing.T) {
	home := t.TempDir()
	t.Setenv("REASONIX_HOME", home)
	t.Setenv("REASONIX_STATE_HOME", home)
	t.Setenv("REASONIX_CACHE_HOME", t.TempDir())
	t.Setenv("REASONIX_CREDENTIALS_STORE", "file")
	p, endpoint := newOwnedCommandFixtureProvider(t)
	config := fmt.Sprintf(`default_model = "local/alpha"
[[providers]]
name = "local"
kind = %q
base_url = %q
models = ["alpha"]
`, p.Name(), endpoint)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	stream := desktopbridge.NewEventStream(256)
	factory := &settingsControllerFactory{controllerFactory: newControllerFactory(stream)}
	manager := desktopbridge.NewRuntimeManager(factory)
	defer manager.Shutdown()
	request := desktopbridge.OpenRequest{SessionID: "replacement", WorkspaceRoot: t.TempDir()}
	if _, err := manager.Open(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	old := factory.latest
	changesSince := func(cursor uint64) int {
		t.Helper()
		frames, resync, _, unsubscribe := stream.Subscribe(cursor)
		defer unsubscribe()
		if resync {
			t.Fatal("running-work events fell out of the replay window")
		}
		changes := 0
		for _, frame := range frames {
			if frame.EventKind == "running_work_changed" {
				if frame.SessionID != request.SessionID || string(frame.Payload) != "{}" {
					t.Fatalf("unexpected subagent invalidation: %+v", frame)
				}
				changes++
			}
		}
		return changes
	}
	startProfile := func(ctx context.Context, runtime *controllerRuntime) <-chan error {
		t.Helper()
		cursor := stream.LatestSequence()
		done := make(chan error, 1)
		go func() {
			_, err := runtime.controller.RunSubagentProfile(ctx, "explore", "read the workspace", true)
			done <- err
		}()
		awaitOwnedCommand(t, p.calls)
		if changes := changesSince(cursor); changes != 1 {
			t.Fatalf("subagent start published %d invalidations, want 1", changes)
		}
		if items := runtime.RunningWork(runtime.SessionPath()); len(items) != 1 || items[0].Label != "explore" || items[0].Status != "running" {
			t.Fatalf("running profile missing from active work: %+v", items)
		}
		return done
	}

	oldCtx, stopOld := context.WithCancel(t.Context())
	defer stopOld()
	oldDone := startProfile(oldCtx, old)
	originalPath := old.SessionPath()
	_, _, bindingEvents, stopBindingEvents := stream.Subscribe(stream.LatestSequence())
	defer stopBindingEvents()
	waitForBindingChange := func() {
		t.Helper()
		for {
			frame := awaitOwnedCommand(t, bindingEvents)
			if frame.EventKind == "running_work_changed" && frame.SessionID == request.SessionID {
				return
			}
		}
	}
	if err := old.controller.NewSession(); err != nil {
		t.Fatal(err)
	}
	waitForBindingChange()
	if old.SessionPath() == originalPath {
		t.Fatal("expected the legacy new-session action to rebind the controller")
	}
	if items := old.RunningWork(old.SessionPath()); len(items) != 0 {
		t.Fatalf("new session received a slot from the previous transcript: %+v", items)
	}
	if items, err := manager.RunningWork(request.SessionID); len(items) != 0 || !errors.Is(err, desktopbridge.ErrSessionConflict) {
		t.Fatalf("original bridge ID read a rebound controller: %+v, %v", items, err)
	}
	old.controller.SetSessionPath(originalPath)
	waitForBindingChange()
	stopBindingEvents()
	cursor := stream.LatestSequence()
	if _, err := manager.ApplySettings(t.Context(), request.SessionID); err != nil {
		t.Fatal(err)
	}
	next := factory.latest
	if next == old || changesSince(cursor) != 1 {
		t.Fatal("the replacement did not publish its running-work invalidation")
	}
	if items, err := manager.RunningWork(request.SessionID); err != nil || len(items) != 0 {
		t.Fatalf("running work after replacement: %+v, %v", items, err)
	}
	// The retiring controller's in-flight profile can release its slot after
	// replacement. That slot is no longer part of the live session view.
	cursor = stream.LatestSequence()
	stopOld()
	awaitOwnedCommand(t, oldDone)
	if changes := changesSince(cursor); changes != 0 {
		t.Fatalf("retired controller published %d invalidations", changes)
	}

	nextDone := startProfile(t.Context(), next)
	cursor = stream.LatestSequence()
	close(p.finish)
	if err := awaitOwnedCommand(t, nextDone); err != nil {
		t.Fatal(err)
	}
	if changes := changesSince(cursor); changes != 1 {
		t.Fatalf("replacement subagent finish published %d invalidations, want 1", changes)
	}
}
