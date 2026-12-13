package rc

import (
	"context"
	"sync"
)

// Limit control requests independently of the payload connection budget.
const remoteScanParallel = 4

type scanDir struct {
	rel   string
	level int
}

type scanPage struct {
	dir   scanDir
	items []Entry
	err   error
}

// Only the coordinator visits entries, so accumulators and snapshot maps
// need no locks. Local and custom backends never have concurrent List calls.
func walkDirectories(ctx context.Context, e Endpoint, parallel bool, visit func(scanDir, []Entry, func(scanDir)) error) error {
	pending := []scanDir{{level: 1}}
	enqueue := func(d scanDir) { pending = append(pending, d) }
	pop := func() scanDir {
		i := len(pending) - 1
		d := pending[i]
		pending[i] = scanDir{}
		pending = pending[:i]
		return d
	}
	remote, ok := e.FS.(*Remote)
	if !ok || !parallel {
		for len(pending) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			dir := pop()
			items, err := e.FS.List(ctx, e.At(dir.rel))
			if err != nil {
				return err
			}
			if err := visit(dir, items, enqueue); err != nil {
				return err
			}
		}
		return ctx.Err()
	}

	// Hold the legacy client lock for the scan. Only sibling list RPCs may
	// overlap. All requests finish before another operation can use the client.
	if err := remote.mu.LockContext(ctx); err != nil {
		return err
	}
	defer remote.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	// One result slot per outstanding request also lets workers exit on
	// cancellation or a visitor error, without waiting for another receive.
	results := make(chan scanPage, remoteScanParallel)
	for active := 0; active > 0 || len(pending) > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		for active < remoteScanParallel && len(pending) > 0 {
			dir := pop()
			active++
			wg.Add(1)
			go func() {
				defer wg.Done()
				items, err := remote.list(ctx, e.At(dir.rel))
				results <- scanPage{dir, items, err}
			}()
		}
		page := <-results
		active--
		if page.err != nil {
			return page.err
		}
		if err := visit(page.dir, page.items, enqueue); err != nil {
			return err
		}
	}
	return ctx.Err()
}
