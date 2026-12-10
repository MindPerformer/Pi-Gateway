package api

import (
	"context"
	"sync"
	"time"
)

// sseDeliveryContext separates a completed SSE response from its HTTP lifetime.
// A client may close the response as soon as its terminal event is flushed,
// before the upstream stream has retained and released its WebSocket.
type sseDeliveryContext struct {
	deadline       time.Time
	hasDeadline    bool
	done           <-chan struct{}
	linkedErr      func() error
	linkedValue    func(any) any
	parentState    func() (error, error)
	cancel         context.CancelCauseFunc
	deadlineCancel context.CancelFunc
	stopParent     func()
	stopShutdown   func()
	mu             sync.Mutex
	terminalWrite  bool
	delivered      bool
}

func newSSEDeliveryContext(parent, shutdown context.Context) *sseDeliveryContext {
	base := context.WithoutCancel(parent)
	var deadlineCancel context.CancelFunc
	deadline, hasDeadline := parent.Deadline()
	if hasDeadline {
		base, deadlineCancel = context.WithDeadline(base, deadline)
	}
	ctx, cancel := context.WithCancelCause(base)
	d := &sseDeliveryContext{
		deadline: deadline, hasDeadline: hasDeadline, done: ctx.Done(),
		linkedErr: ctx.Err, linkedValue: ctx.Value,
		parentState: func() (error, error) { return parent.Err(), context.Cause(parent) },
		cancel:      cancel, deadlineCancel: deadlineCancel,
	}
	d.stopParent = watchSSEContext(parent, d.parentCanceled)
	if shutdown != nil {
		d.stopShutdown = watchSSEContext(shutdown, func() { cancel(context.Cause(shutdown)) })
		if shutdown.Err() != nil {
			cancel(context.Cause(shutdown))
		}
	}
	d.parentCanceled()
	return d
}

func watchSSEContext(ctx context.Context, callback func()) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		callback()
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}

func (d *sseDeliveryContext) parentCanceled() {
	err, cause := d.parentState()
	if err == nil || err == context.DeadlineExceeded {
		// The copied deadline remains active even during terminal delivery and
		// preserves DeadlineExceeded instead of converting it to Canceled.
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if (!d.terminalWrite && !d.delivered) || cause != context.Canceled {
		d.cancel(cause)
	}
}

func (d *sseDeliveryContext) Deadline() (time.Time, bool) {
	return d.deadline, d.hasDeadline
}

func (d *sseDeliveryContext) Done() <-chan struct{} {
	return d.done
}

func (d *sseDeliveryContext) Err() error {
	// Dispatch checks must not wait for the parent's AfterFunc to be scheduled.
	d.parentCanceled()
	return d.linkedErr()
}

func (d *sseDeliveryContext) Value(key any) any {
	return d.linkedValue(key)
}

func (d *sseDeliveryContext) beginTerminal() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.linkedErr(); err != nil {
		return err
	}
	if err, _ := d.parentState(); err != nil {
		return err
	}
	d.terminalWrite = true
	return nil
}

func (d *sseDeliveryContext) finishTerminal(delivered bool) {
	d.mu.Lock()
	d.terminalWrite = false
	d.delivered = delivered
	if !delivered {
		if err, cause := d.parentState(); err != nil && err != context.DeadlineExceeded {
			d.cancel(cause)
		}
	}
	d.mu.Unlock()
}

func (d *sseDeliveryContext) close() {
	// Stop and join without holding mu: the parent callback may be using it.
	d.stopParent()
	if d.stopShutdown != nil {
		d.stopShutdown()
	}
	d.cancel(context.Canceled)
	if d.deadlineCancel != nil {
		d.deadlineCancel()
	}
}
