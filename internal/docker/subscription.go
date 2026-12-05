package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"
)

// Subscription is a live stream of container start and die events, reduced to
// a "something changed" signal.
type Subscription struct {
	events chan struct{}
	done   chan struct{}
	// err is written once, before done is closed.
	err error
}

// Events delivers a value after one or more container events arrived. The
// channel holds at most one pending signal: a burst of events collapses into
// a single wake-up.
func (s *Subscription) Events() <-chan struct{} { return s.events }

// Done is closed when the stream has ended, for whatever reason.
func (s *Subscription) Done() <-chan struct{} { return s.done }

// Err reports why the stream ended. It must be called only after Done is
// closed. Nil means the engine ended the stream cleanly, which still means
// the subscription is over.
func (s *Subscription) Err() error { return s.err }

// Subscribe opens the event stream. It returns once the engine has answered
// the request, so a container list taken afterwards cannot miss a change.
//
// Only a timeout is returned as an error. Every other failure, including a
// request the engine refused outright, is reported through Done and Err a
// moment later: the SDK signals "answered" before it delivers the error, so
// there is no race-free way to tell the two apart here.
//
// The stream and its goroutine live until ctx is cancelled or the stream
// ends; the goroutine closes Done on its way out.
func (c *Client) Subscribe(ctx context.Context) (*Subscription, error) {
	streamCtx, cancel := context.WithCancel(ctx)

	// Events blocks until the response headers arrive, and the deadline must
	// cover only that part: a context timeout would also kill the
	// established stream. So the timer cancels the context and is disarmed
	// as soon as the stream is up.
	timer := time.AfterFunc(c.timeouts.subscribe, cancel)
	filters := make(client.Filters).
		Add("type", string(events.ContainerEventType)).
		Add("event", string(events.ActionStart), string(events.ActionDie))
	stream := c.api.Events(streamCtx, client.EventsListOptions{Filters: filters})
	if !timer.Stop() {
		cancel()
		return nil, fmt.Errorf("subscribing to docker events: no answer in %v: %w",
			c.timeouts.subscribe, context.DeadlineExceeded)
	}

	sub := &Subscription{
		events: make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	go sub.pump(stream, cancel)
	return sub, nil
}

func (s *Subscription) pump(stream client.EventsResult, cancel context.CancelFunc) {
	defer close(s.done)
	defer cancel()
	for {
		select {
		case <-stream.Messages:
			select {
			case s.events <- struct{}{}:
			default:
			}
		case err := <-stream.Err:
			// The client reports a clean end of the stream as io.EOF.
			if err != nil && !errors.Is(err, io.EOF) {
				s.err = fmt.Errorf("docker event stream: %w", err)
			}
			return
		}
	}
}
