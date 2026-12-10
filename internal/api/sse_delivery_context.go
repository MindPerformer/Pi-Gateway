package api

import (
	"context"
	"sync"
)

// sseDeliveryContext separates a completed SSE response from its HTTP lifetime.
// A client may close the response as soon as its terminal event is flushed,
// before the upstream stream has retained and released its WebSocket.
type sseDeliveryContext struct {
	context.Context
	parent         context.Context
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
	deadlineCancel := func() {}
	if deadline, ok := parent.Deadline(); ok {
		base, deadlineCancel = context.WithDeadline(base, deadline)
	}
	ctx, cancel := context.WithCancelCause(base)
	d := &sseDeliveryContext{
		Context: ctx, parent: parent, cancel: cancel, deadlineCancel: deadlineCancel,
		stopShutdown: func() {},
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
	if d.parent.Err() == nil || d.parent.Err() == context.DeadlineExceeded {
		// The copied deadline remains active even during terminal delivery and
		// preserves DeadlineExceeded instead of converting it to Canceled.
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	cause := context.Cause(d.parent)
	if (!d.terminalWrite && !d.delivered) || cause != context.Canceled {
		d.cancel(cause)
	}
}

func (d *sseDeliveryContext) Err() error {
	// Dispatch checks must not wait for the parent's AfterFunc to be scheduled.
	d.parentCanceled()
	return d.Context.Err()
}

func (d *sseDeliveryContext) beginTerminal() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.Context.Err(); err != nil {
		return err
	}
	if err := d.parent.Err(); err != nil {
		return err
	}
	d.terminalWrite = true
	return nil
}

func (d *sseDeliveryContext) finishTerminal(delivered bool) {
	d.mu.Lock()
	d.terminalWrite = false
	d.delivered = delivered
	if !delivered && d.parent.Err() != nil && d.parent.Err() != context.DeadlineExceeded {
		d.cancel(context.Cause(d.parent))
	}
	d.mu.Unlock()
}

func (d *sseDeliveryContext) close() {
	// Stop and join without holding mu: the parent callback may be using it.
	d.stopParent()
	d.stopShutdown()
	d.cancel(context.Canceled)
	d.deadlineCancel()
}
