package agent

import (
	"path/filepath"
	"strings"
	"testing"

	"reasonix/internal/provider"
)

func BenchmarkSessionPersistence(b *testing.B) {
	for _, fixture := range []struct {
		name  string
		turns int
	}{{"ordinary", 40}, {"long", 2400}} {
		b.Run(fixture.name, func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "session.jsonl")
			session := NewSession("fixture")
			answer := strings.Repeat("Synthetic session output with JSON punctuation { } and quotes.\n", 64)
			for range fixture.turns {
				session.Add(provider.Message{Role: provider.RoleUser, Content: "Run the next step."})
				session.Add(provider.Message{Role: provider.RoleAssistant, Content: answer})
			}
			if err := session.SaveSnapshot(path); err != nil {
				b.Fatal(err)
			}
			b.Run("open", func(b *testing.B) {
				for b.Loop() {
					if _, err := LoadSession(path); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("first_switch_snapshot", func(b *testing.B) {
				for b.Loop() {
					b.StopTimer()
					loaded, err := LoadSession(path)
					if err != nil {
						b.Fatal(err)
					}
					b.StartTimer()
					if err := loaded.SaveSnapshot(path); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("append_and_save", func(b *testing.B) {
				for b.Loop() {
					session.Add(provider.Message{Role: provider.RoleAssistant, Content: "New reply."})
					if err := session.SaveSnapshot(path); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
