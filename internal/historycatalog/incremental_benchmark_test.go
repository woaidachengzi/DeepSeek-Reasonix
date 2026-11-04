package historycatalog

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"reasonix/internal/agent"
	"reasonix/internal/provider"
)

// BenchmarkAppendDisplayTail times the catalog's production append path with
// a warm JSONL and display index, plus the actual SQLite/FTS update. Building
// the prefix, persisting the appended message and resetting SQLite are untimed.
func BenchmarkAppendDisplayTail(b *testing.B) {
	for _, count := range []int{100, 10_000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) { benchmarkAppendDisplayTail(b, count) })
	}
}

func benchmarkAppendDisplayTail(b *testing.B, count int) {
	b.Helper()
	ctx := b.Context()
	root := Root{Path: b.TempDir(), Scope: "global"}
	path := filepath.Join(root.Path, "history.jsonl")
	msgs := make([]provider.Message, count)
	for i := range msgs {
		msgs[i] = provider.Message{Role: provider.RoleUser, Content: "synthetic index prefix marker"}
		if i%2 == 1 {
			msgs[i].Role = provider.RoleAssistant
		}
	}
	session := &agent.Session{Messages: msgs}
	if err := session.SaveWithEphemeralWriter(path, nil); err != nil {
		b.Fatal(err)
	}
	oldState, ok := session.PersistedState(path)
	if !ok || !oldState.RevisionKnown {
		b.Fatal("missing prefix revision")
	}
	catalog, err := Open(ctx, Options{InMemory: true})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = catalog.Close(context.Background()) })
	if err := catalog.indexPath(ctx, root, path, 0, -1); err != nil {
		b.Fatal(err)
	}
	session.Add(provider.Message{Role: provider.RoleUser, Content: "unique appended phoenix marker"})
	if err := session.SaveWithEphemeralWriter(path, nil); err != nil {
		b.Fatal(err)
	}
	newState, ok := session.PersistedState(path)
	if !ok || !newState.RevisionKnown || newState.Revision != oldState.Revision+1 {
		b.Fatalf("invalid appended revision: %d -> %d", oldState.Revision, newState.Revision)
	}
	contentFingerprint := fileFingerprint(path)
	metaFingerprint := fileFingerprint(agent.BranchMetaPath(path))
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if i != 0 {
			b.StopTimer()
			if _, err := catalog.db.ExecContext(ctx, `DELETE FROM history_fts WHERE rowid IN
				(SELECT id FROM history_documents WHERE source_path=? AND message_index>=?)`, path, count); err != nil {
				b.Fatal(err)
			}
			if _, err := catalog.db.ExecContext(ctx, `DELETE FROM history_documents WHERE source_path=? AND message_index>=?`, path, count); err != nil {
				b.Fatal(err)
			}
			if _, err := catalog.db.ExecContext(ctx, `UPDATE history_sources SET content_revision=?,content_digest=?,
				message_count=?,indexed_message_count=? WHERE path=?`, oldState.Revision, oldState.DigestHex, count, count, path); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
		}
		handled, err := catalog.tryAppendPath(ctx, root, path, 0, count, count, oldState.Revision, newState.Revision,
			newState.DigestHex, contentFingerprint, metaFingerprint)
		if err != nil || !handled {
			b.Fatalf("append path handled=%t err=%v", handled, err)
		}
	}
	b.StopTimer()
	result, err := catalog.Search(ctx, SearchRequest{Query: "phoenix", Roots: []string{root.Path}})
	if err != nil || len(result.Items) != 1 || result.Items[0].MessageIndex != count {
		b.Fatalf("tail search result = %+v, err=%v", result, err)
	}
}
