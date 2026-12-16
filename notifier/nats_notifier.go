package notifier

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/unbxd/go-base/v2/errors"
	"github.com/unbxd/go-base/v2/log"
	"github.com/unbxd/go-base/v2/transport/nats"
)

type (
	writer interface {
		Write(cx context.Context, data interface{}) error
	}

	defaultWriter struct{ *natsNotifier }

	bufferedWriter struct {
		*natsNotifier

		logger log.Logger

		publish func(cx context.Context, data interface{}) error

		bufferSize int
		buffer     []interface{}
		flush      chan struct{}

		dropped atomic.Int64
		failed  atomic.Int64

		mu sync.Mutex
	}
)

const (
	dropLogEvery  = 1000
	errorLogEvery = 100
)

// Default Writer
func (dw *defaultWriter) Write(cx context.Context, data interface{}) error {
	return dw.Publish(cx, dw.natsNotifier.subject, data)
}

func newDefaultWriter(nn *natsNotifier) writer { return &defaultWriter{nn} }

// Write adds data to the buffer and asks the Producer to flush early once
// bufferSize events are waiting. If the buffer fills again while the previous
// flush is still being published (NATS slow or down), the event is dropped and
// counted, so memory stays bounded. A bufferSize <= 0 means no limit.
func (bw *bufferedWriter) Write(cx context.Context, data interface{}) error {
	bw.mu.Lock()
	if bw.bufferSize > 0 && len(bw.buffer) >= bw.bufferSize {
		bw.mu.Unlock()
		if d := bw.dropped.Add(1); d == 1 || d%dropLogEvery == 0 {
			bw.logger.Error("notifier buffer full, dropping events", log.Int64("dropped", d))
		}
		return nil
	}
	bw.buffer = append(bw.buffer, data)
	full := bw.bufferSize > 0 && len(bw.buffer) >= bw.bufferSize
	bw.mu.Unlock()

	if full {
		select {
		case bw.flush <- struct{}{}:
		default: // a flush is already pending
		}
	}
	return nil
}

// Producer runs periodically and dumps all the events on the returned channel
func (bw *bufferedWriter) Producer(
	periodicity time.Duration,
	done <-chan struct{},
) <-chan interface{} {
	var (
		datas  = make(chan interface{})
		ticker = time.NewTicker(periodicity)
	)

	go func() {
		defer ticker.Stop()
		defer close(datas)
		for {
			select {
			case <-ticker.C:
			case <-bw.flush:
			case <-done:
				return
			}

			bw.mu.Lock()
			newBuffer := bw.buffer
			bw.buffer = nil
			bw.mu.Unlock() // release lock as soon as possible

			for _, data := range newBuffer {
				select {
				case datas <- data:
				case <-done:
					return
				}
			}
		}
	}()
	return datas
}

// Worker publishes events from datas. Errors are logged here: reporting them
// back to the Producer, which is busy sending on datas, used to block every
// worker once `parallelism` publishes failed in one flush.
func (bw *bufferedWriter) Worker(
	done <-chan struct{},
	datas <-chan interface{},
) {
	go func() {
		for {
			select {
			case data, ok := <-datas:
				if !ok {
					return
				}
				err := bw.publish(context.Background(), data)
				if err == nil {
					continue
				}
				// one log per event would flood the logs during an outage
				if f := bw.failed.Add(1); f == 1 || f%errorLogEvery == 0 {
					bw.logger.Error(
						"Got error from Worker:",
						log.String("error", err.Error()),
						log.Int64("errors", f),
						log.Error(err),
					)
				}
			case <-done:
				return
			}
		}
	}()
}

func newBufferedWriter(
	logger log.Logger,
	bufferSize int,
	parallelism int,
	periodicity time.Duration,
	nn *natsNotifier,
) writer {
	if logger == nil {
		logger = log.NewNoopLogger()
	}

	bw := &bufferedWriter{
		natsNotifier: nn,
		logger:       logger,
		bufferSize:   bufferSize,
		flush:        make(chan struct{}, 1),
	}
	bw.publish = func(cx context.Context, data interface{}) error {
		return nn.Publish(cx, nn.subject, data)
	}
	bw.start(parallelism, periodicity, make(chan struct{}))
	return bw
}

func (bw *bufferedWriter) start(
	parallelism int, periodicity time.Duration, done <-chan struct{},
) {
	datach := bw.Producer(periodicity, done)
	for i := 0; i < parallelism; i++ {
		bw.Worker(done, datach)
	}
}

type (
	Option  func(*natsNotifier)
	Encoder nats.PublishMessageEncoder

	natsNotifier struct {
		*nats.Publisher

		writer writer

		opts    []nats.PublisherOption
		subject string
	}
)

func (nn *natsNotifier) Notify(
	cx context.Context, data interface{},
) error {
	return nn.writer.Write(
		cx,
		data,
	)
}

// Options

func WithSubjectPrefix(prefix string) Option {
	return func(nn *natsNotifier) {
		nn.opts = append(
			nn.opts,
			nats.WithPublisherSubjectPrefix(prefix),
		)
	}
}

func WithMessageEncoder(fn Encoder) Option {
	return func(p *natsNotifier) {
		p.opts = append(
			p.opts,
			nats.WithPublishMessageEncoder(
				nats.PublishMessageEncoder(fn),
			),
		)
	}
}

// WithPublisherOptions passes options to the underlying NATS publisher, for
// example nats.WithCustomPublisherMaxReconnect to override the notifier's
// default of reconnecting forever.
func WithPublisherOptions(opts ...nats.PublisherOption) Option {
	return func(nn *natsNotifier) {
		nn.opts = append(nn.opts, opts...)
	}
}

// WithBufferedWriter publishes events in the background: every periodicity,
// or as soon as bufferSize events are waiting, `parallelism` workers publish
// them. Events that arrive while the buffer is full are dropped.
func WithBufferedWriter(
	logger log.Logger,
	bufferSize int,
	parallelism int,
	periodicity time.Duration,
) Option {
	return func(nn *natsNotifier) {
		nn.writer = newBufferedWriter(
			logger, bufferSize, parallelism, periodicity, nn,
		)
	}
}

// NewNotifier returns a default implementation of Notifier, which
// relies on NATS to publish the events.
// Any future implementation should name itself as `New<type>Notifier`
func NewNotifier(
	connstr string,
	subject string,
	options ...Option,
) (Notifier, error) {
	nn := &natsNotifier{
		subject: subject,
		// nats.go otherwise closes the connection for good after 60 failed
		// reconnects (about 2 minutes) and every later publish fails.
		opts: []nats.PublisherOption{nats.WithCustomPublisherMaxReconnect(-1)},
	}
	nn.writer = newDefaultWriter(nn)

	for _, fn := range options {
		fn(nn)
	}

	pub, err := nats.NewPublisher(
		connstr, nn.opts...,
	)

	if err != nil {
		return nil, errors.Wrap(
			err,
			"failed to create publisher",
		)
	}

	nn.Publisher = pub
	return nn, nil
}
