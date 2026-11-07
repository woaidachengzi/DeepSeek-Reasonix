package agent

import (
	"context"
	"errors"
	"reasonix/internal/event"
	"reasonix/internal/provider"
	"reasonix/internal/tool"
	"strings"
	"testing"
)

func TestArtifactDeliveryRepairIsBoundedAndResetPerTurn(t *testing.T) {
	for _, repaired := range []bool{false, true} {
		t.Run(map[bool]string{false: "persistent-failure", true: "repaired"}[repaired], func(t *testing.T) {
			checked := 0
			p := &scriptedProvider{name: "fixture", turns: [][]provider.Chunk{
				{{Type: provider.ChunkText, Text: "![chart](missing.png)"}, {Type: provider.ChunkDone}},
				{{Type: provider.ChunkText, Text: "![chart](fixed.png)"}, {Type: provider.ChunkDone}},
			}}
			a := New(p, tool.NewRegistry(), NewSession("sys"), Options{FinalArtifactCheck: func(ctx context.Context, answer string) error {
				checked++
				if repaired && strings.Contains(answer, "fixed.png") {
					return nil
				}
				return errors.New("local image missing")
			}}, event.Discard)
			err := a.Run(withNoClosedLoop(t.Context()), "Show the chart")
			if (err == nil) != repaired || checked != 2 || p.call != 2 {
				t.Fatalf("repair=%v checks=%d calls=%d err=%v", repaired, checked, p.call, err)
			}
		})
	}
}
