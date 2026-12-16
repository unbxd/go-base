package notifier

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unbxd/go-base/v2/log"
)

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

func (bw *bufferedWriter) buffered() int {
	bw.mu.Lock()
	defer bw.mu.Unlock()
	return len(bw.buffer)
}

// More failed publishes in one flush than there are workers used to block
// every worker on the error channel and the producer on the data channel,
// so nothing was published again and the buffer grew without bound.
func TestBufferedWriterKeepsPublishingAfterMoreErrorsThanWorkers(t *testing.T) {
	const (
		parallelism = 2
		failing     = 10
		succeeding  = 50
	)

	var published atomic.Int64
	bw := &bufferedWriter{logger: log.NewNoopLogger()}
	bw.publish = func(_ context.Context, data interface{}) error {
		if data.(int) < failing {
			return errors.New("nats: maximum payload exceeded")
		}
		published.Add(1)
		return nil
	}

	done := make(chan struct{})
	defer close(done)
	bw.start(parallelism, 10*time.Millisecond, done)

	for i := 0; i < failing; i++ {
		_ = bw.Write(context.Background(), i)
	}
	time.Sleep(50 * time.Millisecond) // let the failing events flush first

	for i := failing; i < failing+succeeding; i++ {
		_ = bw.Write(context.Background(), i)
	}

	if !waitFor(t, 2*time.Second, func() bool { return published.Load() == succeeding }) {
		t.Fatalf("published %d of %d events after %d failures; %d still buffered (writer deadlocked)",
			published.Load(), succeeding, failing, bw.buffered())
	}
}

type countingLogger struct {
	log.Logger
	errors atomic.Int64
}

func (l *countingLogger) Error(string, ...log.Field) { l.errors.Add(1) }

func newTestWriter(logger log.Logger, bufferSize int, publish func(context.Context, interface{}) error) *bufferedWriter {
	return &bufferedWriter{logger: logger, bufferSize: bufferSize, flush: make(chan struct{}, 1), publish: publish}
}

// bufferSize events waiting trigger a flush without waiting for the period.
func TestBufferedWriterFlushesEarlyWhenBufferIsFull(t *testing.T) {
	const bufferSize = 10
	var published atomic.Int64
	bw := newTestWriter(log.NewNoopLogger(), bufferSize, func(context.Context, interface{}) error {
		published.Add(1)
		return nil
	})
	done := make(chan struct{})
	defer close(done)
	bw.start(2, time.Hour, done)

	for i := 0; i < bufferSize; i++ {
		_ = bw.Write(context.Background(), i)
	}

	if !waitFor(t, 2*time.Second, func() bool { return published.Load() == bufferSize }) {
		t.Fatalf("published %d of %d events before the period elapsed", published.Load(), bufferSize)
	}
}

// With publishing stuck, Write must return at once and memory must stay
// bounded: one batch being handed out plus a full buffer, the rest dropped.
func TestBufferedWriterDropsWhenFullAndPublishingIsStuck(t *testing.T) {
	const bufferSize, events = 5, 100
	block := make(chan struct{})
	defer close(block)
	bw := newTestWriter(log.NewNoopLogger(), bufferSize, func(context.Context, interface{}) error {
		<-block
		return nil
	})
	done := make(chan struct{})
	defer close(done)
	bw.start(1, time.Hour, done)

	start := time.Now()
	for i := 0; i < events; i++ {
		_ = bw.Write(context.Background(), i)
	}

	if took := time.Since(start); took > time.Second {
		t.Fatalf("%d writes took %s with publishing stuck", events, took)
	}
	if n := bw.buffered(); n > bufferSize {
		t.Fatalf("buffered %d events, want at most %d", n, bufferSize)
	}
	if min := int64(events - 2*bufferSize); bw.dropped.Load() < min {
		t.Fatalf("dropped %d events, want at least %d", bw.dropped.Load(), min)
	}
}

// Every failed publish is counted, but only the 1st and every errorLogEvery-th is logged.
func TestBufferedWriterRateLimitsErrorLogs(t *testing.T) {
	const failures = 2*errorLogEvery + 50
	logger := &countingLogger{}
	bw := newTestWriter(logger, 0, func(context.Context, interface{}) error {
		return errors.New("nats: connection closed")
	})
	done := make(chan struct{})
	defer close(done)
	bw.start(1, 10*time.Millisecond, done)

	for i := 0; i < failures; i++ {
		_ = bw.Write(context.Background(), i)
	}

	if !waitFor(t, 2*time.Second, func() bool { return bw.failed.Load() == failures }) {
		t.Fatalf("counted %d failures, want %d", bw.failed.Load(), failures)
	}
	if got := logger.errors.Load(); got != 3 {
		t.Fatalf("logged %d errors for %d failures, want 3", got, failures)
	}
}
