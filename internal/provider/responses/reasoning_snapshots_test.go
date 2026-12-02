package responses

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"reasonix/internal/provider"
)

func TestStatelessResponsesReplaysSummaryPartsUnderOriginalItemIDs(t *testing.T) {
	bodies := make(chan map[string]json.RawMessage, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		bodies <- body
		writeEvents(w,
			`{"type":"response.reasoning_summary_text.delta","item_id":"rs_first","summary_index":0,"delta":"First "}`,
			`{"type":"response.reasoning_summary_text.delta","item_id":"rs_first","summary_index":0,"delta":"part. "}`,
			`{"type":"response.reasoning_summary_text.done","item_id":"rs_first","summary_index":0,"text":"First part. "}`,
			`{"type":"response.reasoning_summary_text.delta","item_id":"rs_first","summary_index":1,"delta":""}`,
			`{"type":"response.reasoning_summary_text.done","item_id":"rs_first","summary_index":1,"text":"Second part."}`,
			`{"type":"response.reasoning_summary_text.delta","item_id":"rs_second","summary_index":0,"delta":"Preview."}`,
			`{"type":"response.completed","response":{"id":"resp_1","output":[{"type":"reasoning","id":"rs_second","status":"completed","summary":[{"type":"summary_text","text":"Complete snapshot."}],"encrypted_content":"opaque-final"}]}}`,
		)
	}))
	defer server.Close()
	p := New(Config{Name: "compatible", APIKey: "key", BaseURL: server.URL, Model: "reasoner", Mode: "stateless"})
	messages := []provider.Message{{Role: provider.RoleUser, Content: "hi"}}
	assistant := provider.Message{Role: provider.RoleAssistant}
	for _, chunk := range collect(t, p, provider.Request{Messages: messages}) {
		switch chunk.Type {
		case provider.ChunkReasoning:
			assistant.ReasoningContent += chunk.Text
		case provider.ChunkResponsesItem:
			assistant.ResponsesItems = append(assistant.ResponsesItems, chunk.ResponsesItem)
		}
	}
	<-bodies
	if assistant.ReasoningContent != "First part. Second part.Preview." {
		t.Fatalf("visible reasoning = %q", assistant.ReasoningContent)
	}
	messages = append(messages, assistant, provider.Message{Role: provider.RoleUser, Content: "continue"})
	collect(t, p, provider.Request{Messages: messages})
	body := <-bodies
	if body["previous_response_id"] != nil {
		t.Fatal("stateless request used a previous response ID")
	}
	type summaryItem struct {
		Type, ID         string
		EncryptedContent string `json:"encrypted_content"`
		Summary          []struct{ Type, Text string }
	}
	var items []summaryItem
	if err := json.Unmarshal(body["input"], &items); err != nil {
		t.Fatal(err)
	}
	var ids []string
	var summaries [][]string
	for _, item := range items {
		if item.Type != "reasoning" {
			continue
		}
		ids = append(ids, item.ID)
		var parts []string
		for _, part := range item.Summary {
			if part.Type != "summary_text" {
				t.Fatalf("unexpected summary part type %q", part.Type)
			}
			parts = append(parts, part.Text)
		}
		summaries = append(summaries, parts)
		if item.ID == "rs_second" && item.EncryptedContent != "opaque-final" {
			t.Fatalf("terminal opaque reasoning was lost: %+v", item)
		}
	}
	if !reflect.DeepEqual(ids, []string{"rs_first", "rs_second"}) ||
		!reflect.DeepEqual(summaries, [][]string{{"First part. ", "Second part."}, {"Complete snapshot."}}) {
		t.Fatalf("wrong reasoning groups in replay: %s", body["input"])
	}
}

func TestTerminalReasoningSnapshotReplacesEarlierOpaqueItem(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeEvents(w,
			`{"type":"response.output_item.done","item":{"id":"rs_1","type":"reasoning","status":"completed","summary":[]}}`,
			`{"type":"response.completed","response":{"id":"resp_1","output":[{"id":"rs_1","type":"reasoning","status":"completed","summary":[],"encrypted_content":"opaque-final"}],"usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}}}`,
		)
	}))
	defer server.Close()
	chunks := collect(t, New(Config{Name: "compatible", APIKey: "key", BaseURL: server.URL, Model: "reasoner", Mode: "stateless"}), provider.Request{Messages: []provider.Message{{Role: provider.RoleUser, Content: "hi"}}})
	var items []json.RawMessage
	for _, chunk := range chunks {
		if chunk.Type == provider.ChunkResponsesItem {
			items = append(items, chunk.ResponsesItem)
		}
	}
	if len(items) != 1 || !strings.Contains(string(items[0]), "opaque-final") {
		t.Fatalf("terminal items=%s", items)
	}
	input := messagesToInput([]provider.Message{{Role: provider.RoleAssistant, ReasoningContent: "legacy summary", ResponsesItems: items}}, false, false, true)
	raw, _ := json.Marshal(input)
	if strings.Count(string(raw), `"type":"reasoning"`) != 1 || !strings.Contains(string(raw), "opaque-final") || strings.Contains(string(raw), "legacy summary") {
		t.Fatalf("replay=%s", raw)
	}
}

func TestDeepSeekPlainReasoningItemRemainsUnmodified(t *testing.T) {
	raw := json.RawMessage(`{"id":"rs_1","type":"reasoning","status":"completed","content":[{"type":"reasoning_text","text":"original"}]}`)
	input := messagesToInput([]provider.Message{{Role: provider.RoleAssistant, ResponsesItems: []json.RawMessage{raw}}}, false, false, false)
	encoded, _ := json.Marshal(input[0])
	var got, want any
	_ = json.Unmarshal(encoded, &got)
	_ = json.Unmarshal(raw, &want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got=%s want=%s", encoded, raw)
	}
}
