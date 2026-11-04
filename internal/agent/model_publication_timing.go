package agent

import (
	"context"
	"strings"
	"time"

	"reasonix/internal/event"
	"reasonix/internal/provider"
)

// Place this observer outside speculative buffering: decoded output from a
// discarded attempt must not look like output forwarded to the frontend.
func modelPublicationSink(ctx context.Context, attemptID string, sink event.Sink) event.Sink {
	record := provider.ModelPublicationTiming(ctx, attemptID)
	if record == nil {
		return sink
	}
	var sawOutput, sawText bool
	return event.FuncSink(func(e event.Event) {
		var stage, kind string
		if !sawText && e.Kind == event.Text && strings.TrimSpace(e.Text) != "" {
			stage, kind = "first_published_output", "text"
			if sawOutput {
				stage = "first_published_text"
			}
			sawText = true
		} else if !sawOutput && e.Kind == event.Reasoning && strings.TrimSpace(e.Text) != "" {
			stage, kind = "first_published_output", "reasoning"
		}
		if stage == "" {
			sink.Emit(e)
			return
		}
		sawOutput = true
		at := time.Now()
		sink.Emit(e)
		record(stage, kind, at)
	})
}
