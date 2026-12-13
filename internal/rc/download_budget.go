package rc

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Reserve an equal share for every slot that may still need to run, including
// queued files. Only completed actions release a share. Grants therefore never
// shrink, even when a worker retries or starts a checksum download.
type downloadBudget struct {
	mu                              sync.Mutex
	remaining, connections, ceiling int
	threads                         int
	changed                         chan struct{}
}

func newDownloadBudget(o Options, jobs int) *downloadBudget {
	initial := downloadThreads(o)
	o.Transfers = 1
	ceiling := downloadThreads(o)
	if jobs < 2 || initial >= ceiling || o.BWLimit > 0 {
		return nil
	}
	connections := o.MaxConnections
	if connections < 1 {
		connections = 16
	}
	return &downloadBudget{remaining: jobs, connections: connections, ceiling: ceiling,
		threads: initial, changed: make(chan struct{})}
}

func (b *downloadBudget) finish() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.remaining--
	if b.remaining <= 0 {
		return
	}
	threads := min(b.ceiling, b.connections/b.remaining)
	if threads > b.threads {
		b.threads = threads
		close(b.changed)
		b.changed = make(chan struct{})
	}
}

func (b *downloadBudget) current() (int, <-chan struct{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.threads, b.changed
}

// The control pipe already handles cancellation. At most 31 small grants
// are sent per process. A closed pipe during normal shutdown is harmless.
func (b *downloadBudget) forward(w io.Writer, initial int, stop <-chan struct{}) {
	for {
		threads, changed := b.current()
		if threads > initial {
			if _, err := fmt.Fprintln(w, "threads", threads); err != nil {
				return
			}
			initial = threads
		}
		select {
		case <-stop:
			return
		case <-changed:
		}
	}
}

func readWorkerControl(input io.Reader, cancel context.CancelFunc, target *atomic.Int32, limit int) {
	defer cancel()
	scanner := bufio.NewScanner(input)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "cancel" {
			return
		}
		if value, ok := strings.CutPrefix(line, "threads "); ok {
			n, err := strconv.Atoi(value)
			if err == nil && n <= limit && n > int(target.Load()) {
				target.Store(int32(n))
			}
		}
	}
}
