package memory

import (
	"context"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

var _ port.ChangeFeed = (*Hub)(nil)

// ChangesBuffer is how many change batches wait for a subscriber to read
// them; a subscriber that falls further behind loses its channel.
const ChangesBuffer = 256

// Changes subscribes to the change signals the hub passes, those of other
// instances included when a link feeds the hub (port.ChangeFeed).
func (h *Hub) Changes(ctx context.Context) (<-chan port.ChangeBatch, error) {
	ch := make(chan port.ChangeBatch, ChangesBuffer)
	h.mu.Lock()
	h.feeds = append(h.feeds, ch)
	h.mu.Unlock()
	go func() {
		<-ctx.Done()
		h.mu.Lock()
		defer h.mu.Unlock()
		h.dropFeed(ch)
	}()
	return ch, nil
}

// dropFeed closes a subscriber's channel once; h.mu is held.
func (h *Hub) dropFeed(ch chan port.ChangeBatch) {
	for i, c := range h.feeds {
		if c == ch {
			h.feeds = append(h.feeds[:i], h.feeds[i+1:]...)
			close(ch)
			return
		}
	}
}

// feedChange passes a change signal to the feed subscribers; h.mu is held.
func (h *Hub) feedChange(tenant port.Tenant, a *reasonr.Arena, n reasonr.Notification) {
	if len(h.feeds) == 0 {
		return
	}
	b, ok := kind.ChangeOf(tenant, a, n)
	if !ok {
		return
	}
	for _, ch := range append([]chan port.ChangeBatch(nil), h.feeds...) {
		select {
		case ch <- b:
		default: // the subscriber cannot keep up: it learns by the closed channel
			h.dropFeed(ch)
		}
	}
}
