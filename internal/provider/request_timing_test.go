package provider_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"reasonix/internal/provider"
	"reasonix/internal/provider/anthropic"
	"reasonix/internal/provider/openai"
	"reasonix/internal/provider/responses"
)

type modelTimingCollector struct {
	mu   sync.Mutex
	rows []provider.ModelTiming
}

func TestModelTimingFileEnvironment(t *testing.T) {
	const childFlag = "REASONIX_TEST_MODEL_TIMING_FILE_CHILD"
	if os.Getenv(childFlag) == "1" {
		ctx := provider.WithModelTimingRound(t.Context())
		if finish := provider.BeginModelContextTiming(ctx); finish != nil {
			finish(nil)
		} else {
			t.Fatal("diagnostic file was not enabled")
		}
		return
	}
	path := filepath.Join(t.TempDir(), "timing.jsonl")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestModelTimingFileEnvironment$")
	cmd.Env = append(os.Environ(), childFlag+"=1", "REASONIX_MODEL_TIMING_FILE="+path)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("diagnostic child: %v\n%s", err, output)
	}
	var row struct {
		TS  int64 `json:"ts"`
		PID int   `json:"pid"`
		provider.ModelTiming
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &row) != nil || row.TS == 0 || row.PID != cmd.Process.Pid || row.Stage != "agent_prepare" || row.Round == 0 {
		t.Fatalf("unexpected diagnostic file: %s (%v)", data, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("timing log is readable by other users: %s", info.Mode())
	}
}

func (c *modelTimingCollector) add(row provider.ModelTiming) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rows = append(c.rows, row)
}

func (c *modelTimingCollector) snapshot() []provider.ModelTiming {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]provider.ModelTiming(nil), c.rows...)
}

func TestNativeModelTimingSeparatesHeadersRetryAndFirstMeaningfulDelta(t *testing.T) {
	for _, tc := range []struct {
		adapter, empty, delta, end, outputKind string
		retry                                  bool
	}{
		{"openai", `{"choices":[{"delta":{"content":" "}}]}`, `{"choices":[{"delta":{"content":"private-output"}}]}`, "[DONE]", "text", true},
		{"openai", `{"choices":[{"delta":{"content":" "}}]}`, `{"choices":[{"delta":{"reasoning_content":"private-output"}}]}`, "[DONE]", "reasoning", false},
		{"anthropic", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" "}}`, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"private-output"}}`, `{"type":"message_stop"}`, "text", false},
		{"responses", `{"type":"response.output_text.delta","delta":""}`, `{"type":"response.output_text.delta","delta":"private-output"}`, `{"type":"response.completed","response":{"id":"private-response-id"}}`, "text", false},
	} {
		t.Run(tc.adapter+"/"+tc.outputKind, func(t *testing.T) {
			var requests atomic.Int32
			var actualBodyBytes atomic.Int64
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				size, _ := io.Copy(io.Discard, r.Body)
				actualBodyBytes.Store(size)
				if requests.Add(1) == 1 && tc.retry {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, `{"error":"private-provider-error"}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, ": keepalive\n\ndata: %s\n\n", tc.empty)
				if tc.adapter == "openai" {
					// OpenAI can hold whitespace in its thinking splitter. A
					// subsequent usage event proves it parsed the empty delta.
					_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"total_tokens\":1}}\n\n")
				}
				w.(http.Flusher).Flush()
				select {
				case <-release:
					_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\n", tc.delta, tc.end)
				case <-r.Context().Done():
				}
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var collector modelTimingCollector
			ctx = provider.WithModelTimingObserver(ctx, collector.add)
			ctx = provider.WithModelTimingRound(ctx)
			finish := provider.BeginModelContextTiming(ctx)
			finish(nil)
			ctx = provider.WithModelTimingAttempt(ctx, "sa-fixture")
			cfg := provider.Config{Name: "private-provider", BaseURL: srv.URL, Model: "private-model", APIKey: "private-key"}
			var p provider.Provider
			var err error
			switch tc.adapter {
			case "openai":
				p, err = openai.New(cfg)
			case "anthropic":
				p, err = anthropic.New(cfg)
			case "responses":
				p = responses.New(responses.Config{BaseURL: cfg.BaseURL, Model: cfg.Model, APIKey: cfg.APIKey})
			}
			if err != nil {
				t.Fatal(err)
			}
			ch, err := p.Stream(ctx, provider.Request{Messages: []provider.Message{{Role: provider.RoleUser, Content: "private-prompt"}}})
			if err != nil {
				t.Fatal(err)
			}
			// Ensure the decoded empty delta has actually reached the client
			// before checking that it did not start the first-output clock.
			for {
				select {
				case chunk, ok := <-ch:
					if !ok || (chunk.Type != provider.ChunkText && (tc.adapter != "openai" || chunk.Type != provider.ChunkUsage)) || strings.TrimSpace(chunk.Text) != "" {
						t.Fatalf("initial decoded chunk = %+v, open = %v", chunk, ok)
					}
					if tc.adapter == "openai" && chunk.Type != provider.ChunkUsage {
						continue
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				break
			}
			for _, row := range collector.snapshot() {
				if row.Stage == "first_output" {
					t.Fatalf("empty delta recorded as first output: %+v", row)
				}
			}
			time.Sleep(12 * time.Millisecond)
			close(release)
			for chunk := range ch {
				if chunk.Type == provider.ChunkError {
					t.Fatal(chunk.Err)
				}
			}
			rows := collector.snapshot()
			want := []string{"agent_prepare", "wire_prepare", "http_attempt", "first_output", "stream_end"}
			if tc.retry {
				want = []string{"agent_prepare", "wire_prepare", "http_attempt", "http_error_body", "http_retry_wait", "http_attempt", "first_output", "stream_end"}
			}
			if len(rows) != len(want) {
				t.Fatalf("timing rows = %+v, want stages %v", rows, want)
			}
			for i, row := range rows {
				if row.Stage != want[i] || row.Round == 0 || row.Round != rows[0].Round {
					t.Fatalf("timing row %d = %+v, want stage %s and same round", i, row, want[i])
				}
				if i > 0 && (row.SamplingAttempt != "sa-fixture" || row.Request != rows[1].Request || row.Request == 0 || row.Adapter != tc.adapter) {
					t.Fatalf("missing request attribution: %+v", row)
				}
			}
			header, first := rows[len(rows)-3], rows[len(rows)-2]
			if header.RequestBytes == nil || *header.RequestBytes != actualBodyBytes.Load() {
				t.Fatalf("request body bytes differ: %+v actual %d", header, actualBodyBytes.Load())
			}
			if header.Status != http.StatusOK || header.RequestBuildUS == nil || header.ConnectionAtUS == nil || header.RequestWrittenAtUS == nil || header.ResponseFirstByteAtUS == nil ||
				*header.ConnectionAtUS > *header.RequestWrittenAtUS || *header.RequestWrittenAtUS > *header.ResponseFirstByteAtUS || *header.ResponseFirstByteAtUS > header.ElapsedUS {
				t.Fatalf("invalid HTTP timing: %+v", header)
			}
			if first.HTTPAttempt != header.HTTPAttempt || first.OutputKind != tc.outputKind || first.ElapsedUS < 10_000 {
				t.Fatalf("first output was not measured from headers: %+v", first)
			}
			if tc.retry && (rows[2].Status != http.StatusServiceUnavailable || rows[2].HTTPAttempt != 1 || rows[2].Outcome != "http_status" || rows[4].ElapsedUS < 400_000 || first.HTTPAttempt != 2) {
				t.Fatalf("retry timing was not isolated: %+v", rows)
			}
			encoded, err := json.Marshal(rows)
			if err != nil || strings.Contains(string(encoded), "private-") || strings.Contains(string(encoded), srv.URL) {
				t.Fatalf("timing retained content or credentials: %s (%v)", encoded, err)
			}
		})
	}
}

func TestModelTimingCancellationBeforeNextRetry(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var collector modelTimingCollector
	ctx = provider.WithModelTimingObserver(ctx, collector.add)
	ctx = provider.WithRetryNotify(ctx, func(provider.RetryInfo) { cancel() })
	p, err := openai.New(provider.Config{Name: "fixture", BaseURL: srv.URL, Model: "fixture", APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Stream(ctx, provider.Request{})
	rows := collector.snapshot()
	if !errors.Is(err, context.Canceled) || requests.Load() != 1 || len(rows) != 4 {
		t.Fatalf("cancelled retry = %v, requests = %d, timings = %+v", err, requests.Load(), rows)
	}
	if row := rows[3]; row.Stage != "http_retry_wait" || row.Outcome != "cancelled" || row.HTTPAttempt != 2 {
		t.Fatalf("cancelled retry timing = %+v", row)
	}
}

func TestModelTimingCancellationDuringBodyBeforeAnyOutput(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": keepalive\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var collector modelTimingCollector
	ctx = provider.WithModelTimingObserver(ctx, collector.add)
	p, err := openai.New(provider.Config{Name: "fixture", BaseURL: srv.URL, Model: "fixture", APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := p.Stream(ctx, provider.Request{})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	for range ch {
	}
	rows := collector.snapshot()
	if len(rows) != 3 || rows[1].Status != http.StatusOK || rows[2].Stage != "stream_end" || rows[2].Outcome != "cancelled" {
		t.Fatalf("body cancellation incorrectly reported output: %+v", rows)
	}
}

func TestModelTimingStreamErrorSurvivesConsumerCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"error\",\"error\":{\"message\":\"private-body-error\"}}\n\n")
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var collector modelTimingCollector
	ctx = provider.WithModelTimingObserver(ctx, collector.add)
	p, err := anthropic.New(provider.Config{Name: "fixture", BaseURL: srv.URL, Model: "fixture", APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := p.Stream(ctx, provider.Request{})
	if err != nil {
		t.Fatal(err)
	}
	for chunk := range ch {
		if chunk.Type == provider.ChunkError {
			cancel() // Agent's attempt context is cancelled on return.
		}
	}
	rows := collector.snapshot()
	if len(rows) != 3 || rows[2].Stage != "stream_end" || rows[2].Outcome != "error" {
		t.Fatalf("consumer cancellation masked body failure: %+v", rows)
	}
}
