package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ModelTiming is a local diagnostic. It never carries endpoints, model names,
// headers, credentials, errors, or request/response contents. Optional HTTP
// offsets are relative to http.Client.Do; nil means no trace hook fired.
type ModelTiming struct {
	RequestBytes          *int64 `json:"request_bytes,omitempty"`
	Stage                 string `json:"stage"`
	Round                 uint64 `json:"round,omitempty"`
	SamplingAttempt       string `json:"sampling_attempt,omitempty"`
	Request               uint64 `json:"request,omitempty"`
	HTTPAttempt           int    `json:"http_attempt,omitempty"`
	Adapter               string `json:"adapter,omitempty"`
	Outcome               string `json:"outcome,omitempty"`
	Status                int    `json:"status,omitempty"`
	ElapsedUS             int64  `json:"elapsed_us"`
	RoundAtUS             *int64 `json:"round_at_us,omitempty"`
	RequestBuildUS        *int64 `json:"request_build_us,omitempty"`
	ConnectionAtUS        *int64 `json:"connection_at_us,omitempty"`
	RequestWrittenAtUS    *int64 `json:"request_written_at_us,omitempty"`
	ResponseFirstByteAtUS *int64 `json:"response_first_byte_at_us,omitempty"`
	ConnectionReused      *bool  `json:"connection_reused,omitempty"`
	OutputKind            string `json:"output_kind,omitempty"`
}

type modelTimingKey struct{}
type wireTimingKey struct{}

type modelTimingScope struct {
	observe        func(ModelTiming)
	round          uint64
	roundStartedAt time.Time
	attempt        string
}

var modelTimingSequence atomic.Uint64
var modelTimingDefaultObserver = sync.OnceValue(func() func(ModelTiming) {
	return modelTimingFileObserver(os.Getenv("REASONIX_MODEL_TIMING_FILE"))
})

// WithModelTimingObserver enables timing for this context and its descendants.
// The observer may be called concurrently by different requests.
func WithModelTimingObserver(ctx context.Context, observe func(ModelTiming)) context.Context {
	if observe == nil {
		return ctx
	}
	return context.WithValue(ctx, modelTimingKey{}, modelTimingScope{observe: observe})
}

// WithAdditionalModelTimingObserver preserves an existing trajectory or file
// observer while adding a host-local bounded diagnostic sink.
func WithAdditionalModelTimingObserver(ctx context.Context, observe func(ModelTiming)) context.Context {
	if observe == nil {
		return ctx
	}
	scope := modelTimingScopeOf(ctx)
	previous := scope.observe
	scope.observe = func(sample ModelTiming) {
		if previous != nil {
			previous(sample)
		}
		observe(sample)
	}
	return context.WithValue(ctx, modelTimingKey{}, scope)
}

func modelTimingScopeOf(ctx context.Context) modelTimingScope {
	if ctx != nil {
		if scope, ok := ctx.Value(modelTimingKey{}).(modelTimingScope); ok {
			return scope
		}
	}
	return modelTimingScope{observe: modelTimingDefaultObserver()}
}

// A private absolute file also works for desktop hosts that discard stderr.
// Keep the descriptor for the opt-in process lifetime and append complete
// JSONL rows, so overlapping provider requests do not interleave bytes.
func modelTimingFileObserver(path string) func(ModelTiming) {
	if !filepath.IsAbs(path) {
		return nil
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return nil
	}
	return func(sample ModelTiming) {
		row := struct {
			TS  int64 `json:"ts"`
			PID int   `json:"pid"`
			ModelTiming
		}{TS: time.Now().UnixMilli(), PID: os.Getpid(), ModelTiming: sample}
		if encoded, err := json.Marshal(row); err == nil {
			_, _ = file.Write(append(encoded, '\n'))
		}
	}
}

func WithModelTimingRound(ctx context.Context) context.Context {
	scope := modelTimingScopeOf(ctx)
	if scope.observe == nil {
		return ctx
	}
	scope.round, scope.attempt = modelTimingSequence.Add(1), ""
	scope.roundStartedAt = time.Now()
	return context.WithValue(ctx, modelTimingKey{}, scope)
}

func WithModelTimingAttempt(ctx context.Context, attempt string) context.Context {
	if attempt == "" {
		return ctx
	}
	scope := modelTimingScopeOf(ctx)
	if scope.observe == nil {
		return ctx
	}
	scope.attempt = attempt
	return context.WithValue(ctx, modelTimingKey{}, scope)
}

func BeginModelContextTiming(ctx context.Context) func(error) {
	return beginModelPhaseTiming(ctx, "agent_prepare")
}

func BeginModelRetryTiming(ctx context.Context) func(error) {
	return beginModelPhaseTiming(ctx, "agent_retry_wait")
}

// ModelPublicationTiming records output forwarded to the agent's outer event
// sink. The caller captures when that call began and records it afterwards so
// logging cannot delay the first published output itself.
func ModelPublicationTiming(ctx context.Context, attempt string) func(stage, kind string, at time.Time) {
	scope := modelTimingScopeOf(ctx)
	if scope.observe == nil || scope.roundStartedAt.IsZero() {
		return nil
	}
	return func(stage, kind string, at time.Time) {
		elapsed := at.Sub(scope.roundStartedAt).Microseconds()
		scope.observe(ModelTiming{Stage: stage, Round: scope.round, SamplingAttempt: attempt,
			ElapsedUS: elapsed, RoundAtUS: &elapsed, OutputKind: kind})
	}
}

func beginModelPhaseTiming(ctx context.Context, stage string) func(error) {
	scope := modelTimingScopeOf(ctx)
	if scope.observe == nil {
		return nil
	}
	start := time.Now()
	return func(err error) {
		scope.observe(ModelTiming{Stage: stage, Round: scope.round,
			SamplingAttempt: scope.attempt, ElapsedUS: time.Since(start).Microseconds(),
			Outcome: timingOutcome(ctx, err)})
	}
}

// wireTiming is owned by one adapter request (body serialization followed by
// zero or more HTTP retries, then one reader goroutine on success).
type wireTiming struct {
	observe        func(ModelTiming)
	base           ModelTiming
	roundStartedAt time.Time
	wireStart      time.Time
	headersAt      time.Time
	httpIndex      int
	first          bool
	streamErr      bool
}

func WithWireModelTiming(ctx context.Context, adapter string) context.Context {
	scope := modelTimingScopeOf(ctx)
	if scope.observe == nil {
		return ctx
	}
	t := &wireTiming{observe: scope.observe, wireStart: time.Now(), roundStartedAt: scope.roundStartedAt,
		base: ModelTiming{Round: scope.round, SamplingAttempt: scope.attempt,
			Request: modelTimingSequence.Add(1), Adapter: adapter}}
	return context.WithValue(ctx, wireTimingKey{}, t)
}

func wireModelTimingOf(ctx context.Context) *wireTiming {
	t, _ := ctx.Value(wireTimingKey{}).(*wireTiming)
	return t
}

func (t *wireTiming) sample(stage string, started time.Time, attempt int) ModelTiming {
	s := t.base
	s.Stage, s.HTTPAttempt, s.ElapsedUS = stage, attempt, time.Since(started).Microseconds()
	return s
}

func (t *wireTiming) prepared(ctx context.Context, err error) {
	s := t.sample("wire_prepare", t.wireStart, 0)
	s.Outcome = timingOutcome(ctx, err)
	t.observe(s)
}

func RecordWirePreparationFailure(ctx context.Context, err error) {
	if t := wireModelTimingOf(ctx); t != nil {
		t.prepared(ctx, err)
	}
}

func timingOutcome(ctx context.Context, err error) string {
	if ctx != nil && ctx.Err() != nil {
		return "cancelled"
	}
	if err != nil {
		return "error"
	}
	return "ok"
}

// traceOffsets is private to one http.Client.Do, whose hooks can run on
// different goroutines and may outlive Do on failure.
type traceOffsets struct {
	mu      sync.Mutex
	start   time.Time
	conn    *int64
	written *int64
	byteAt  *int64
	reused  *bool
}

func (o *traceOffsets) request(req *http.Request) *http.Request {
	return req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			at := time.Since(o.start).Microseconds()
			reused := info.Reused
			o.mu.Lock()
			o.conn, o.reused = &at, &reused
			// net/http can retry a reused connection or follow a redirect
			// inside Do. Keep offsets from its most recent connection.
			o.written, o.byteAt = nil, nil
			o.mu.Unlock()
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err != nil {
				return
			}
			at := time.Since(o.start).Microseconds()
			o.mu.Lock()
			o.written = &at
			o.mu.Unlock()
		},
		GotFirstResponseByte: func() {
			at := time.Since(o.start).Microseconds()
			o.mu.Lock()
			o.byteAt = &at
			o.mu.Unlock()
		},
	}))
}

func (o *traceOffsets) fill(s *ModelTiming) {
	o.mu.Lock()
	defer o.mu.Unlock()
	s.ConnectionAtUS, s.ConnectionReused = o.conn, o.reused
	s.RequestWrittenAtUS, s.ResponseFirstByteAtUS = o.written, o.byteAt
}

// WireModelOutput observes a reader's first meaningful decoded output before it
// enters the consumer's channel. Metadata/empty chunks and SSE keepalives do
// not mark generation progress. The reader owns both returned functions.
func WireModelOutput(ctx context.Context) (observe func(Chunk), done func()) {
	t := wireModelTimingOf(ctx)
	if t == nil || t.headersAt.IsZero() {
		return nil, nil
	}
	return func(chunk Chunk) { t.observeChunk(ctx, chunk) }, func() {
		s := t.sample("stream_end", t.headersAt, t.httpIndex)
		switch {
		case t.streamErr:
			s.Outcome = "error"
		case ctx.Err() != nil:
			s.Outcome = "cancelled"
		default:
			s.Outcome = "closed"
		}
		t.observe(s)
	}
}

// ObserveWireModelChunk covers less frequent chunks emitted by helpers outside
// an adapter's main reader loop (for example a terminal-only tool call).
func ObserveWireModelChunk(ctx context.Context, chunk Chunk) {
	if t := wireModelTimingOf(ctx); t != nil && !t.headersAt.IsZero() {
		t.observeChunk(ctx, chunk)
	}
}

func (t *wireTiming) observeChunk(ctx context.Context, chunk Chunk) {
	if chunk.Type == ChunkError {
		// The consumer can cancel its child context immediately after receiving
		// an error. Classify the observed failure before that cancellation.
		cancelled := ctx.Err()
		t.streamErr = t.streamErr || cancelled == nil || !errors.Is(chunk.Err, cancelled)
	}
	if t.first {
		return
	}
	var kind string
	switch chunk.Type {
	case ChunkText, ChunkReasoning:
		if strings.TrimSpace(chunk.Text) == "" {
			return
		}
		kind = "text"
		if chunk.Type == ChunkReasoning {
			kind = "reasoning"
		}
	case ChunkToolCallStart, ChunkToolCallArgsDelta, ChunkToolCall:
		if chunk.ToolCall == nil || (chunk.ToolCall.Name == "" && chunk.ArgChars == 0 && chunk.ToolCall.Arguments == "") {
			return
		}
		kind = "tool"
	default:
		return
	}
	t.first = true
	at := time.Now()
	s := t.base
	s.Stage, s.HTTPAttempt, s.ElapsedUS = "first_output", t.httpIndex, at.Sub(t.headersAt).Microseconds()
	if !t.roundStartedAt.IsZero() {
		roundAt := at.Sub(t.roundStartedAt).Microseconds()
		s.RoundAtUS = &roundAt
	}
	s.OutputKind = kind
	t.observe(s)
}
