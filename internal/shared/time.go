package shared

import (
	"context"
	"time"
)

func NowMS() int64 { return time.Now().UnixMilli() }

func Ms(n any) time.Duration { return time.Duration(Num(n) * float64(time.Millisecond)) }

func Pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(max(d, time.Millisecond))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func MaxTime(first, second time.Time) time.Time {
	if first.After(second) {
		return first
	}
	return second
}
