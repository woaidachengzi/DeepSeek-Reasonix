package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appconfig "reasonix/internal/config"
	"reasonix/internal/desktopbridge"
	"reasonix/internal/provider"
)

func TestDesktopChartPolicyReachesModelWithoutChangingSavedPrompt(t *testing.T) {
	const marker = "Desktop chart output:"
	const question = "Analyze this time series."
	profile := t.TempDir()
	t.Setenv("REASONIX_HOME", profile)
	t.Setenv("REASONIX_STATE_HOME", profile)
	t.Setenv("REASONIX_CACHE_HOME", t.TempDir())
	t.Setenv("REASONIX_CREDENTIALS_STORE", "file")
	t.Setenv("REASONIX_CHART_TEST_KEY", "fixture")

	type deliveredPrompt struct{ system, user string }
	requests := make(chan deliveredPrompt, 1)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []provider.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		if messages := payload.Messages; len(messages) > 1 && messages[0].Role == provider.RoleSystem && strings.HasPrefix(messages[len(messages)-1].Content, question) {
			select {
			case requests <- deliveredPrompt{messages[0].Content, messages[len(messages)-1].Content}:
			default:
				http.Error(w, "unexpected repeat of fixture request", http.StatusBadRequest)
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"fixture reply\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer model.Close()

	config := fmt.Sprintf(`default_model = "fixture/chat"
[environment]
enabled = false
[[providers]]
name = "fixture"
kind = "openai"
base_url = %q
api_key_env = "REASONIX_CHART_TEST_KEY"
models = ["chat"]
default = "chat"
no_proxy = true
`, model.URL+"/v1")
	if err := os.WriteFile(appconfig.UserConfigPath(), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(t *testing.T, workspace, id, wantBase string, wantCount int, resumed bool) {
		t.Helper()
		raw, err := newControllerFactory(nil).Open(t.Context(), desktopbridge.OpenRequest{SessionID: id, WorkspaceRoot: workspace})
		if err != nil {
			t.Fatal(err)
		}
		runtime := raw.(*controllerRuntime)
		defer func() {
			if err := runtime.Shutdown(); err != nil {
				t.Error(err)
			}
		}()
		history := runtime.controller.History()
		if len(history) == 0 || resumed && len(history) < 3 {
			t.Fatalf("session has %d messages before the turn (resumed=%v)", len(history), resumed)
		}
		before := history[0]
		if before.Role != provider.RoleSystem || !strings.HasPrefix(before.Content, wantBase) || strings.Contains(before.Content, marker) {
			t.Fatalf("unexpected transcript system prompt before request: %q", before.Content)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if err := runtime.controller.Run(ctx, question); err != nil {
			t.Fatal(err)
		}
		select {
		case prompt := <-requests:
			if !strings.HasPrefix(prompt.system, wantBase) || strings.Count(prompt.system, marker) != wantCount {
				t.Fatalf("unexpected provider system prompt: %q", prompt.system)
			}
			if wantCount == 1 && !strings.Contains(prompt.system, desktopChartOutputPolicy) {
				t.Fatal("model request omitted part of the desktop chart delivery policy")
			}
			if strings.Count(prompt.user, "<host-turn-instructions>") != wantCount ||
				(wantCount == 1 && !strings.Contains(prompt.user, desktopChartTurnReminder)) {
				t.Fatal("model request did not apply the current-turn delivery reminder correctly")
			}
		default:
			t.Fatal("model received no matching request")
		}
		if after := runtime.controller.History()[0]; after.ID != before.ID || after.Content != before.Content {
			t.Fatal("model request changed the transcript's system prompt")
		}
		for _, message := range runtime.controller.History() {
			if strings.Contains(message.Content, "<host-turn-instructions>") || strings.Contains(message.ProviderContent, "<host-turn-instructions>") {
				t.Fatal("request-only delivery reminder was persisted in the transcript")
			}
		}
	}

	workspace := t.TempDir()
	t.Run("fresh default", func(t *testing.T) { run(t, workspace, "chart-default", appconfig.DefaultSystemPrompt, 1, false) })
	t.Run("resumed default", func(t *testing.T) { run(t, workspace, "chart-default", appconfig.DefaultSystemPrompt, 1, true) })
	const custom = "Explicit custom desktop prompt."
	projectConfig := filepath.Join(workspace, "reasonix.toml")
	if err := os.WriteFile(projectConfig, []byte(fmt.Sprintf("[agent]\nsystem_prompt = %q\n", custom)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("fresh custom", func(t *testing.T) { run(t, workspace, "chart-custom", custom, 0, false) })
	if err := os.Remove(projectConfig); err != nil {
		t.Fatal(err)
	}
	t.Run("resumed custom with default config", func(t *testing.T) { run(t, workspace, "chart-custom", custom, 0, true) })
}
