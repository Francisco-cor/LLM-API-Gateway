package ledger

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/metrics"
)

// Event is one provider-billed usage record. IDs are snapshots: the row must
// survive a provider or model being deleted from the configuration.
type Event struct {
	EventID          string
	RequestID        string
	IdempotencyKey   string
	Tenant           string
	APIKeyID         string
	Provider         string
	Model            string
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	CostUSD          float64
	StatusCode       int
	Latency          time.Duration
	Stream           bool
	CacheHit         bool
	CreatedAt        time.Time
}

// Sink persists a batch of events. WriteEvents must be idempotent on
// Event.EventID so a retry after a partial network failure cannot double-bill.
type Sink interface {
	WriteEvents(ctx context.Context, events []Event) error
	Ping(ctx context.Context) error
	Close()
}

// Options bounds the async writer.
type Options struct {
	QueueSize     int
	BatchSize     int
	FlushInterval time.Duration
	WriteTimeout  time.Duration
	MaxAttempts   int
	RetryDelay    time.Duration
}

// DefaultOptions mirror config defaults so embedders get the same behavior.
func DefaultOptions() Options {
	return Options{
		QueueSize:     8192,
		BatchSize:     200,
		FlushInterval: time.Second,
		WriteTimeout:  5 * time.Second,
		MaxAttempts:   3,
		RetryDelay:    500 * time.Millisecond,
	}
}

func (o Options) normalize() Options {
	def := DefaultOptions()
	if o.QueueSize <= 0 {
		o.QueueSize = def.QueueSize
	}
	if o.BatchSize <= 0 {
		o.BatchSize = def.BatchSize
	}
	if o.BatchSize > o.QueueSize {
		o.BatchSize = o.QueueSize
	}
	if o.FlushInterval <= 0 {
		o.FlushInterval = def.FlushInterval
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = def.WriteTimeout
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = def.MaxAttempts
	}
	if o.RetryDelay < 0 {
		o.RetryDelay = 0
	}
	return o
}

// Writer decouples the request path from Postgres: Record never blocks, and a
// bounded queue drops (and counts) events instead of stalling a completion.
type Writer struct {
	sink Sink
	log  *slog.Logger
	opts Options

	mu     sync.RWMutex
	closed bool
	queue  chan Event
	stop   chan struct{}
	done   chan struct{}

	closeOnce sync.Once
	closeErr  error
}

// NewWriter starts the background flusher.
func NewWriter(sink Sink, log *slog.Logger, opts Options) *Writer {
	if log == nil {
		log = slog.Default()
	}
	opts = opts.normalize()
	w := &Writer{
		sink:  sink,
		log:   log,
		opts:  opts,
		queue: make(chan Event, opts.QueueSize),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	go w.run()
	return w
}

// Record enqueues an event without blocking. It returns false when the writer
// is shutting down or the queue is full; a full queue counts and dead-letters
// the event instead of stalling the caller.
func (w *Writer) Record(event Event) bool {
	if w == nil || w.sink == nil {
		return false
	}
	if event.EventID == "" {
		event.EventID = NewEventID()
	}
	if event.CreatedAt.IsZero() {
		event.CreatedAt = time.Now().UTC()
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		metrics.LedgerEvents.WithLabelValues("rejected").Inc()
		return false
	}
	select {
	case w.queue <- event:
		metrics.LedgerEvents.WithLabelValues("queued").Inc()
		metrics.LedgerQueueDepth.Set(float64(len(w.queue)))
		return true
	default:
		metrics.LedgerEvents.WithLabelValues("dropped").Inc()
		w.deadLetter(event, "queue_full")
		return false
	}
}

// maxDeadLetterText caps the string fields so one dropped event cannot turn
// into a multi-megabyte log line.
const maxDeadLetterText = 256

// deadLetter writes the event to the log before it disappears. The line is the
// replay source: it carries the columns a manual insert needs, and the insert
// is idempotent on event_id.
func (w *Writer) deadLetter(event Event, reason string) {
	w.log.Error("usage ledger event dead-lettered",
		"event_id", event.EventID,
		"request_id", truncateText(event.RequestID),
		"tenant", truncateText(event.Tenant),
		"provider", truncateText(event.Provider),
		"model", truncateText(event.Model),
		"prompt_tokens", event.PromptTokens,
		"completion_tokens", event.CompletionTokens,
		"total_tokens", event.TotalTokens,
		"cost_usd", event.CostUSD,
		"status_code", event.StatusCode,
		"stream", event.Stream,
		"cache_hit", event.CacheHit,
		"created_at", event.CreatedAt.UTC(),
		"reason", truncateText(reason),
	)
	metrics.LedgerEvents.WithLabelValues("deadletter").Inc()
}

func truncateText(value string) string {
	if len(value) <= maxDeadLetterText {
		return value
	}
	return value[:maxDeadLetterText]
}

func (w *Writer) run() {
	ticker := time.NewTicker(w.opts.FlushInterval)
	defer ticker.Stop()
	defer close(w.done)

	batch := make([]Event, 0, w.opts.BatchSize)
	flush := func(shutdown bool) {
		if len(batch) == 0 {
			return
		}
		w.writeBatch(batch, shutdown)
		batch = batch[:0]
	}

	for {
		select {
		case event := <-w.queue:
			batch = append(batch, event)
			if len(batch) >= w.opts.BatchSize {
				flush(false)
				ticker.Reset(w.opts.FlushInterval)
			}
		case <-ticker.C:
			flush(false)
			metrics.LedgerQueueDepth.Set(float64(len(w.queue)))
		case <-w.stop:
			// Drain what is already queued, then flush. Shutdown gets one
			// attempt per batch so a broken Postgres cannot delay SIGTERM for
			// the full retry schedule.
			for {
				select {
				case event := <-w.queue:
					batch = append(batch, event)
					if len(batch) >= w.opts.BatchSize {
						flush(true)
					}
				default:
					flush(true)
					metrics.LedgerQueueDepth.Set(0)
					return
				}
			}
		}
	}
}

func (w *Writer) writeBatch(batch []Event, shutdown bool) {
	delay := w.opts.RetryDelay
	for attempt := 1; attempt <= w.opts.MaxAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), w.opts.WriteTimeout)
		start := time.Now()
		err := w.sink.WriteEvents(ctx, batch)
		cancel()
		metrics.LedgerWriteDuration.Observe(time.Since(start).Seconds())
		if err == nil {
			metrics.LedgerEvents.WithLabelValues("written").Add(float64(len(batch)))
			metrics.LedgerBatchSize.Observe(float64(len(batch)))
			return
		}
		metrics.LedgerWriteErrors.Inc()
		if shutdown || attempt == w.opts.MaxAttempts {
			metrics.LedgerEvents.WithLabelValues("failed").Add(float64(len(batch)))
			w.log.Error("usage ledger batch dropped after write failures",
				"events", len(batch),
				"attempts", attempt,
				"error", err,
			)
			reason := "write_failed"
			if shutdown {
				reason = "shutdown"
			}
			for _, event := range batch {
				w.deadLetter(event, reason)
			}
			return
		}
		w.log.Warn("usage ledger write failed; retrying",
			"events", len(batch),
			"attempt", attempt,
			"error", err,
		)
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-w.stop:
				timer.Stop()
			}
		}
		delay *= 2
	}
}

// Close drains the queue and stops the flusher. It is safe to call multiple
// times; later calls wait for the same shutdown. The context bounds how long
// the caller waits, not how long a single batch write may take.
func (w *Writer) Close(ctx context.Context) error {
	if w == nil {
		return nil
	}
	w.closeOnce.Do(func() {
		w.mu.Lock()
		w.closed = true
		close(w.stop)
		w.mu.Unlock()
		select {
		case <-w.done:
		case <-ctx.Done():
			w.closeErr = fmt.Errorf("ledger shutdown: %w", ctx.Err())
		}
	})
	return w.closeErr
}

// NewEventID returns a random RFC 4122 version 4 UUID. Generating it in Go
// keeps the migration free of the pgcrypto extension.
func NewEventID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing is not recoverable; the caller still needs an
		// identifier, and a time-based one is better than an empty unique key.
		return fmt.Sprintf("00000000-0000-4000-8000-%012x", time.Now().UnixNano()&0xffffffffffff)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ErrDisabled reports a writer configured without a sink.
var ErrDisabled = errors.New("usage ledger is disabled")
