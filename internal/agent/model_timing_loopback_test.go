package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"reasonix/internal/event"
	"reasonix/internal/provider"
	"reasonix/internal/provider/openai"
	"reasonix/internal/tool"
	"reasonix/internal/trajectory"
)

const loopbackTimingSamples = 21
const loopbackTimingDelay = 80 * time.Millisecond

type loopbackTimingArm struct {
	name       string
	delayPhase string
	cold       bool
	large      bool
}

type loopbackTimingSample struct {
	AgentPrepareUS   int64 `json:"agent_prepare_us"`
	WirePrepareUS    int64 `json:"wire_prepare_us"`
	ConnectionUS     int64 `json:"connection_us"`
	UploadUS         int64 `json:"upload_us"`
	UploadToByteUS   int64 `json:"upload_to_first_byte_us"`
	HeadersToDeltaUS int64 `json:"headers_to_delta_us"`
	DeltaToPublishUS int64 `json:"delta_to_publish_us"`
	TotalUS          int64 `json:"total_us"`
}

type loopbackTimingSummary struct {
	Name        string                 `json:"name"`
	Samples     []loopbackTimingSample `json:"samples"`
	MedianUS    loopbackTimingSample   `json:"median_us"`
	P95US       loopbackTimingSample   `json:"p95_us"`
	UploadBytes int64                  `json:"upload_bytes_per_request"`
	WarmupHash  string                 `json:"warmup_body_sha256,omitempty"`
}

// TestModelTimingLoopbackComparison is an explicitly enabled, serial acceptance
// harness. It only uses a TLS listener on loopback and a synthetic credential.
func TestModelTimingLoopbackComparison(t *testing.T) {
	out := os.Getenv("REASONIX_MODEL_TIMING_COMPARE_DIR")
	if out == "" {
		t.Skip("set REASONIX_MODEL_TIMING_COMPARE_DIR to save timing evidence")
	}
	if !filepath.IsAbs(out) {
		t.Fatal("comparison output must be an absolute path")
	}
	if err := os.MkdirAll(out, 0o700); err != nil {
		t.Fatal(err)
	}

	var arms []loopbackTimingArm
	for _, phase := range []string{"none", "headers", "body"} {
		arms = append(arms, loopbackTimingArm{name: phase + "_cold", delayPhase: phase, cold: true},
			loopbackTimingArm{name: phase + "_warm", delayPhase: phase})
	}
	arms = append(arms, loopbackTimingArm{name: "large_warm", large: true})
	summaries := make(map[string]loopbackTimingSummary, len(arms))
	for _, arm := range arms {
		t.Run(arm.name, func(t *testing.T) {
			summaries[arm.name] = runModelTimingLoopbackArm(t, out, arm)
		})
	}
	for _, suffix := range []string{"_cold", "_warm"} {
		noDelay, hasBaseline := summaries["none"+suffix]
		headerDelay, hasHeaders := summaries["headers"+suffix]
		bodyDelay, hasBody := summaries["body"+suffix]
		if !hasBaseline || !hasHeaders || !hasBody {
			continue // go test -run may select only one arm for profiling.
		}
		baseline, headers, body := noDelay.MedianUS, headerDelay.MedianUS, bodyDelay.MedianUS
		// Server delay must move the expected stage, with little effect on
		// the other stage. Compare medians to the same connection class.
		minShift := (loopbackTimingDelay - 10*time.Millisecond).Microseconds()
		maxLeak := (loopbackTimingDelay / 3).Microseconds()
		if headers.UploadToByteUS-baseline.UploadToByteUS < minShift ||
			body.HeadersToDeltaUS-baseline.HeadersToDeltaUS < minShift ||
			absTimingUS(headers.HeadersToDeltaUS-baseline.HeadersToDeltaUS) > maxLeak ||
			absTimingUS(body.UploadToByteUS-baseline.UploadToByteUS) > maxLeak {
			t.Errorf("%s: delay attributed to the wrong phase: baseline=%+v headers=%+v body=%+v", suffix, baseline, headers, body)
		}
	}
	data, err := json.MarshalIndent(summaries, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "summary.json"), append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func runModelTimingLoopbackArm(t *testing.T, out string, arm loopbackTimingArm) loopbackTimingSummary {
	t.Helper()
	var requests atomic.Int64
	var bytesRead atomic.Int64
	var warmupHash atomic.Value
	const lead = ": keepalive\n\ndata: {\"choices\":[{\"delta\":{}}]}\n\n"
	const terminal = "data: {\"choices\":[{\"delta\":{\"content\":\"loopback answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var destination io.Writer = io.Discard
		var digest hash.Hash
		firstWarm := !arm.cold && requests.Load() == 0
		if firstWarm {
			digest = sha256.New()
			destination = digest // Untimed warm-up also verifies exact wire bytes.
		}
		n, err := io.Copy(destination, r.Body)
		if err != nil {
			t.Errorf("drain request: %v", err)
			return
		}
		bytesRead.Add(n)
		requests.Add(1)
		if firstWarm {
			warmupHash.Store(hex.EncodeToString(digest.Sum(nil)))
		}
		if arm.delayPhase == "headers" {
			time.Sleep(loopbackTimingDelay)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		// The decoder stops at [DONE]. Make that the exact end of the body
		// so a warm sample cannot depend on a later chunk trailer arriving.
		w.Header().Set("Content-Length", strconv.Itoa(len(lead)+len(terminal)))
		_, _ = io.WriteString(w, lead)
		w.(http.Flusher).Flush()
		if arm.delayPhase == "body" {
			time.Sleep(loopbackTimingDelay)
		}
		_, _ = io.WriteString(w, terminal)
	}))
	defer srv.Close()
	transport := srv.Client().Transport.(*http.Transport).Clone()
	transport.Proxy = nil
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	p, err := openai.New(provider.Config{
		Name: "timing-loopback", BaseURL: srv.URL, Model: "timing-fixture", APIKey: "synthetic",
		Extra: map[string]any{"vision": true}, HTTPClient: client,
	})
	if err != nil {
		t.Fatal(err)
	}

	msgs := []provider.Message{
		{Role: provider.RoleSystem, Content: "Synthetic coding assistant."},
	}
	if arm.large {
		for range 499 {
			msgs = append(msgs,
				provider.Message{Role: provider.RoleUser, Content: "Inspect the fixture.", RawContent: "Inspect the fixture."},
				provider.Message{Role: provider.RoleAssistant, Content: strings.Repeat("fixture <code> 中文\n", 32)})
		}
	}
	user := provider.Message{Role: provider.RoleUser, Content: "Inspect the final fixture.", RawContent: "Inspect the final fixture."}
	if arm.large {
		user.Images = []string{"data:image/png;base64," + strings.Repeat("A", 2<<20)}
	}
	msgs = append(msgs, user)
	path := filepath.Join(out, arm.name+".jsonl")
	recorder, err := trajectory.New(event.Discard, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer recorder.Close()
	opts := Options{
		ContextWindow: 1_048_576, CompactRatio: 0.85, MaxOutputTokens: 4096,
	}
	a := New(p, tool.NewRegistry(), &Session{Messages: msgs}, opts, recorder)
	wantRequests := int64(loopbackTimingSamples)
	if !arm.cold {
		// Do not write the discarded warm-up into an ambient diagnostics file.
		primeCtx := provider.WithModelTimingObserver(t.Context(), func(provider.ModelTiming) {})
		primer := New(p, tool.NewRegistry(), &Session{Messages: slices.Clone(msgs)}, opts, event.Discard)
		if result := primer.streamWithSamplingRecovery(primeCtx, 0); result.err != nil || result.text != "loopback answer" {
			t.Fatalf("warm-up: result = %q, error = %v", result.text, result.err)
		}
		wantRequests++
	}
	ctx := provider.WithModelTimingObserver(t.Context(), recorder.RecordModelTiming)
	totals := make([]int64, loopbackTimingSamples)
	for i := range totals {
		if arm.cold {
			transport.CloseIdleConnections()
		}
		started := time.Now()
		result := a.streamWithSamplingRecovery(ctx, i+1)
		totals[i] = time.Since(started).Microseconds()
		if result.err != nil || result.text != "loopback answer" {
			t.Fatalf("request %d: result = %q, error = %v", i, result.text, result.err)
		}
	}
	if got := requests.Load(); got != wantRequests {
		t.Fatalf("requests = %d, want %d without retry or compaction", got, wantRequests)
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	samples := readLoopbackTimingSamples(t, path, totals, !arm.cold)
	s := loopbackTimingSummary{arm.name, samples, summarizeLoopbackTimings(samples, 50),
		summarizeLoopbackTimings(samples, 95), bytesRead.Load() / wantRequests, ""}
	if !arm.cold {
		s.WarmupHash, _ = warmupHash.Load().(string)
		if s.WarmupHash == "" {
			t.Fatal("warm-up body digest missing")
		}
	}
	if arm.large && s.UploadBytes < 2<<20 {
		t.Fatalf("large fixture image did not reach the wire: %d bytes", s.UploadBytes)
	}
	t.Logf("%s n=%d upload_bytes=%d median_us=%+v p95_us=%+v", s.Name, len(samples), s.UploadBytes, s.MedianUS, s.P95US)
	return s
}

func readLoopbackTimingSamples(t *testing.T, path string, totals []int64, reused bool) []loopbackTimingSample {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	d := json.NewDecoder(f)
	var rounds []map[string]provider.ModelTiming
	var roundID uint64
	attemptIDs := make(map[string]bool)
	for {
		var record trajectory.Record
		if err := d.Decode(&record); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatal(err)
		}
		if record.Event != nil && record.Event.StreamAttempt != nil && record.Event.StreamAttempt.Action == "begin" {
			attemptIDs[record.Event.StreamAttempt.ID] = true
		}
		if record.ModelTiming == nil {
			continue
		}
		r := *record.ModelTiming
		if r.Round == 0 || r.Round < roundID {
			t.Fatalf("out-of-order round: %+v", r)
		}
		if r.Round != roundID {
			roundID = r.Round
			rounds = append(rounds, make(map[string]provider.ModelTiming))
		}
		round := rounds[len(rounds)-1]
		if _, duplicate := round[r.Stage]; duplicate {
			t.Fatalf("duplicate stage: %+v", r)
		}
		round[r.Stage] = r
	}
	if len(rounds) != len(totals) || len(attemptIDs) != len(totals) {
		t.Fatalf("rounds=%d, event attempts=%d, want %d", len(rounds), len(attemptIDs), len(totals))
	}
	out := make([]loopbackTimingSample, len(rounds))
	for i, r := range rounds {
		agentPrep, wire, headers, delta, end := r["agent_prepare"], r["wire_prepare"], r["http_attempt"], r["first_output"], r["stream_end"]
		published := r["first_published_output"]
		if len(r) != 6 || agentPrep.Outcome != "ok" || wire.Outcome != "ok" || headers.Status != 200 ||
			headers.HTTPAttempt != 1 || headers.ConnectionReused == nil || *headers.ConnectionReused != reused ||
			headers.ConnectionAtUS == nil || headers.RequestWrittenAtUS == nil || headers.ResponseFirstByteAtUS == nil ||
			!attemptIDs[headers.SamplingAttempt] || wire.Request != headers.Request || delta.Request != headers.Request ||
			end.Request != headers.Request || delta.OutputKind != "text" || end.Outcome != "closed" || end.ElapsedUS < delta.ElapsedUS ||
			delta.RoundAtUS == nil || published.RoundAtUS == nil || *published.RoundAtUS < *delta.RoundAtUS ||
			published.SamplingAttempt != headers.SamplingAttempt || published.OutputKind != "text" {
			t.Fatalf("unexpected round %d: %+v", i, r)
		}
		conn, sent, first := *headers.ConnectionAtUS, *headers.RequestWrittenAtUS, *headers.ResponseFirstByteAtUS
		out[i] = loopbackTimingSample{agentPrep.ElapsedUS, wire.ElapsedUS, conn,
			max(sent-conn, 0), max(first-sent, 0), delta.ElapsedUS, *published.RoundAtUS - *delta.RoundAtUS, totals[i]}
	}
	return out
}

func summarizeLoopbackTimings(xs []loopbackTimingSample, percentile int) loopbackTimingSample {
	q := func(f func(loopbackTimingSample) int64) int64 {
		values := make([]int64, len(xs))
		for i, x := range xs {
			values[i] = f(x)
		}
		slices.Sort(values)
		return values[(len(values)*percentile+99)/100-1]
	}
	return loopbackTimingSample{
		q(func(x loopbackTimingSample) int64 { return x.AgentPrepareUS }),
		q(func(x loopbackTimingSample) int64 { return x.WirePrepareUS }),
		q(func(x loopbackTimingSample) int64 { return x.ConnectionUS }),
		q(func(x loopbackTimingSample) int64 { return x.UploadUS }),
		q(func(x loopbackTimingSample) int64 { return x.UploadToByteUS }),
		q(func(x loopbackTimingSample) int64 { return x.HeadersToDeltaUS }),
		q(func(x loopbackTimingSample) int64 { return x.DeltaToPublishUS }),
		q(func(x loopbackTimingSample) int64 { return x.TotalUS }),
	}
}

func absTimingUS(a int64) int64 { return max(a, -a) }
