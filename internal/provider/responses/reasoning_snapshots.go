package responses

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"reasonix/internal/provider"
)

type reasoningPartKey struct {
	id      string
	index   int
	summary bool
}

func (ev sseEvent) reasoningPartKey() reasoningPartKey {
	key := reasoningPartKey{id: ev.ItemID, index: ev.ContentIndex, summary: strings.HasPrefix(ev.Type, "response.reasoning_summary_text.")}
	if key.summary && ev.SummaryIndex != nil {
		key.index = *ev.SummaryIndex
	}
	return key
}

type responseReasoningPart struct {
	deltas strings.Builder
	final  string
}

type responseReasoningItem struct {
	id    string
	raw   json.RawMessage
	parts map[int]*responseReasoningPart
}

type responseReasoningSnapshots struct {
	order []*responseReasoningItem
	byID  map[string]*responseReasoningItem
	items []json.RawMessage
}

func (s *responseReasoningSnapshots) item(id string) *responseReasoningItem {
	if item := s.byID[id]; item != nil {
		return item
	}
	item := &responseReasoningItem{id: id}
	s.order = append(s.order, item)
	if id != "" {
		if s.byID == nil {
			s.byID = make(map[string]*responseReasoningItem)
		}
		s.byID[id] = item
	}
	return item
}

func (s *responseReasoningSnapshots) captureItem(item sseItem) {
	if item.Type != "reasoning" {
		return
	}
	snapshot := s.item(item.ID)
	if snapshot.raw == nil || provider.IsReplayableResponsesReasoning(item.Raw) {
		snapshot.raw = item.Raw
	}
}

func (s *responseReasoningSnapshots) capture(ev sseEvent) {
	switch ev.Type {
	case "response.output_item.added":
		if ev.Item != nil && ev.Item.Type == "reasoning" && ev.Item.ID != "" {
			s.item(ev.Item.ID)
		}
	case "response.output_item.done":
		if ev.Item != nil {
			s.captureItem(*ev.Item)
		}
	case "response.completed":
		if ev.Response != nil {
			for _, raw := range ev.Response.Output {
				var item sseItem
				if json.Unmarshal(raw, &item) == nil {
					s.captureItem(item)
				}
			}
		}
	case "response.reasoning_summary_text.delta", "response.reasoning_summary_text.done":
		key := ev.reasoningPartKey()
		if key.id == "" || key.index < 0 {
			return
		}
		item := s.item(key.id)
		if item.parts == nil {
			item.parts = make(map[int]*responseReasoningPart)
		}
		part := item.parts[key.index]
		if part == nil {
			part = &responseReasoningPart{}
			item.parts[key.index] = part
		}
		part.deltas.WriteString(ev.Delta)
		if ev.Text != "" {
			part.final = ev.Text
		}
	}
}

func (s *responseReasoningSnapshots) finish(allowSummaryFallback bool) {
	for _, item := range s.order {
		raw := item.raw
		if allowSummaryFallback && len(item.parts) > 0 {
			raw = item.withMissingSummary()
		}
		if provider.IsReplayableResponsesReasoning(raw) {
			s.items = append(s.items, raw)
		}
	}
}

// Complete snapshots take precedence. Some gateways deliver the summary parts
// only in SSE events; keep those parts together under the ID they arrived with.
func (i *responseReasoningItem) withMissingSummary() json.RawMessage {
	fields := make(map[string]json.RawMessage)
	if len(i.raw) != 0 {
		if json.Unmarshal(i.raw, &fields) != nil {
			return i.raw
		}
		var summary []json.RawMessage
		if raw := fields["summary"]; len(raw) != 0 && (json.Unmarshal(raw, &summary) != nil || len(summary) > 0) {
			return i.raw
		}
	} else {
		fields["type"] = json.RawMessage(`"reasoning"`)
		fields["id"], _ = json.Marshal(i.id)
	}
	parts := make([]map[string]string, 0, len(i.parts))
	for _, index := range slices.Sorted(maps.Keys(i.parts)) {
		part := i.parts[index]
		text := part.final
		if text == "" {
			text = part.deltas.String()
		}
		if text != "" {
			parts = append(parts, map[string]string{"type": "summary_text", "text": text})
		}
	}
	if len(parts) == 0 {
		return i.raw
	}
	fields["summary"], _ = json.Marshal(parts)
	raw, err := json.Marshal(fields)
	if err != nil {
		return i.raw
	}
	return raw
}
func (s *responseReasoningSnapshots) emit(ctx context.Context, out chan<- provider.Chunk) bool {
	for _, item := range s.items {
		if !sendChunk(ctx, out, provider.Chunk{Type: provider.ChunkResponsesItem, ResponsesItem: item}) {
			return false
		}
	}
	return true
}
func (s *responseReasoningSnapshots) metadata() (string, string) {
	var item sseItem
	_ = json.Unmarshal(s.items[len(s.items)-1], &item)
	return item.ID, item.Status
}
func appendReasoningItems(input []map[string]any, items []json.RawMessage) ([]map[string]any, bool) {
	found := false
	for _, raw := range items {
		if provider.IsReplayableResponsesReasoning(raw) {
			var item map[string]any
			if json.Unmarshal(raw, &item) == nil {
				input = append(input, item)
				found = true
			}
		}
	}
	return input, found
}

func terminalResponseID(event sseEvent) string {
	if event.Type == "response.completed" && event.Response != nil {
		return event.Response.ID
	}
	return ""
}
func emitTerminalResponseUsage(ctx context.Context, out chan<- provider.Chunk, event sseEvent) bool {
	if event.Response != nil {

		usage := usageFromResponse(event.Response)
		provider.ApplyRequestAttemptCount(ctx, usage)
		if event.Type == "response.incomplete" {
			switch event.Response.IncompleteDetails.Reason {
			case "max_output_tokens":
				usage.FinishReason = "length"
			case "content_filter":
				usage.FinishReason = "content_filter"
			default:
				usage.FinishReason = "incomplete"
			}
		} else if event.Type == "response.completed" && usage.FinishReason == "" {
			// A completed response finished normally (stop). Preserve any
			// vendor-specific reason already set by usageFromResponse.
			usage.FinishReason = "stop"
		}
		// Preserve a terminal finish reason even when the provider reports zero
		// usage, so reasoning-only completion is not mistaken for an empty reply.
		if usage.TotalTokens > 0 || usage.FinishReason != "" {

			if !sendChunk(ctx, out, provider.Chunk{Type: provider.ChunkUsage, Usage: usage}) {
				return false
			}
		}
	}

	return true
}
