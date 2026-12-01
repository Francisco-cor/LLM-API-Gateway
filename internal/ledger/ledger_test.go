package ledger

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/metrics"
	dto "github.com/prometheus/client_model/go"
)

type fakeSink struct {
	mu          sync.Mutex
	batches     [][]Event
	failures    int
	block       chan struct{}
	started     chan struct{}
	startedOnce sync.Once
}

func (f *fakeSink) WriteEvents(_ context.Context, events []Event) error {
	if f.started != nil {
		f.startedOnce.Do(func() { close(f.started) })
	}
	if f.block != nil {
		<-f.block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failures > 0 {
		f.failures--
		return errors.New("transient sink error")
	}
	f.batches = append(f.batches, append([]Event(nil), events...))
	return nil
}

func (f *fakeSink) Ping(context.Context) error { return nil }
func (f *fakeSink) Close()                     {}

func (f *fakeSink) snapshot() [][]Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]Event(nil), f.batches...)
}

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// syncBuffer is safe to read while the flusher goroutine writes to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLogger() (*slog.Logger, *syncBuffer) {
	logs := &syncBuffer{}
	return slog.New(slog.NewJSONHandler(logs, nil)), logs
}

func deadLetters() float64 {
	var m dto.Metric
	if err := metrics.LedgerEvents.WithLabelValues("deadletter").Write(&m); err != nil {
		return 0
	}
	return m.GetCounter().GetValue()
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not reached before deadline")
}

func TestWriterBatchesAndFlushes(t *testing.T) {
	sink := &fakeSink{}
	writer := NewWriter(sink, testLogger(), Options{QueueSize: 16, BatchSize: 3, FlushInterval: 10 * time.Millisecond})
	defer func() { _ = writer.Close(context.Background()) }()

	for i := 0; i < 3; i++ {
		if !writer.Record(Event{Tenant: "t", Model: "m", RequestID: "r"}) {
			t.Fatal("Record returned false")
		}
	}
	waitFor(t, func() bool { return len(sink.snapshot()) == 1 })
	batches := sink.snapshot()
	if len(batches[0]) != 3 {
		t.Fatalf("batch size = %d, want 3", len(batches[0]))
	}
	if batches[0][0].EventID == "" || batches[0][0].CreatedAt.IsZero() {
		t.Fatal("writer did not fill EventID/CreatedAt")
	}
}

func TestWriterFlushesOnClose(t *testing.T) {
	sink := &fakeSink{}
	writer := NewWriter(sink, testLogger(), Options{QueueSize: 16, BatchSize: 100, FlushInterval: time.Hour})
	writer.Record(Event{Tenant: "t", Model: "m"})
	if got := sink.snapshot(); len(got) != 0 {
		t.Fatalf("flushed before close: %v", got)
	}
	if err := writer.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	batches := sink.snapshot()
	if len(batches) != 1 || len(batches[0]) != 1 {
		t.Fatalf("batches after close = %v", batches)
	}
	if err := writer.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestWriterRetriesTransientErrors(t *testing.T) {
	sink := &fakeSink{failures: 2}
	writer := NewWriter(sink, testLogger(), Options{
		QueueSize:     8,
		BatchSize:     2,
		FlushInterval: 5 * time.Millisecond,
		MaxAttempts:   3,
		RetryDelay:    time.Millisecond,
	})
	defer func() { _ = writer.Close(context.Background()) }()

	writer.Record(Event{Tenant: "t"})
	writer.Record(Event{Tenant: "t"})
	waitFor(t, func() bool { return len(sink.snapshot()) == 1 })
	if got := sink.snapshot(); len(got[0]) != 2 {
		t.Fatalf("batch size = %d, want 2", len(got[0]))
	}
}

func TestWriterDeadLettersWhenQueueIsFull(t *testing.T) {
	block := make(chan struct{})
	sink := &fakeSink{block: block, started: make(chan struct{})}
	logger, logs := captureLogger()
	writer := NewWriter(sink, logger, Options{
		QueueSize:     1,
		BatchSize:     1,
		FlushInterval: time.Hour,
		WriteTimeout:  time.Second,
	})
	before := deadLetters()
	writer.Record(Event{EventID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", Tenant: "t"})
	<-sink.started // the flusher holds the first event, so the queue is empty
	writer.Record(Event{EventID: "cccccccc-cccc-4ccc-8ccc-cccccccccccc", Tenant: "t"})
	dropped := Event{
		EventID:          "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		RequestID:        "req-dropped",
		Tenant:           "tenant-c",
		Provider:         "openai",
		Model:            "gpt-4o-mini",
		PromptTokens:     7,
		CompletionTokens: 2,
		TotalTokens:      9,
		CostUSD:          0.000456,
		StatusCode:       200,
		CreatedAt:        time.Now().UTC(),
	}
	if writer.Record(dropped) {
		t.Fatal("Record accepted an event with a full queue")
	}
	waitFor(t, func() bool {
		return strings.Contains(logs.String(), `"reason":"queue_full"`) && deadLetters() == before+1
	})
	if got := deadLetters(); got != before+1 {
		t.Fatalf("deadletter metric = %v, want %v", got, before+1)
	}
	for _, want := range []string{
		`"event_id":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"`,
		`"tenant":"tenant-c"`,
		`"prompt_tokens":7`,
		`"completion_tokens":2`,
		`"cost_usd":0.000456`,
		`"reason":"queue_full"`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("dead-letter log missing %s:\n%s", want, logs.String())
		}
	}
	close(block)
	if err := writer.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestWriterDeadLettersAfterWriteFailures(t *testing.T) {
	sink := &fakeSink{failures: 100}
	logger, logs := captureLogger()
	writer := NewWriter(sink, logger, Options{
		QueueSize:     8,
		BatchSize:     4,
		FlushInterval: 5 * time.Millisecond,
		MaxAttempts:   1,
	})
	defer func() { _ = writer.Close(context.Background()) }()

	before := deadLetters()
	event := Event{
		EventID:          "11111111-1111-4111-8111-111111111111",
		RequestID:        "req-dead",
		Tenant:           "tenant-a",
		Provider:         "openai",
		Model:            "gpt-4o",
		PromptTokens:     10,
		CompletionTokens: 5,
		TotalTokens:      15,
		CostUSD:          0.000123,
		StatusCode:       200,
		CreatedAt:        time.Now().UTC(),
	}
	if !writer.Record(event) {
		t.Fatal("Record returned false")
	}
	waitFor(t, func() bool {
		return strings.Contains(logs.String(), `"reason":"write_failed"`) && deadLetters() == before+1
	})
	for _, want := range []string{
		`"level":"ERROR"`,
		`usage ledger event dead-lettered`,
		`"event_id":"11111111-1111-4111-8111-111111111111"`,
		`"tenant":"tenant-a"`,
		`"prompt_tokens":10`,
		`"completion_tokens":5`,
		`"total_tokens":15`,
		`"cost_usd":0.000123`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("dead-letter log missing %s:\n%s", want, logs.String())
		}
	}
}

func TestWriterDeadLettersOnShutdown(t *testing.T) {
	sink := &fakeSink{failures: 100}
	logger, logs := captureLogger()
	writer := NewWriter(sink, logger, Options{
		QueueSize:     8,
		BatchSize:     8,
		FlushInterval: time.Hour,
		MaxAttempts:   1,
	})
	before := deadLetters()
	if !writer.Record(Event{
		EventID:          "22222222-2222-4222-8222-222222222222",
		Tenant:           "tenant-b",
		PromptTokens:     3,
		CompletionTokens: 1,
		TotalTokens:      4,
		CostUSD:          0.5,
	}) {
		t.Fatal("Record returned false")
	}
	if err := writer.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := deadLetters(); got != before+1 {
		t.Fatalf("deadletter metric = %v, want %v", got, before+1)
	}
	for _, want := range []string{
		`"event_id":"22222222-2222-4222-8222-222222222222"`,
		`"tenant":"tenant-b"`,
		`"total_tokens":4`,
		`"reason":"shutdown"`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("dead-letter log missing %s:\n%s", want, logs.String())
		}
	}
}

func TestWriterRecordAfterClose(t *testing.T) {
	writer := NewWriter(&fakeSink{}, testLogger(), Options{QueueSize: 4, BatchSize: 4, FlushInterval: time.Hour})
	if err := writer.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if writer.Record(Event{Tenant: "t"}) {
		t.Fatal("Record accepted an event after Close")
	}
}

func TestNewEventIDIsUniqueUUIDv4(t *testing.T) {
	seen := make(map[string]bool, 1000)
	for i := 0; i < 1000; i++ {
		id := NewEventID()
		if len(id) != 36 || id[14] != '4' || id[19] != '8' && id[19] != '9' && id[19] != 'a' && id[19] != 'b' {
			t.Fatalf("invalid v4 UUID %q", id)
		}
		if seen[id] {
			t.Fatalf("duplicate event id %q", id)
		}
		seen[id] = true
	}
}
