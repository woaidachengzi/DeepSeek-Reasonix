package historycatalog

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func BenchmarkWarmSearchTenThousandSources(b *testing.B) {
	ctx := context.Background()
	catalog, err := Open(ctx, Options{InMemory: true})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = catalog.Close(context.Background()) })
	tx, err := catalog.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	for i := range 10_000 {
		path := fmt.Sprintf("/sessions/session-%05d.jsonl", i)
		if _, err := tx.Exec(`INSERT INTO history_sources(path,root,source,scope,workspace_root,health,content_digest,custom_title,topic_title)
			VALUES(?,?,?,?,?,'ok',?,?,?)`, path, "/sessions", "global", "global", "",
			strings.Repeat("ab", 32), "Investigate shared issue in the desktop client", "Desktop client diagnostics"); err != nil {
			b.Fatal(err)
		}
		result, err := tx.Exec(`INSERT INTO history_documents(source_path,message_index,part_index,role,kind,tool_name,token_count)
			VALUES(?,0,0,'user','user_text','',3)`, path)
		if err != nil {
			b.Fatal(err)
		}
		rowID, _ := result.LastInsertId()
		if _, err := tx.Exec(`INSERT INTO history_fts(rowid,terms) VALUES(?,?)`, rowID, fmt.Sprintf("shared marker item%d", i)); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	req := SearchRequest{Query: "shared marker", Roots: []string{"/sessions"}, Limit: 50}
	first, err := catalog.Search(ctx, req)
	if err != nil || len(first.Items) != req.Limit {
		b.Fatalf("initial search: %d items, %v", len(first.Items), err)
	}
	after := &SearchCursor{Rank: first.Items[0].Rank, SessionPath: "/sessions/session-04999.jsonl", RowID: 5000}
	b.Run("first", func(b *testing.B) { benchmarkSearchPage(b, catalog, req) })
	req.After = after
	b.Run("cursor", func(b *testing.B) { benchmarkSearchPage(b, catalog, req) })
}

func benchmarkSearchPage(b *testing.B, catalog *Catalog, req SearchRequest) {
	b.Helper()
	b.ReportAllocs()
	for range b.N {
		result, err := catalog.Search(context.Background(), req)
		if err != nil || len(result.Items) != req.Limit {
			b.Fatalf("search: %d items, %v", len(result.Items), err)
		}
	}
}
