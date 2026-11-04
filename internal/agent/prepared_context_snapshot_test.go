package agent

import (
	"testing"

	"reasonix/internal/event"
	"reasonix/internal/provider"
	"reasonix/internal/tool"
)

func TestPreparedContextMessageSlotsAreDetached(t *testing.T) {
	for _, tc := range []struct {
		name       string
		projection bool
	}{
		{name: "canonical"},
		{name: "projection-and-live-tail", projection: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := NewSession("system")
			session.Add(provider.Message{Role: provider.RoleUser, Content: "original task"})
			session.Add(provider.Message{Role: provider.RoleAssistant, Content: "old answer"})
			session.Add(provider.Message{Role: provider.RoleUser, Content: "live tail"})
			a := New(&sharedWindowTestProvider{shared: true}, tool.NewRegistry(), session,
				Options{ContextWindow: 100_000}, event.Discard)
			want := []string{"system", "original task", "old answer", "live tail"}
			var projectionVersion uint64
			if tc.projection {
				msgs, version := session.snapshotMessagesVersion()
				st := restartProjectionState("", msgs, version, 3)
				st.PromptCacheKey = a.currentPromptCacheKey()
				a.sess.compactionState = st
				projectionVersion = st.Projection.ProjectionVersion
				want = []string{"system", "[compacted context]", "live tail"}
			}
			check := func(prepared PreparedContext) {
				t.Helper()
				if len(prepared.Messages) != len(want) || prepared.ProjectionVersion != projectionVersion {
					t.Fatalf("prepared count/version = %d/%d, want %d/%d", len(prepared.Messages), prepared.ProjectionVersion, len(want), projectionVersion)
				}
				for i, content := range want {
					if got := prepared.Messages[i].Content; got != content {
						t.Fatalf("message %d = %q, want %q", i, got, content)
					}
				}
			}
			m := a.contextManager()
			prepared, err := m.Prepare(t.Context(), ContextPreparePolicy{})
			if err != nil {
				t.Fatal(err)
			}
			check(prepared)
			for i := range prepared.Messages {
				prepared.Messages[i] = provider.Message{Content: "caller mutation"}
			}
			latest := m.currentPrepared()
			check(latest)
			for i := range latest.Messages {
				latest.Messages[i].Content = "second caller mutation"
			}
			check(m.currentPrepared())
		})
	}
}
