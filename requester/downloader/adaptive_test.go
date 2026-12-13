package downloader

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qjfoidnh/BaiduPCS-Go/requester"
	"github.com/qjfoidnh/BaiduPCS-Go/requester/transfer"
)

func TestRangeGrantExpandsRunningDownload(t *testing.T) {
	t.Run("finish", func(t *testing.T) { testRangeGrant(t, false) })
	t.Run("cancel-and-resume", func(t *testing.T) { testRangeGrant(t, true) })
}

func testRangeGrant(t *testing.T, resume bool) {
	const limit = 3
	data := make([]byte, 16<<20)
	for i := range data {
		data[i] = byte(i/137 + i)
	}
	var target, active, calls atomic.Int32
	var restarted atomic.Bool
	target.Store(1)
	first, all, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var started sync.Once
	unblock := sync.OnceFunc(func() { close(release) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		if call == 1 || restarted.Load() {
			if call > 1 && strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
				t.Error("resumed request repeated the first completed block")
			}
			http.ServeContent(w, r, "fixture", time.Unix(1, 0), bytes.NewReader(data))
			return
		}
		n := active.Add(1)
		defer active.Add(-1)
		if n > limit || n > target.Load() {
			t.Errorf("requests=%d grant=%d", n, target.Load())
		}
		if call == 2 {
			close(first)
		}
		if n == limit {
			started.Do(func() { close(all) })
		}
		select {
		case <-release:
			http.ServeContent(w, r, "fixture", time.Unix(1, 0), bytes.NewReader(data))
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer unblock()
	out, err := os.Create(filepath.Join(t.TempDir(), "payload"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	cfg := &Config{MaxParallel: limit, ParallelTarget: &target,
		Mode: transfer.RangeGenMode_BlockSize, CacheSize: 64 << 10, InstanceStatePath: out.Name() + ".state"}
	d := NewDownloader(server.URL, out, cfg)
	client := requester.NewHTTPClient()
	client.Client.Transport = &http.Transport{DisableKeepAlives: true}
	d.SetClient(client)
	d.SetFileContentLength(int64(len(data)))
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); err = d.ExecuteWithContext(ctx) }()
	defer func() { cancel(); unblock(); <-done }()
	select {
	case <-first:
	case <-ctx.Done():
		t.Fatal("first block did not finish")
	}
	// The sender can never lift the hard per-file limit.
	target.Store(32)
	select {
	case <-all:
	case <-ctx.Done():
		t.Fatal("idle connections were not reallocated")
	}
	wantCalls := int32(4)
	if resume {
		cancel()
		<-done
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrCheckpointSave) {
			t.Fatalf("cancel with active grant: %v", err)
		}
		restarted.Store(true)
		cfg.MaxParallel, cfg.ParallelTarget = 1, nil
		next := NewDownloader(server.URL, out, cfg)
		next.SetClient(client)
		next.SetFileContentLength(int64(len(data)))
		resumeCtx, stop := context.WithTimeout(context.Background(), 8*time.Second)
		defer stop()
		err = next.ExecuteWithContext(resumeCtx)
		wantCalls += 3 // all three in-flight ranges must still be pending
	} else {
		unblock()
		<-done
	}
	got, readErr := os.ReadFile(out.Name())
	if err != nil || readErr != nil || calls.Load() != wantCalls || !bytes.Equal(got, data) {
		t.Fatalf("download=%v read=%v requests=%d data=%d", err, readErr, calls.Load(), len(got))
	}
}

type countCheckpointFlush struct {
	*os.File
	flushes int
}

func (f *countCheckpointFlush) Sync() error {
	f.flushes++
	return f.File.Sync()
}

func TestCheckpointSkipsOnlyIdlePeriodicFlushes(t *testing.T) {
	dir := t.TempDir()
	out, err := os.Create(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	writer := &countCheckpointFlush{File: out}
	state, err := openCheckpointState(filepath.Join(dir, "state"), InstanceStateStorageFormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	mt := NewMonitor()
	mt.lazyInit()
	mt.status.SetTotalSize(10)
	mt.SetInstanceState(state)
	w := NewWorker(0, "", writer)
	w.SetRange(&transfer.Range{Begin: 0, End: 10})
	mt.Append(w)
	last := int64(-1)
	for i := 0; i < 5; i++ {
		if err := mt.checkpoint(&last); err != nil {
			t.Fatal(err)
		}
	}
	if writer.flushes != 1 {
		t.Fatalf("idle flushes=%d", writer.flushes)
	}
	if _, err := writer.WriteAt([]byte("xyz"), 0); err != nil {
		t.Fatal(err)
	}
	w.GetRange().StoreBegin(3)
	mt.status.AddDownloaded(3)
	if err := mt.checkpoint(&last); err != nil {
		t.Fatal(err)
	}
	if err := mt.saveCheckpoint(); err != nil {
		t.Fatal(err)
	}
	if writer.flushes != 3 || last != 3 {
		t.Fatalf("flushes=%d saved=%d", writer.flushes, last)
	}
	// A closed checkpoint cannot count as a successful idle save.
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
	if err := mt.checkpoint(&last); !errors.Is(err, ErrCheckpointSave) {
		t.Fatalf("lost checkpoint failure: %v", err)
	}
}

func TestCheckpointPublicationReleasesPayloadWriter(t *testing.T) {
	state, err := openCheckpointState(filepath.Join(t.TempDir(), "state"), InstanceStateStorageFormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	snapshot := &blockingCheckpointSnapshot{DownloadInstanceInfoExport: &transfer.DownloadInstanceInfoExport{},
		started: make(chan struct{}), release: make(chan struct{})}
	state.ii = snapshot
	mt := NewMonitor()
	mt.lazyInit()
	mt.status.SetTotalSize(8)
	mt.SetInstanceState(state)
	w := NewWorker(0, "", nil)
	w.SetRange(&transfer.Range{Begin: 0, End: 8})
	mt.Append(w)
	saved := make(chan error, 1)
	go func() { saved <- mt.saveCheckpoint() }()
	select {
	case <-snapshot.started:
	case <-time.After(2 * time.Second):
		close(snapshot.release)
		t.Fatal("checkpoint did not reach metadata write")
	}
	if !w.writeMu.TryLock() {
		close(snapshot.release)
		<-saved
		t.Fatal("payload writer blocked behind metadata publication")
	}
	w.GetRange().StoreBegin(4)
	mt.status.AddDownloaded(4)
	w.writeMu.Unlock()
	close(snapshot.release)
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	loaded, err := state.Load()
	if err != nil || loaded == nil || loaded.DownloadStatus.Downloaded() != 0 {
		t.Fatalf("snapshot included unflushed progress: %+v %v", loaded, err)
	}
}
