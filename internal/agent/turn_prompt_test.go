package agent

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"reasonix/internal/config"
	"reasonix/internal/event"
	"reasonix/internal/provider"
	"reasonix/internal/tool"
)

const turnPromptTestReminder = "Complete the requested deliverable before offering follow-up work."

func turnPromptTestAgent(msgs []provider.Message, strict bool) *Agent {
	a := New(&sharedWindowTestProvider{shared: true}, tool.NewRegistry(), &Session{Messages: msgs}, Options{
		ContextWindow:             1_000_000,
		MaxOutputTokens:           4096,
		StrictAlternatingRoles:    strict,
		DefaultTurnPromptAddendum: turnPromptTestReminder,
	}, event.Discard)
	a.turn.userMessageID = "current-task"
	return a
}

func TestDefaultTurnPromptRespectsSystemPromptScope(t *testing.T) {
	for _, tc := range []struct {
		name   string
		system string
		want   bool
	}{
		{name: "default", system: config.DefaultSystemPrompt, want: true},
		{name: "default_with_workspace_context", system: config.DefaultSystemPrompt + "\n\nWorkspace fixture instructions.", want: true},
		{name: "official_persona", system: config.OfficialDeepSeekV4ProPersona + "\n\n" + config.DefaultSystemPrompt, want: true},
		{name: "custom", system: "Use a custom reporting format."},
		{name: "official_persona_custom", system: config.OfficialDeepSeekV4ProPersona + "\n\nUse a custom reporting format."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msgs := []provider.Message{
				{Role: provider.RoleSystem, Content: tc.system},
				{Role: provider.RoleUser, ID: "current-task", Origin: provider.MessageOriginUser, Content: "Inspect fixture data.", RawContent: "Inspect fixture data."},
			}
			before := append([]provider.Message(nil), msgs...)
			a := turnPromptTestAgent(msgs, false)
			request := a.samplingModelRequestMessages(msgs)
			if got := strings.Contains(request[1].Content, turnPromptTestReminder); got != tc.want {
				t.Fatalf("turn reminder present = %t, want %t", got, tc.want)
			}
			if request[0].Content != tc.system || len(request) != len(msgs) {
				t.Fatal("turn reminder changed the system prompt or inserted messages")
			}
			if !reflect.DeepEqual(msgs, before) {
				t.Fatal("request preparation changed canonical messages")
			}
		})
	}
}

func TestDefaultTurnPromptOnlyTargetsCurrentAuthoredMessageInLongHistory(t *testing.T) {
	msgs := []provider.Message{{Role: provider.RoleSystem, Content: config.DefaultSystemPrompt}}
	for i := range 300 {
		msgs = append(msgs,
			provider.Message{Role: provider.RoleUser, ID: fmt.Sprintf("old-user-%d", i), Origin: provider.MessageOriginUser, Content: strings.Repeat("Historical fixture observation. ", 8)},
			provider.Message{Role: provider.RoleAssistant, ID: fmt.Sprintf("old-answer-%d", i), Content: "Completed historical fixture."},
		)
	}
	current := len(msgs)
	msgs = append(msgs,
		provider.Message{Role: provider.RoleUser, ID: "current-task", Origin: provider.MessageOriginUser, Content: "<response-language>中文</response-language>\n\nInspect current fixture.", RawContent: "Inspect current fixture.", CreatedAt: 1234},
		provider.Message{Role: provider.RoleAssistant, ToolCalls: []provider.ToolCall{{ID: "fixture-call", Name: "fixture_tool", Arguments: "{}"}}},
		provider.Message{Role: provider.RoleTool, ToolCallID: "fixture-call", Name: "fixture_tool", Content: "Fixture data is available."},
		provider.Message{Role: provider.RoleUser, ID: "host-nudge", Origin: provider.MessageOriginHost, Content: "Continue checking fixture output."},
		provider.Message{Role: provider.RoleUser, ID: "user-steer", Origin: provider.MessageOriginUser, Content: midTurnSteerMessage("Keep the fixture labels readable."), RawContent: "Keep the fixture labels readable."},
	)
	before := append([]provider.Message(nil), msgs...)
	a := turnPromptTestAgent(msgs, false)
	var first []provider.Message
	for round := range 3 {
		request := a.samplingModelRequestMessages(msgs)
		if len(request) != len(msgs) {
			t.Fatalf("round %d: message count changed: %d -> %d", round, len(msgs), len(request))
		}
		for i, msg := range request {
			count := strings.Count(msg.Content, "<host-turn-instructions>")
			if i == current {
				if count != 1 || !strings.Contains(msg.Content, turnPromptTestReminder) || !strings.HasPrefix(msg.Content, before[i].Content) {
					t.Fatalf("round %d: current task lost its body or received %d reminders", round, count)
				}
			} else if count != 0 || msg.Content != before[i].Content {
				t.Fatalf("round %d: non-current message %d received the reminder or changed content", round, i)
			}
		}
		if first == nil {
			first = request
		} else if !reflect.DeepEqual(first, request) {
			t.Fatalf("round %d: repeated request preparation accumulated or changed the reminder", round)
		}
	}
	if !reflect.DeepEqual(msgs, before) || !reflect.DeepEqual(a.sess.conversation.Messages, before) {
		t.Fatal("repeated sampling rewrote canonical history or raw user text")
	}
}

func TestDefaultTurnPromptSkipsNonAuthoredOrUnidentifiedTargets(t *testing.T) {
	for _, tc := range []struct {
		name     string
		target   provider.Message
		turnID   string
		reminder string
	}{
		{name: "host", target: provider.Message{Role: provider.RoleUser, ID: "current-task", Origin: provider.MessageOriginHost, Content: "Host fixture continuation."}, turnID: "current-task", reminder: turnPromptTestReminder},
		{name: "steer", target: provider.Message{Role: provider.RoleUser, ID: "current-task", Origin: provider.MessageOriginUser, Content: midTurnSteerMessage("Inspect another fixture."), RawContent: "Inspect another fixture."}, turnID: "current-task", reminder: turnPromptTestReminder},
		{name: "assistant", target: provider.Message{Role: provider.RoleAssistant, ID: "current-task", Content: "Fixture response."}, turnID: "current-task", reminder: turnPromptTestReminder},
		{name: "empty_authored_body", target: provider.Message{Role: provider.RoleUser, ID: "current-task", Origin: provider.MessageOriginUser, Content: "   "}, turnID: "current-task", reminder: turnPromptTestReminder},
		{name: "missing_current_id", target: provider.Message{Role: provider.RoleUser, ID: "other-task", Origin: provider.MessageOriginUser, Content: "Fixture task."}, turnID: "current-task", reminder: turnPromptTestReminder},
		{name: "no_active_turn", target: provider.Message{Role: provider.RoleUser, ID: "current-task", Origin: provider.MessageOriginUser, Content: "Fixture task."}, reminder: turnPromptTestReminder},
		{name: "option_disabled", target: provider.Message{Role: provider.RoleUser, ID: "current-task", Origin: provider.MessageOriginUser, Content: "Fixture task."}, turnID: "current-task"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msgs := []provider.Message{{Role: provider.RoleSystem, Content: config.DefaultSystemPrompt}, tc.target}
			a := turnPromptTestAgent(msgs, false)
			a.turn.userMessageID = tc.turnID
			a.defaultTurnPromptAddendum = tc.reminder
			if got := a.withDefaultTurnPromptAddendum(msgs); !reflect.DeepEqual(got, msgs) {
				t.Fatal("turn reminder changed a disabled, missing, or non-authored target")
			}
		})
	}
	for _, msgs := range [][]provider.Message{nil, {{Role: provider.RoleUser, ID: "current-task", Content: "Fixture task."}}} {
		a := turnPromptTestAgent(msgs, false)
		if got := a.withDefaultTurnPromptAddendum(msgs); !reflect.DeepEqual(got, msgs) {
			t.Fatal("turn reminder applied without a leading default system prompt")
		}
	}
}

func TestDefaultTurnPromptPreservesLegacyProviderContentOverride(t *testing.T) {
	msgs := []provider.Message{
		{Role: provider.RoleSystem, Content: config.DefaultSystemPrompt},
		{Role: provider.RoleUser, ID: "current-task", Origin: provider.MessageOriginUser, Content: "Legacy display body.", RawContent: "Exact original fixture question.", ProviderContent: "<response-language>中文</response-language>\n\nProvider-visible fixture question."},
	}
	before := append([]provider.Message(nil), msgs...)
	a := turnPromptTestAgent(msgs, false)
	outbound := a.withDefaultTurnPromptAddendum(msgs)
	if outbound[1].Content != before[1].Content || outbound[1].RawContent != before[1].RawContent {
		t.Fatal("legacy display or raw content changed while constructing the provider override")
	}
	request := a.samplingModelRequestMessages(msgs)
	if !strings.HasPrefix(request[1].Content, before[1].ProviderContent) || strings.Count(request[1].Content, turnPromptTestReminder) != 1 {
		t.Fatal("legacy provider override swallowed the current-turn reminder")
	}
	if strings.Contains(request[1].Content, before[1].Content) || request[1].RawContent != "" || request[1].ProviderContent != "" || request[1].Origin != "" {
		t.Fatal("legacy display text or local metadata leaked into the provider request")
	}
	if !reflect.DeepEqual(msgs, before) {
		t.Fatal("legacy canonical provider override or raw content was mutated")
	}
}

func TestDefaultTurnPromptIsAttachedBeforeUserRoleCoalescing(t *testing.T) {
	msgs := []provider.Message{
		{Role: provider.RoleSystem, Content: config.DefaultSystemPrompt},
		{Role: provider.RoleUser, ID: "older-task", Origin: provider.MessageOriginUser, Content: "Earlier fixture task."},
		{Role: provider.RoleUser, ID: "current-task", Origin: provider.MessageOriginUser, Content: "Current fixture task."},
		{Role: provider.RoleUser, ID: "host-nudge", Origin: provider.MessageOriginHost, Content: "Host fixture continuation."},
	}
	before := append([]provider.Message(nil), msgs...)
	a := turnPromptTestAgent(msgs, true)
	request := a.samplingModelRequestMessages(msgs)
	if len(request) != 2 || request[1].ID != "older-task" {
		t.Fatalf("fixture did not exercise the merged role run: %+v", request)
	}
	body := request[1].Content
	currentAt := strings.Index(body, "Current fixture task.")
	reminderAt := strings.Index(body, "<host-turn-instructions>")
	hostAt := strings.Index(body, "Host fixture continuation.")
	if currentAt < 0 || reminderAt <= currentAt || hostAt <= reminderAt || strings.Count(body, turnPromptTestReminder) != 1 {
		t.Fatal("coalescing lost the current message identity before attaching its reminder")
	}
	if !reflect.DeepEqual(msgs, before) {
		t.Fatal("role projection rewrote the canonical user run")
	}
}

func TestDefaultTurnPromptStaysOutOfCompaction(t *testing.T) {
	msgs := []provider.Message{
		{Role: provider.RoleSystem, Content: config.DefaultSystemPrompt},
		{Role: provider.RoleUser, ID: "current-task", Origin: provider.MessageOriginUser, Content: "Inspect the current fixture."},
	}
	a := turnPromptTestAgent(msgs, false)
	if sampling := a.samplingModelRequestMessages(msgs); !strings.Contains(sampling[1].Content, turnPromptTestReminder) {
		t.Fatal("fixture failed to include the sampling reminder")
	}
	for _, request := range [][]provider.Message{a.normalizeModelRequestMessages(msgs), a.summaryRequest(msgs, "Preserve fixture facts.").Messages} {
		for _, msg := range request {
			if strings.Contains(msg.Content, turnPromptTestReminder) || strings.Contains(msg.Content, "<host-turn-instructions>") {
				t.Fatal("sampling-only host instructions entered the compaction request")
			}
		}
	}
}

func TestDefaultTurnPromptEstimateMatchesPreparedSamplingRequest(t *testing.T) {
	msgs := []provider.Message{
		{Role: provider.RoleSystem, Content: config.DefaultSystemPrompt},
		{Role: provider.RoleUser, ID: "current-task", Origin: provider.MessageOriginUser, Content: "Inspect fixture 中文."},
	}
	a := turnPromptTestAgent(msgs, false)
	a.svc.tools.Add(bigSchemaTool{})
	visible := a.modelVisibleMessages()
	estimated := a.estimatedVisibleRequestTokens(visible)
	prepared, err := a.prepareSamplingRequest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := a.estimatedRequestTokens(prepared.req); got != estimated {
		t.Fatalf("preflight estimate = %d, final sampling request estimate = %d", estimated, got)
	}
	if !strings.Contains(prepared.req.Messages[1].Content, turnPromptTestReminder) {
		t.Fatal("final sampling request omitted the reminder")
	}
	withoutReminder := prepared.req
	withoutReminder.Messages = a.normalizeModelRequestMessages(visible)
	if got := a.estimatedRequestTokens(withoutReminder); estimated <= got {
		t.Fatalf("preflight did not count the reminder: with=%d without=%d", estimated, got)
	}
	if p := a.svc.prov.(*sharedWindowTestProvider); p.calls != 0 {
		t.Fatal("preparing a small fixture unexpectedly invoked the provider")
	}
}

func TestDefaultTurnPromptRunUsesNewestUserIdentityWithoutPersistingReminder(t *testing.T) {
	p := &userInputCaptureProvider{}
	sess := NewSession(config.DefaultSystemPrompt)
	a := New(p, tool.NewRegistry(), sess, Options{DefaultTurnPromptAddendum: turnPromptTestReminder}, event.Discard)
	for _, input := range []string{"Hello fixture one.", "Hello fixture two."} {
		if err := a.Run(withNoClosedLoop(t.Context()), input); err != nil {
			t.Fatal(err)
		}
		reminders := 0
		for _, msg := range p.request.Messages {
			if strings.Contains(msg.Content, turnPromptTestReminder) {
				reminders++
				if msg.Role != provider.RoleUser || !strings.HasPrefix(msg.Content, input) || strings.Count(msg.Content, "<host-turn-instructions>") != 1 {
					t.Fatal("Run attached its reminder to another turn or repeated it")
				}
			}
		}
		if reminders != 1 {
			t.Fatalf("Run sent %d reminded messages, want exactly the current user", reminders)
		}
		for _, msg := range sess.Snapshot() {
			if strings.Contains(msg.Content, "<host-turn-instructions>") || strings.Contains(msg.RawContent, turnPromptTestReminder) || strings.Contains(msg.ProviderContent, turnPromptTestReminder) {
				t.Fatal("Run persisted an ephemeral turn reminder")
			}
		}
	}
}

func TestDefaultTurnPromptDoesNotExposeTrailingLocalExecutionPolicy(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("provider_override_%t", legacy), func(t *testing.T) {
			body := "Inspect current fixture.\n\n<execution-policy>private-local-policy-fixture</execution-policy>"
			msg := provider.Message{Role: provider.RoleUser, ID: "current-task", Origin: provider.MessageOriginUser, Content: body, RawContent: "Inspect current fixture."}
			if legacy {
				msg.Content = "Display fixture."
				msg.ProviderContent = body
			}
			msgs := []provider.Message{{Role: provider.RoleSystem, Content: config.DefaultSystemPrompt}, msg}
			a := turnPromptTestAgent(msgs, false)
			request := a.samplingModelRequestMessages(msgs)
			if strings.Contains(request[1].Content, "execution-policy") || strings.Contains(request[1].Content, "private-local-policy-fixture") || !strings.Contains(request[1].Content, turnPromptTestReminder) {
				t.Fatal("sampling reminder exposed a local execution policy or was dropped")
			}
			if !reflect.DeepEqual(msgs[1], msg) {
				t.Fatal("canonical local policy changed")
			}
		})
	}
}
