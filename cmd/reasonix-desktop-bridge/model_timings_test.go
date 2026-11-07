package main

import (
	"reasonix/internal/provider"
	"sync"
	"testing"
)

func TestModelTimingBufferBoundedAndIndependent(t *testing.T) {
	var b, other modelTimingBuffer
	var group sync.WaitGroup
	for range 4 {
		group.Go(func() {
			for range 100 {
				b.add(provider.ModelTiming{Stage: "http_attempt", ElapsedUS: 42})
			}
		})
	}
	group.Wait()
	rows := b.snapshot()
	if len(rows) != modelTimingLimit || len(other.snapshot()) != 0 {
		t.Fatal("unbounded or shared buffer")
	}
	rows[0].Stage = "changed"
	if b.snapshot()[0].Stage != "http_attempt" {
		t.Fatal("snapshot aliases mutable buffer")
	}
}
