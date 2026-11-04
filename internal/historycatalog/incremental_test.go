package historycatalog

import (
	"context"
	"path/filepath"
	"testing"

	"reasonix/internal/agent"
	"reasonix/internal/provider"
	"reasonix/internal/store"
)

func TestAppendWithStaleDisplayIdentityFallsBack(t *testing.T) {
	ctx := t.Context()
	root := Root{Path: t.TempDir(), Scope: "global"}
	path := filepath.Join(root.Path, "history.jsonl")
	session := agent.NewSession("")
	session.Add(provider.Message{Role: provider.RoleUser, Content: "original prefix"})
	if err := session.SaveWithEphemeralWriter(path, nil); err != nil {
		t.Fatal(err)
	}
	oldState, ok := session.PersistedState(path)
	if !ok || !oldState.RevisionKnown {
		t.Fatal("missing prefix revision")
	}
	catalog, err := Open(ctx, Options{InMemory: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Close(context.Background()) })
	if err := catalog.indexPath(ctx, root, path, 0, -1); err != nil {
		t.Fatal(err)
	}
	session.Add(provider.Message{Role: provider.RoleAssistant, Content: "new phoenix marker"})
	if err := session.SaveWithEphemeralWriter(path, nil); err != nil {
		t.Fatal(err)
	}
	state, ok := session.PersistedState(path)
	if !ok || state.Revision != oldState.Revision+1 {
		t.Fatal("missing appended revision")
	}
	indexPath := store.SessionDisplayIndex(path)
	index, err := agent.LoadSessionDisplayIndex(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	// Valid offsets, transcript size, and revision are insufficient if the
	// sidecar is not for the content generation named in the ledger.
	index.ContentDigest = oldState.DigestHex
	if err := agent.WriteSessionDisplayIndex(indexPath, index); err != nil {
		t.Fatal(err)
	}
	request := SearchRequest{Query: "phoenix", Roots: []string{root.Path}}
	handled, err := catalog.tryAppendPath(ctx, root, path, 0, 1, 1, oldState.Revision, state.Revision,
		state.DigestHex, fileFingerprint(path), fileFingerprint(agent.BranchMetaPath(path)))
	if err != nil || handled {
		t.Fatalf("stale index handled=%t err=%v", handled, err)
	}
	if result, err := catalog.Search(ctx, request); err != nil || len(result.Items) != 0 {
		t.Fatalf("stale sidecar contributed a tail: %+v, err=%v", result, err)
	}
	if err := catalog.indexPath(ctx, root, path, 0, 1); err != nil {
		t.Fatal(err)
	}
	result, err := catalog.Search(ctx, request)
	if err != nil || len(result.Items) != 1 || result.Items[0].MessageIndex != 1 {
		t.Fatalf("fallback tail result = %+v, err=%v", result, err)
	}
}
