package agent

import (
	"slices"
	"testing"

	"reasonix/internal/event"
	"reasonix/internal/provider"
)

func TestModelPublicationTimingAfterDeferredOutput(t *testing.T) {
	var rows []provider.ModelTiming
	var delivered []event.Event
	var order []string
	ctx := provider.WithModelTimingRound(provider.WithModelTimingObserver(t.Context(), func(sample provider.ModelTiming) {
		rows = append(rows, sample)
		order = append(order, sample.Stage)
	}))
	outer := event.FuncSink(func(e event.Event) {
		delivered = append(delivered, e)
		order = append(order, e.Text)
	})
	discarded := newReasoningAwareStreamSink(modelPublicationSink(ctx, "discarded", outer))
	discarded.Emit(event.Event{Kind: event.Text, Text: "unadopted"})
	discarded.Discard()
	if len(rows) != 0 || len(delivered) != 0 {
		t.Fatalf("discarded output escaped: rows=%+v events=%+v", rows, delivered)
	}
	adopted := newReasoningAwareStreamSink(modelPublicationSink(ctx, "adopted", outer))
	adopted.Emit(event.Event{Kind: event.Text, Text: "answer"})
	adopted.Emit(event.Event{Kind: event.Reasoning, Text: " "})
	if len(rows) != 0 || len(delivered) != 1 {
		t.Fatalf("private or blank output counted: rows=%+v events=%+v", rows, delivered)
	}
	adopted.Emit(event.Event{Kind: event.Reasoning, Text: "reasoning"})
	adopted.Emit(event.Event{Kind: event.Text, Text: "continued"})
	adopted.Flush()
	if want := []string{" ", "reasoning", "first_published_output", "answer", "first_published_text", "continued"}; !slices.Equal(order, want) {
		t.Fatalf("delivery and timing order = %v, want %v", order, want)
	}
	if len(rows) != 2 || rows[0].OutputKind != "reasoning" || rows[1].OutputKind != "text" {
		t.Fatalf("unexpected output milestones: %+v", rows)
	}
	for _, row := range rows {
		if row.SamplingAttempt != "adopted" || row.Round == 0 || row.RoundAtUS == nil || row.ElapsedUS != *row.RoundAtUS {
			t.Fatalf("unjoinable timing: %+v", row)
		}
	}
	if rows[1].Round != rows[0].Round || rows[1].ElapsedUS < rows[0].ElapsedUS {
		t.Fatalf("inconsistent round timeline: %+v", rows)
	}
}
