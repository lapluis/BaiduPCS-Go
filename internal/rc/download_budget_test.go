package rc

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDownloadBudgetReservesQueuedFiles(t *testing.T) {
	o := Options{Transfers: 4, DownloadThreads: 8, MaxConnections: 12}
	b := newDownloadBudget(o, 7)
	for i, want := range []int{3, 3, 3, 3, 4, 6, 8} {
		got, changed := b.current()
		if got != want || got*min(7-i, o.Transfers) > o.MaxConnections {
			t.Fatalf("remaining=%d grant=%d want=%d", 7-i, got, want)
		}
		b.finish()
		next, _ := b.current()
		select {
		case <-changed:
			if next <= got {
				t.Fatal("unexpected notification")
			}
		default:
			if next != got {
				t.Fatal("missed grant")
			}
		}
	}
	o.BWLimit = 100
	if newDownloadBudget(o, 7) != nil {
		t.Fatal("rate-limited worker received extra threads")
	}
}

func TestExecuteReallocatesAfterPeerPublishes(t *testing.T) {
	cloud := &fakeCloud{files: map[string][]byte{"/Temp/a": {1}, "/Temp/b": {2}}, id: 101}
	src, dst := cloud.endpoint(1, "/Temp"), Endpoint{&Local{}, t.TempDir()}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	plan := &Plan{Source: src, Destination: dst}
	for _, name := range []string{"a", "b"} {
		entry, err := src.FS.Stat(ctx, src.At(name))
		if err != nil {
			t.Fatal(err)
		}
		plan.Actions = append(plan.Actions, Action{Kind: "copy", Path: name, Source: &entry})
	}
	previous := runTransferWorker
	defer func() { runTransferWorker = previous }()
	started := make(chan struct{})
	runTransferWorker = func(ctx context.Context, kind string, _ uint64, from, to string, _ int64) error {
		settings, _ := ctx.Value(transferSettingsKey{}).(workerSettings)
		if kind != "download" || settings.budget == nil || settings.Threads != 2 {
			return fmt.Errorf("unexpected %s worker settings: %+v", kind, settings)
		}
		if from == "/Temp/a" {
			select {
			case <-started:
			case <-ctx.Done():
				return ctx.Err()
			}
		} else {
			_, changed := settings.budget.current()
			close(started)
			select {
			case <-changed:
			case <-ctx.Done():
				return ctx.Err()
			}
			n, _ := settings.budget.current()
			data, err := os.ReadFile(dst.At("a"))
			if err != nil || n != 4 || string(data) != string(cloud.files["/Temp/a"]) {
				return fmt.Errorf("grant=%d after peer published %v: %v", n, data, err)
			}
		}
		return os.WriteFile(to, cloud.files[from], 0600)
	}
	res, err := Execute(ctx, plan, Options{Transfers: 2, DownloadThreads: 8, MaxConnections: 4})
	if err != nil || res.Copied != 2 {
		t.Fatalf("result=%+v err=%v", res, err)
	}
}

func TestWorkerThreadControl(t *testing.T) {
	b := newDownloadBudget(Options{Transfers: 3, DownloadThreads: 8, MaxConnections: 6}, 3)
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	timeout := time.AfterFunc(3*time.Second, func() { reader.CloseWithError(context.DeadlineExceeded) })
	defer timeout.Stop()
	stop := make(chan struct{})
	stopSending := sync.OnceFunc(func() { close(stop) })
	defer stopSending()
	done := make(chan struct{})
	go func() { defer close(done); b.forward(writer, 2, stop) }()
	input := bufio.NewScanner(reader)
	for _, want := range []string{"threads 3", "threads 6"} {
		b.finish()
		if !input.Scan() || input.Text() != want {
			t.Fatalf("got %q, want %q", input.Text(), want)
		}
	}
	stopSending()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("grant sender did not exit")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var target atomic.Int32
	target.Store(2)
	readWorkerControl(strings.NewReader("threads 3\nthreads 9\nthreads invalid\nthreads 1\ncancel\nthreads 6\n"), cancel, &target, 6)
	if target.Load() != 3 || ctx.Err() == nil {
		t.Fatalf("target=%d cancellation=%v", target.Load(), ctx.Err())
	}
}

func TestUploadPartsFitConnectionBudget(t *testing.T) {
	for _, tc := range []struct{ slots, budget, want int }{
		{1, 1, 1}, {1, 32, 4}, {3, 8, 2}, {4, 16, 4}, {12, 16, 1}, {4, 0, 4},
	} {
		for _, download := range []int{1, 4, 32} {
			o := Options{Transfers: tc.slots, MaxConnections: tc.budget, DownloadThreads: download}
			if got := uploadThreads(o); got != tc.want {
				t.Fatalf("slots=%d budget=%d download=%d got=%d want=%d", tc.slots, tc.budget, download, got, tc.want)
			}
		}
	}
}
