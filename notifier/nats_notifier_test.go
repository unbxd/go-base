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
