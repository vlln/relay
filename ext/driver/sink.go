package driver

import (
	"sync"

	"relay/pkg/relay"
)

// CoalescingSink wraps an EgressSink with a non-blocking FIFO pump that coalesces
// adjacent streaming text deltas for the same block (up to 64 KiB per coalesced chunk).
type CoalescingSink struct {
	sink     relay.EgressSink
	mu       sync.Mutex
	cond     *sync.Cond
	idle     *sync.Cond
	queue    []relay.Event
	flushing bool
	closed   bool
	done     chan struct{}
}

// NewCoalescingSink starts a background FIFO coalescing pump forwarding events to sink.
func NewCoalescingSink(sink relay.EgressSink) *CoalescingSink {
	p := &CoalescingSink{sink: sink, done: make(chan struct{})}
	p.cond = sync.NewCond(&p.mu)
	p.idle = sync.NewCond(&p.mu)
	go p.run()
	return p
}

func intPtrEq(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Emit enqueues ev without blocking the caller, coalescing adjacent same-block deltas.
func (p *CoalescingSink) Emit(ev relay.Event) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	if ev.Type == "delta" && len(p.queue) > 0 {
		last := &p.queue[len(p.queue)-1]
		if last.Type == "delta" && len(last.Text) < 64*1024 &&
			intPtrEq(last.BlockIndex, ev.BlockIndex) &&
			last.BlockType == ev.BlockType &&
			last.ToolUseID == ev.ToolUseID &&
			last.ToolName == ev.ToolName {
			last.Text += ev.Text
			p.mu.Unlock()
			return
		}
	}
	p.queue = append(p.queue, ev)
	p.cond.Signal()
	p.mu.Unlock()
}

func (p *CoalescingSink) run() {
	defer close(p.done)
	for {
		p.mu.Lock()
		for len(p.queue) == 0 && !p.closed {
			p.cond.Wait()
		}
		if len(p.queue) == 0 && p.closed {
			p.mu.Unlock()
			return
		}
		batch := p.queue
		p.queue = nil
		p.flushing = true
		p.mu.Unlock()

		for i := range batch {
			p.sink.Emit(batch[i])
		}

		p.mu.Lock()
		p.flushing = false
		if len(p.queue) == 0 {
			p.idle.Broadcast()
		}
		p.mu.Unlock()
	}
}

// Flush blocks until all previously emitted events have been delivered to the underlying sink.
func (p *CoalescingSink) Flush() {
	p.mu.Lock()
	for len(p.queue) > 0 || p.flushing {
		p.idle.Wait()
	}
	p.mu.Unlock()
}

// Close drains all queued events and stops the background pump goroutine.
func (p *CoalescingSink) Close() {
	p.mu.Lock()
	p.closed = true
	p.cond.Broadcast()
	p.mu.Unlock()
	<-p.done
}
