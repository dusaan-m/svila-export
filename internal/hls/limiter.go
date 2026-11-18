package hls

import (
	"context"

	"golang.org/x/time/rate"
)

type BandwidthLimiter struct {
	limiter *rate.Limiter
	burst   int
}

func NewBandwidthLimiter(maxMbps int) *BandwidthLimiter {
	if maxMbps <= 0 {
		return &BandwidthLimiter{}
	}
	bytesPerSec := float64(maxMbps) * 1_000_000.0 / 8.0
	return NewBandwidthLimiterBytesPerSec(bytesPerSec)
}

func NewBandwidthLimiterBytesPerSec(bytesPerSec float64) *BandwidthLimiter {
	if bytesPerSec <= 0 {
		return &BandwidthLimiter{}
	}
	burst := int(bytesPerSec * 0.25)
	if burst < 1 {
		burst = 1
	}
	return &BandwidthLimiter{
		limiter: rate.NewLimiter(rate.Limit(bytesPerSec), burst),
		burst:   burst,
	}
}

func (l *BandwidthLimiter) Consume(ctx context.Context, n int) error {
	if n <= 0 {
		return nil
	}
	if l == nil || l.limiter == nil {
		return nil
	}

	remaining := n
	for remaining > 0 {
		chunk := remaining
		if chunk > l.burst {
			chunk = l.burst
		}
		if err := l.limiter.WaitN(ctx, chunk); err != nil {
			return err
		}
		remaining -= chunk
	}
	return nil
}
