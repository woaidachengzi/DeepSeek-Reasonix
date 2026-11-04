package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"reasonix/internal/desktopbridge"
	"reasonix/internal/event"
)

const eventDeliveryFixtureToken = "synthetic-local-event-delivery"

type eventPublishSample struct {
	StartUS int64 `json:"startUs"`
	CostNS  int64 `json:"costNs"`
}

type eventFlushSample struct {
	StartUS int64 `json:"startUs"`
	EndUS   int64 `json:"endUs"`
	Bytes   int   `json:"bytes"`
}

// Observe the real handler's writes and flushes without buffering the body.
// The initial empty header flush is the publication barrier: Subscribe has
// run and live frames cannot race past the newly registered reader.
type eventDeliveryWriter struct {
	http.ResponseWriter
	ready   chan struct{}
	done    chan []eventFlushSample
	flushes []eventFlushSample
	count   int
	pending eventFlushSample
}

func (w *eventDeliveryWriter) Write(data []byte) (int, error) {
	if w.pending.StartUS == 0 {
		w.pending.StartUS = time.Now().UnixMicro()
	}
	n, err := w.ResponseWriter.Write(data)
	w.pending.Bytes += n
	return n, err
}

func (w *eventDeliveryWriter) Flush() {
	w.ResponseWriter.(http.Flusher).Flush()
	if w.ready != nil {
		close(w.ready)
		w.ready = nil
		return
	}
	w.pending.EndUS = time.Now().UnixMicro()
	w.flushes = append(w.flushes, w.pending)
	w.pending = eventFlushSample{}
	if len(w.flushes) == w.count {
		w.done <- w.flushes
	}
}

// TestEventDeliveryFixture is the sender for tools/tauri/bench-event-delivery.py.
// Ordinary go test does not start it. It never loads a Reasonix profile or
// initializes a model, an Agent, a computer use runtime, or product IPC.
func TestEventDeliveryFixture(t *testing.T) {
	output := os.Getenv("REASONIX_EVENT_DELIVERY_DIR")
	if output == "" {
		t.Skip("requires the isolated event delivery runner")
	}
	info, err := os.Stat(output)
	if err != nil || !filepath.IsAbs(output) || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatal("expected an existing, absolute, private fixture directory")
	}
	var count, bytes int
	var spacing time.Duration
	switch os.Getenv("REASONIX_EVENT_DELIVERY_WORKLOAD") {
	case "steady":
		count, bytes, spacing = 64, 32, 5*time.Millisecond
	case "burst":
		count, bytes = 96, 32
	case "large":
		count, bytes = 24, 64<<10
	default:
		t.Fatal("invalid event delivery workload")
	}
	events := desktopbridge.NewEventStream(1024)
	bridge := &bridgeServer{token: eventDeliveryFixtureToken, events: events}
	ready, done := make(chan struct{}), make(chan []eventFlushSample, 1)
	// A fixture has one consumer, one stream and a single, bounded event batch.
	admission := make(chan struct{}, 1)
	handler := bridge.authorized(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/events" ||
			r.URL.RawQuery != "afterSequence=0" || r.Proto != "HTTP/1.0" {
			http.Error(w, "unexpected fixture request", http.StatusBadRequest)
			return
		}
		select {
		case admission <- struct{}{}:
		default:
			http.Error(w, "fixture accepts one subscriber", http.StatusConflict)
			return
		}
		bridge.eventsHandler(&eventDeliveryWriter{
			ResponseWriter: w, ready: ready, done: done, count: count,
			flushes: make([]eventFlushSample, 0, count),
		}, r)
	})
	server := httptest.NewServer(handler)
	defer server.Close()
	defer server.CloseClientConnections()
	address := filepath.Join(output, "go-address")
	if err := os.WriteFile(address+".tmp", []byte(server.Listener.Addr().String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(address+".tmp", address); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ready:
	case <-time.After(20 * time.Second):
		t.Fatal("native receiver did not subscribe")
	}
	// Include escaping-sensitive content while fixing the decoded byte length.
	const lead = "<>&'\"\t\n"
	payload := lead + strings.Repeat("x", bytes-len(lead))
	sink := events.Sink("synthetic-event-delivery")
	publishes := make([]eventPublishSample, count)
	for index := range publishes {
		if index > 0 && spacing != 0 {
			time.Sleep(spacing)
		}
		start := time.Now()
		sink.Emit(event.Event{Kind: event.Text, Text: payload})
		publishes[index] = eventPublishSample{StartUS: start.UnixMicro(), CostNS: time.Since(start).Nanoseconds()}
	}
	var flushes []eventFlushSample
	select {
	case flushes = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Go SSE did not flush every frame")
	}
	data, err := json.Marshal(struct {
		PayloadBytes int                  `json:"payloadBytes"`
		Publishes    []eventPublishSample `json:"publishes"`
		Flushes      []eventFlushSample   `json:"flushes"`
	}{bytes, publishes, flushes})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(output, "go.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	// Keep the server open until the driver has received every JS callback.
	// The runner owns stdin and kills this process on timeout.
	_, _ = bufio.NewReader(os.Stdin).ReadByte()
}

// Isolate envelope encode and SSE framing from socket and worker scheduling.
func BenchmarkWriteSSEDelivery(b *testing.B) {
	for _, workload := range []struct {
		name string
		size int
	}{{"small", 32}, {"large", 64 << 10}} {
		b.Run(workload.name, func(b *testing.B) {
			payload, err := json.Marshal(map[string]string{
				"kind": "text", "text": strings.Repeat("x", workload.size),
			})
			if err != nil {
				b.Fatal(err)
			}
			item := desktopbridge.NewEventLedger(1).Append(desktopbridge.Event{
				EventKind: "text", SessionID: "synthetic-event-delivery", Payload: payload,
			})
			b.SetBytes(int64(workload.size))
			b.ReportAllocs()
			writer := eventSSEWriter{output: io.Discard}
			for b.Loop() {
				if !writer.write(item) {
					b.Fatal("SSE write failed")
				}
			}
		})
	}
}
