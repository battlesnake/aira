package daemon

import "sync"

// boardNotifier is a lock-safe in-process broadcast primitive for the global
// agent messageboard. Waiters MUST capture Current() BEFORE scanning
// BoardStore.PollBoard; every committed non-idempotent board mutation calls
// Notify(), closing and replacing the active channel so every waiter holding a
// pre-scan channel wakes immediately with zero lost wakeups.
type boardNotifier struct {
	mu sync.Mutex
	ch chan struct{}
}

func newBoardNotifier() *boardNotifier {
	return &boardNotifier{ch: make(chan struct{})}
}

// Current returns the current broadcast channel. Capturing this channel before
// reading SQLite guarantees that any mutation committing after the snapshot
// closes the returned channel and wakes the caller immediately.
func (n *boardNotifier) Current() <-chan struct{} {
	n.mu.Lock()
	if n.ch == nil {
		n.ch = make(chan struct{})
	}
	ch := n.ch
	n.mu.Unlock()
	return ch
}

// Notify closes the current broadcast channel and installs a fresh open
// channel for subsequent waiters.
func (n *boardNotifier) Notify() {
	n.mu.Lock()
	if n.ch != nil {
		close(n.ch)
	}
	n.ch = make(chan struct{})
	n.mu.Unlock()
}
