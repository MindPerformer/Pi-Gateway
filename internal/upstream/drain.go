package upstream

import (
	"context"
	"errors"
	"net/http/httptrace"
	"sync"
	"time"
)

// DownstreamClosedError marks an actual downstream write/flush failure. Rule,
// transformation and upstream errors must not use this marker: they still abort
// immediately instead of keeping a generation alive for usage collection.
type DownstreamClosedError struct{ Err error }

func (e *DownstreamClosedError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return "downstream connection closed"
}

func (e *DownstreamClosedError) Unwrap() error { return e.Err }

type cancelDrainAbortKey struct{}
type cancelDrainKey struct{}

// WithCancelDrainAbort supplies a service-lifecycle cancellation independent of
// the client connection. Shutdown always aborts usage collection immediately.
func WithCancelDrainAbort(ctx, abort context.Context) context.Context {
	if abort == nil {
		return ctx
	}
	return context.WithValue(ctx, cancelDrainAbortKey{}, abort)
}

// cancelDrain owns only the current generation. Its timer starts once, when a
// dispatched request loses its downstream, and is never extended by events.
type cancelDrain struct {
	mu          sync.Mutex
	caller      context.Context
	ctx         context.Context
	cancel      context.CancelFunc
	deadlineEnd context.CancelFunc
	timeout     time.Duration
	control     *ResponseControl
	started     bool
	draining    bool
	finished    bool
	reason      error
	callbackErr error
	timer       *time.Timer
	watchers    []func()
	hardStops   []context.Context
}

func newCancelDrain(caller context.Context, timeout time.Duration, clientStop context.Context) *cancelDrain {
	base := context.WithoutCancel(caller)
	deadlineEnd := func() {}
	if deadline, ok := caller.Deadline(); ok {
		base, deadlineEnd = context.WithDeadline(base, deadline)
	}
	work, cancel := context.WithCancel(base)
	d := &cancelDrain{caller: caller, cancel: cancel, deadlineEnd: deadlineEnd, timeout: timeout}
	d.control, _ = caller.Value(responseControlKey{}).(*ResponseControl)
	d.ctx = context.WithValue(work, cancelDrainKey{}, d)
	d.watchers = append(d.watchers, watchDrainContext(caller, d.callerCanceled))
	if abort, _ := caller.Value(cancelDrainAbortKey{}).(context.Context); abort != nil {
		d.hardStops = append(d.hardStops, abort)
		d.watchers = append(d.watchers, watchDrainContext(abort, func() { d.hardAbort(abort.Err()) }))
		if abort.Err() != nil {
			d.hardAbort(abort.Err())
		}
	}
	if clientStop != nil {
		d.hardStops = append(d.hardStops, clientStop)
		d.watchers = append(d.watchers, watchDrainContext(clientStop, func() { d.hardAbort(clientStop.Err()) }))
		if clientStop.Err() != nil {
			d.hardAbort(clientStop.Err())
		}
	}
	if caller.Err() != nil {
		d.callerCanceled()
	}
	return d
}

// Joining an already-running callback prevents an old turn's cancellation from
// clearing ResponseControl after the next turn has bound a different socket.
func watchDrainContext(ctx context.Context, f func()) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		f()
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}

func (d *cancelDrain) callerCanceled() {
	if err := d.caller.Err(); err != nil {
		d.abandon(err)
	}
}

func (d *cancelDrain) abandon(err error) {
	d.mu.Lock()
	if d.finished {
		d.mu.Unlock()
		return
	}
	if d.reason == nil {
		d.reason = err
	}
	if !d.draining {
		if !d.started || d.ctx.Err() != nil || errors.Is(d.caller.Err(), context.DeadlineExceeded) {
			d.cancel()
		} else {
			d.draining = true
			d.timer = time.AfterFunc(d.timeout, d.cancel)
		}
	}
	d.mu.Unlock()
	if d.control != nil {
		d.control.clear()
	}
}

func (d *cancelDrain) hardAbort(err error) {
	d.mu.Lock()
	if d.finished {
		d.mu.Unlock()
		return
	}
	if d.reason == nil {
		d.reason = err
	}
	d.cancel()
	d.mu.Unlock()
	if d.control != nil {
		d.control.clear()
	}
}

func (d *cancelDrain) wrap(onEvent func(*Event) error) func(*Event) error {
	return func(event *Event) error {
		d.callerCanceled() // Do not rely on scheduling of the cancellation watcher.
		if cancelDrainAbandoned(d.ctx) {
			return nil
		}
		err := onEvent(event)
		if err == nil {
			d.callerCanceled()
			return nil
		}
		if callerErr := d.caller.Err(); callerErr != nil && errors.Is(err, callerErr) {
			// The original context can be canceled between the check above and
			// a context-aware transform/write inside the callback.
			d.abandon(callerErr)
			return nil
		}
		var closed *DownstreamClosedError
		if errors.As(err, &closed) {
			d.abandon(err)
			return nil
		}
		if err != nil {
			// A concurrent cancellation must not turn a rule failure into a
			// successful callback or silently replace its diagnostic.
			d.mu.Lock()
			d.callbackErr = err
			d.mu.Unlock()
		}
		return err
	}
}

func (d *cancelDrain) finish(err error) error {
	// Closing a socket can wake its reader before the context's AfterFunc runs.
	// Capture cancellation synchronously before disabling those observers.
	d.callerCanceled()
	for _, stop := range d.hardStops {
		if stop.Err() != nil {
			d.hardAbort(stop.Err())
		}
	}
	d.mu.Lock()
	d.finished = true
	reason, callbackErr := d.reason, d.callbackErr
	if d.timer != nil {
		d.timer.Stop()
	}
	d.mu.Unlock()
	for _, stop := range d.watchers {
		stop()
	}
	d.cancel()
	d.deadlineEnd()
	if callbackErr == nil && reason != nil {
		return reason
	}
	return err
}

func drainFromContext(ctx context.Context) *cancelDrain {
	d, _ := ctx.Value(cancelDrainKey{}).(*cancelDrain)
	return d
}

func cancelDrainAbandoned(ctx context.Context) bool {
	if d := drainFromContext(ctx); d != nil {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.reason != nil || d.caller.Err() != nil
	}
	return ctx.Err() != nil
}

// A new attempt, including HTTP fallback, is forbidden once the downstream is
// gone, even though the current generation's read context may remain alive.
func cancelDrainSendError(ctx context.Context) error {
	if d := drainFromContext(ctx); d != nil {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.reason != nil {
			return d.reason
		}
		if err := d.caller.Err(); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func beginWSDrainSend(ctx context.Context) error {
	d := drainFromContext(ctx)
	if d == nil {
		return ctx.Err()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.reason != nil {
		return d.reason
	}
	if err := d.caller.Err(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	d.started = true
	return nil
}

// A definitive request-validation rejection ends the dispatched attempt without
// a generation to drain. A replacement's dial/pool wait must remain cancellable;
// its WS write or HTTP headers will mark dispatch again. Never reset a caller's
// cancellation reason or extend an already-started drain deadline.
func finishRejectedDrainAttempt(ctx context.Context) {
	d := drainFromContext(ctx)
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.started = false
	if d.reason != nil || d.caller.Err() != nil {
		d.cancel()
	}
}

// HTTP dialing and connection-pool waits are not a dispatched generation. The
// trace is fired only after headers (or the complete request) were written.
func httpCancelDrainContext(ctx context.Context) context.Context {
	d := drainFromContext(ctx)
	if d == nil {
		return ctx
	}
	markSent := func() {
		d.mu.Lock()
		if !d.finished && d.ctx.Err() == nil {
			d.started = true
		}
		d.mu.Unlock()
		d.callerCanceled()
	}
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteHeaders: markSent,
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				markSent()
			}
		},
	})
}

func cancelDrainDeliveryContext(ctx context.Context) context.Context {
	if d := drainFromContext(ctx); d != nil {
		return d.caller
	}
	return ctx
}
