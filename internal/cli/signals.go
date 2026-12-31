package cli

import (
	"context"
	"os"
	"os/signal"
	"sync"
)

// notifyTerminationSignals is the production signal registration for an
// interactive login session. The channel is buffered so that a first signal
// cancels the session while a second one can still be observed and turned back
// into the default terminating disposition.
func notifyTerminationSignals() (<-chan os.Signal, func()) {
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, terminationSignals()...)
	var once sync.Once
	stop := func() {
		once.Do(func() {
			signal.Stop(ch)
		})
	}
	return ch, stop
}

// redeliverSignal is the platform-specific second-signal strategy. It is a
// variable so tests can observe the second-signal path without sending a real
// terminating signal to the test process. Linux and macOS reset the signal and
// re-deliver it with the default disposition; Windows forces an immediate exit
// because console interrupts cannot be re-delivered through os.Process.Signal
// there.
var redeliverSignal = redeliverTerminationSignal

// interactiveContext derives a context that is canceled by the first
// termination signal received on the channel returned by notify. The returned
// stop function cancels the derived context, stops the watcher goroutine and
// unregisters the signals. A second signal is re-delivered with the default
// disposition (see redeliverSignal) instead of being absorbed.
//
// Raw-mode Ctrl+C is delivered to the remote shell as a byte by the console
// relay, not as a signal; these are signals sent from outside the terminal or
// by the OS. The caller must always invoke stop.
func interactiveContext(parent context.Context, notify func() (<-chan os.Signal, func())) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	if notify == nil {
		notify = notifyTerminationSignals
	}
	sigCh, stopNotify := notify()
	if stopNotify == nil {
		stopNotify = func() {}
	}
	var done chan struct{}
	if sigCh != nil {
		done = make(chan struct{})
	}
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			cancel()
			if done != nil {
				close(done)
			}
			stopNotify()
		})
	}
	if sigCh == nil {
		// The injected source never delivers signals.
		return ctx, stop
	}

	go func() {
		select {
		case <-sigCh:
			cancel()
		case <-done:
			return
		}
		// The first signal has been turned into context cancellation so the
		// backend can restore local terminal state. A second signal is not
		// swallowed: re-deliver it with the default disposition so a stuck
		// cleanup can still be terminated.
		select {
		case again := <-sigCh:
			if again != nil {
				redeliverSignal(again)
			}
		case <-done:
		}
	}()

	return ctx, stop
}
