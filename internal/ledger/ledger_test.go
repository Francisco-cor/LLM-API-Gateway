package ledger

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"
)

type fakeSink struct {
	mu       sync.Mutex
	batches  [][]Event
	failures int
	block    chan struct{}
}

func (f *fakeSink) WriteEvents(_ context.Context, events []Event) error {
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

func TestWriterDropsWhenQueueIsFull(t *testing.T) {
	block := make(chan struct{})
	sink := &fakeSink{block: block}
	writer := NewWriter(sink, testLogger(), Options{
		QueueSize:     1,
		BatchSize:     1,
		FlushInterval: time.Hour,
		WriteTimeout:  time.Second,
	})
	// The first event is taken by the flusher and blocks in the sink. The
	// second fills the queue; the third must be rejected instead of blocking.
	writer.Record(Event{Tenant: "t"})
	waitFor(t, func() bool { return true })
	time.Sleep(20 * time.Millisecond)
	writer.Record(Event{Tenant: "t"})
	if writer.Record(Event{Tenant: "t"}) {
		t.Fatal("Record accepted an event with a full queue")
	}
	close(block)
	if err := writer.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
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
