package agent

import (
	"context"
	"fmt"

	"github.com/pion/webrtc/v4"

	"github.com/guettli/agentloop/internal/webrtc/wire"
)

// sender writes wire frames to a DataChannel with backpressure: before sending
// it waits while the channel's buffered amount exceeds max, resuming when pion
// fires OnBufferedAmountLow. This keeps a large, chunked response from blowing
// up memory in the SCTP send buffer (Phase 4).
type sender struct {
	dc  *webrtc.DataChannel
	max uint64
	low chan struct{}
}

func newSender(dc *webrtc.DataChannel, max uint64) *sender {
	s := &sender{dc: dc, max: max, low: make(chan struct{}, 1)}
	dc.SetBufferedAmountLowThreshold(max / 2)
	dc.OnBufferedAmountLow(func() {
		select {
		case s.low <- struct{}{}:
		default:
		}
	})
	return s
}

// send returns a frame-writer bound to ctx, suitable for bridge.Bridge.Serve.
func (s *sender) send(ctx context.Context) func(wire.Frame) error {
	return func(f wire.Frame) error {
		b, err := f.Encode()
		if err != nil {
			return err
		}
		for s.dc.BufferedAmount() > s.max {
			select {
			case <-s.low:
			case <-ctx.Done():
				return fmt.Errorf("backpressure wait: %w", ctx.Err())
			}
		}
		return s.dc.SendText(string(b))
	}
}
