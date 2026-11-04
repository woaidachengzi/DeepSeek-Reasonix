package agent

import (
	"fmt"
	"strings"
	"testing"

	"reasonix/internal/event"
	"reasonix/internal/provider"
	"reasonix/internal/tool"
)

func TestPrepareBelowFoldRespectsFailedViewReceipt(t *testing.T) {
	s := NewSession("system")
	s.Add(provider.Message{Role: provider.RoleUser, Content: "first task"})
	p := &sharedWindowTestProvider{shared: true}
	a := New(p, tool.NewRegistry(), s, Options{ContextWindow: 10_000}, event.Discard)
	a.activeTurnCreatedAt.Store(11)
	a.recordContextMaintenanceBlocked("", CompactionTriggerPressure, "summary", "test blocked view")

	check := func(wantFailedTurn int64) {
		t.Helper()
		prepared, err := a.contextManager().Prepare(t.Context(), ContextPreparePolicy{Trigger: CompactionTriggerPressure})
		if err != nil || prepared.InputTokens >= a.compactTrigger() || p.calls != 0 {
			t.Fatalf("unexpected below-threshold preparation: tokens=%d, calls=%d, err=%v", prepared.InputTokens, p.calls, err)
		}
		if got := a.sess.compaction.failedTurn.Load(); got != wantFailedTurn {
			t.Fatalf("failed turn = %d, want %d", got, wantFailedTurn)
		}
	}
	check(11) // Same view retains its retry backoff.
	s.Add(provider.Message{Role: provider.RoleUser, Content: "later task"})
	a.activeTurnCreatedAt.Store(12)
	check(0) // A later, changed view can reset the old failure progress.
}

func TestSamplingCalibrationMatchesAdmittedRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window int
	}{{"clipped", 4000}, {"unknown_window", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			const output = 8192
			p := &policyWindowProvider{policy: provider.ContextBudgetPolicy{
				WindowMode: provider.ContextWindowShared, LimitMode: provider.OutputLimitAlways, MaxOutputTokens: output,
			}}
			s := NewSession("system")
			s.Add(provider.Message{Role: provider.RoleUser, Content: "Inspect this fixture 中文"})
			a := New(p, tool.NewRegistry(), s, Options{ContextWindow: tc.window, MaxOutputTokens: output}, event.Discard)
			prepared, err := a.prepareSamplingRequest(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			actual := a.sess.output.activeReqShape.Load()
			want := a.requestCalibrationShape(prepared.req)
			if actual == nil || *actual != want || want.cjkRunes != 2 {
				t.Fatalf("calibration shape = %+v, want %+v for the final request", actual, want)
			}
			if tc.window == 0 && prepared.req.MaxTokens != output {
				t.Fatalf("unknown window changed output cap to %d", prepared.req.MaxTokens)
			}
			if tc.window > 0 {
				adm := a.lastAdmission()
				if !adm.Clipped || prepared.req.MaxTokens != adm.PhysicalRemaining || adm.PromptTokens != a.estimatedShapeTokens(want) {
					t.Fatalf("admitted max tokens = %d, admission = %+v", prepared.req.MaxTokens, adm)
				}
			}
		})
	}
}

// BenchmarkPrepareSamplingRequest measures the local boundary immediately
// before provider streaming. It excludes session load, network and generation.
func BenchmarkPrepareSamplingRequest(b *testing.B) {
	for _, tc := range []struct {
		name       string
		rounds     int
		imageBytes int
	}{
		{name: "short", rounds: 10},
		{name: "long", rounds: 250},
		{name: "image", rounds: 50, imageBytes: 2 << 20},
	} {
		b.Run(tc.name, func(b *testing.B) {
			msgs := []provider.Message{{Role: provider.RoleSystem, Content: "Synthetic coding assistant."}}
			for i := range tc.rounds {
				id := fmt.Sprintf("call-%d", i)
				user := provider.Message{Role: provider.RoleUser, CreatedAt: int64(i + 1),
					Content:    "<response-language>中文</response-language>\nInspect this fixture.",
					RawContent: "Inspect this fixture."}
				if tc.imageBytes > 0 && i == tc.rounds-1 {
					user.Images = []string{"data:image/png;base64," + strings.Repeat("A", tc.imageBytes)}
				}
				msgs = append(msgs, user,
					provider.Message{Role: provider.RoleAssistant, ToolCalls: []provider.ToolCall{{ID: id, Name: "read_file", Arguments: `{"path":"fixture.go"}`}}},
					provider.Message{Role: provider.RoleTool, ToolCallID: id, Content: strings.Repeat("fixture <code> 中文\n", 32)},
					provider.Message{Role: provider.RoleAssistant, Content: "Completed fixture inspection."})
			}
			p := &sharedWindowTestProvider{shared: true}
			a := New(p, tool.NewRegistry(), &Session{Messages: msgs}, Options{
				ContextWindow: 1_048_576, CompactRatio: 0.85, MaxOutputTokens: 4096,
			}, event.Discard)
			ctx := b.Context()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				result, err := a.prepareSamplingRequest(ctx)
				if err != nil || len(result.req.Messages) != len(msgs) {
					b.Fatalf("unexpected request: %d messages, %v", len(result.req.Messages), err)
				}
			}
			b.StopTimer()
			if p.calls != 0 || a.currentProjectionVersion() != 0 || a.lastAdmission().PromptTokens >= a.compactTrigger() {
				b.Fatal("benchmark unexpectedly ran context maintenance")
			}
		})
	}
}
