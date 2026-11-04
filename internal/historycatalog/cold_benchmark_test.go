package historycatalog

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"reasonix/internal/agent"
	"reasonix/internal/projectiondb"
	"reasonix/internal/provider"
)

// BenchmarkColdCatalogFirstSearch starts from persisted sessions and an absent
// on-disk SQLite catalog, using the production root-registration worker. Only
// fixture saves and catalog shutdown are untimed. Cold refers to catalog state,
// not to the OS file cache or a fresh application process.
func BenchmarkColdCatalogFirstSearch(b *testing.B) {
	root, sessions := coldCatalogFixture(b)
	dbDir := b.TempDir()
	req := SearchRequest{Query: "catalogcoldmarker", Roots: []string{root.Path},
		Kinds: []string{"tool_output"}, ToolName: "read_file", Limit: 10}
	var openTime, scanTime, searchTime time.Duration
	i := 0
	b.ReportAllocs()
	for b.Loop() {
		dbPath := filepath.Join(dbDir, fmt.Sprintf("cold-%d.sqlite", i))
		ctx, cancel := context.WithTimeout(b.Context(), time.Minute)
		start := time.Now()
		catalog, err := Open(ctx, Options{Path: dbPath, MaxBytes: 1 << 30})
		if err != nil {
			cancel()
			b.Fatal(err)
		}
		opened := time.Now()
		catalog.RegisterRoot(root)
		scanErr := catalog.Flush(ctx)
		scanned := time.Now()
		result, searchErr := catalog.Search(ctx, req)
		searched := time.Now()
		openTime += opened.Sub(start)
		scanTime += scanned.Sub(opened)
		searchTime += searched.Sub(scanned)
		b.StopTimer()
		status := catalog.Status()
		closeErr := catalog.Close(ctx)
		cancel()
		if scanErr != nil || searchErr != nil || closeErr != nil {
			b.Fatalf("scan=%v search=%v close=%v", scanErr, searchErr, closeErr)
		}
		if status.Mode != projectiondb.ModeDisk || status.Path != dbPath || status.Indexed != int64(len(sessions)) ||
			status.Total != int64(len(sessions)) || status.Pending != 0 || status.Failed != 0 || status.LastError != "" {
			b.Fatalf("incomplete cold scan: %+v", status)
		}
		checkColdCatalogFirstSearch(b, result, sessions)
		i++
		b.StartTimer()
	}
	b.ReportMetric(float64(openTime)/float64(b.N), "open-ns/op")
	b.ReportMetric(float64(scanTime)/float64(b.N), "scan-ns/op")
	b.ReportMetric(float64(searchTime)/float64(b.N), "search-ns/op")
}

type coldCatalogSession struct {
	path   string
	digest string
}

const coldCatalogRounds = 1250

func coldCatalogFixture(b *testing.B) (Root, []coldCatalogSession) {
	b.Helper()
	root := Root{Path: b.TempDir(), Source: "fixture", Scope: "global"}
	toolText := strings.Repeat("Synthetic tool output item42 中文历史 日本語 한국어. ", 48)
	sessions := make([]coldCatalogSession, 0, 2)
	for _, filename := range []string{"alpha.jsonl", "beta.jsonl"} {
		path := filepath.Join(root.Path, filename)
		messages := make([]provider.Message, 1, 1+4*coldCatalogRounds)
		messages[0] = provider.Message{Role: provider.RoleSystem, Content: "synthetic system"}
		for round := range coldCatalogRounds {
			id := fmt.Sprintf("call-%d", round)
			result := toolText
			if round == 0 || round == coldCatalogRounds-1 {
				result = "catalogcoldmarker " + result
			}
			messages = append(messages, provider.Message{Role: provider.RoleUser, Content: "inspect a synthetic source"},
				provider.Message{Role: provider.RoleAssistant, ToolCalls: []provider.ToolCall{{ID: id, Name: "read_file", Arguments: `{"path":"sample.go"}`}}},
				provider.Message{Role: provider.RoleTool, ToolCallID: id, Name: "read_file", Content: result},
				provider.Message{Role: provider.RoleAssistant, Content: "completed the synthetic inspection"})
		}
		session := &agent.Session{Messages: messages}
		if err := session.SaveWithEphemeralWriter(path, nil); err != nil {
			b.Fatal(err)
		}
		state, ok := session.PersistedState(path)
		if !ok || !state.RevisionKnown || state.DigestHex == "" {
			b.Fatal("missing persisted fixture identity")
		}
		sessions = append(sessions, coldCatalogSession{path: path, digest: state.DigestHex})
	}
	return root, sessions
}

func checkColdCatalogFirstSearch(b *testing.B, result SearchResult, sessions []coldCatalogSession) {
	b.Helper()
	if result.Partial || result.Revision == 0 || len(result.Items) != 2*len(sessions) {
		b.Fatalf("incomplete first result: %+v", result)
	}
	for i, session := range sessions {
		for j, index := range []int{3, 3 + 4*(coldCatalogRounds-1)} {
			item := result.Items[2*i+j]
			if item.SessionPath != session.path || item.ContentDigest != session.digest || item.MessageIndex != index ||
				item.Kind != "tool_output" || item.ToolName != "read_file" || item.Rank != result.Items[0].Rank {
				b.Fatalf("unexpected first result %d/%d: %+v", i, j, item)
			}
		}
	}
}
