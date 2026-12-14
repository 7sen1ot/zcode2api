package shared

import (
	"sync"
	"sync/atomic"
)

func Wake(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Callbacks handle cancellation; concurrency stays bounded regardless of count.
func ParallelFor(count, concurrency int, work func(int)) {
	var next atomic.Int64
	var workers sync.WaitGroup
	for range min(count, max(1, concurrency)) {
		workers.Go(func() {
			for i := int(next.Add(1) - 1); i < count; i = int(next.Add(1) - 1) {
				work(i)
			}
		})
	}
	workers.Wait()
}
