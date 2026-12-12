package rc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/qjfoidnh/BaiduPCS-Go/internal/pcsfunctions/pcsdownload"
)

func TestCompletedDownloadCleansPartialsAndKeepsStateInConfigDir(t *testing.T) {
	configDir := t.TempDir()
	dstDir := t.TempDir()
	cloud := &fakeCloud{files: map[string][]byte{"/Temp/file.bin": []byte("hello world")}, id: 42}
	src := cloud.endpoint(7, "/Temp/file.bin")
	src.FS.(*Remote).ConfigDir = configDir
	dst := Endpoint{FS: &Local{}, Root: filepath.Join(dstDir, "file.bin")}

	previous := runTransferWorker
	defer func() { runTransferWorker = previous }()
	downloads, probes := 0, 0
	runTransferWorker = func(ctx context.Context, kind string, _ uint64, _, to string, _ int64) error {
		switch kind {
		case "download":
			downloads++
			reportProgress(ctx, transferProgress{Total: 11, ETag: `"etag-v1"`})
			if err := os.WriteFile(to+pcsdownload.DownloadSuffix+".lock", nil, 0600); err != nil {
				return err
			}
			return os.WriteFile(to, []byte("hello world"), 0600)
		case "probe":
			probes++
			reportProgress(ctx, transferProgress{Total: 11, ETag: `"etag-v1"`})
			return nil
		default:
			t.Fatalf("unexpected worker kind: %s", kind)
			return nil
		}
	}

	plan, err := FilePlan(context.Background(), src, dst, false, opts())
	if err != nil {
		t.Fatal(err)
	}
	res, err := Execute(context.Background(), plan, opts())
	if err != nil || res.Copied != 1 || res.Failed != 0 {
		t.Fatalf("copy failed: res=%+v err=%v", res, err)
	}

	// Destination directory must contain only the downloaded file, with no .pcsclone-partials left over.
	entries, err := os.ReadDir(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "file.bin" {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("unexpected destination entries after download: %v", names)
	}

	// Persistent lock and completion record must live under <configDir>/rc-state/downloads.
	stateDir := filepath.Join(configDir, "rc-state", "downloads")
	if locks, err := filepath.Glob(filepath.Join(stateDir, "*.lock")); err != nil || len(locks) != 1 {
		t.Fatalf("expected lock file in state dir: %v %v", locks, err)
	}
	if dones, err := filepath.Glob(filepath.Join(stateDir, "*.json.done")); err != nil || len(dones) != 1 {
		t.Fatalf("expected completion record in state dir: %v %v", dones, err)
	}

	// Subsequent planning should still verify via the completion cache in rc-state/downloads.
	plan2, err := FilePlan(context.Background(), src, dst, false, opts())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan2.Actions) != 1 || plan2.Actions[0].Kind != "skip" || probes != 1 || downloads != 1 {
		t.Fatalf("completion cache not reused: actions=%+v probes=%d downloads=%d", plan2.Actions, probes, downloads)
	}
}

func TestFailedDownloadWithoutPartialCleansEmptyStageDir(t *testing.T) {
	configDir := t.TempDir()
	dstDir := t.TempDir()
	cloud := &fakeCloud{files: map[string][]byte{"/Temp/fail.bin": []byte("payload")}, id: 50}
	src := cloud.endpoint(7, "/Temp/fail.bin")
	src.FS.(*Remote).ConfigDir = configDir
	dst := Endpoint{FS: &Local{}, Root: filepath.Join(dstDir, "fail.bin")}

	previous := runTransferWorker
	defer func() { runTransferWorker = previous }()
	runTransferWorker = func(context.Context, string, uint64, string, string, int64) error {
		return errors.New("network unreachable")
	}

	plan, err := FilePlan(context.Background(), src, dst, false, opts())
	if err != nil {
		t.Fatal(err)
	}
	res, _ := Execute(context.Background(), plan, opts())
	if res.Failed != 1 {
		t.Fatalf("expected failed transfer, got %+v", res)
	}
	if _, err := os.Stat(filepath.Join(dstDir, ".pcsclone-partials")); !os.IsNotExist(err) {
		t.Fatalf("empty .pcsclone-partials directory was not removed after failed download: %v", err)
	}
}

func TestInterruptedDownloadPreservesPartialThenCleansOnResume(t *testing.T) {
	configDir := t.TempDir()
	dstDir := t.TempDir()
	cloud := &fakeCloud{files: map[string][]byte{"/Temp/resume.bin": []byte("complete")}, id: 60}
	src := cloud.endpoint(7, "/Temp/resume.bin")
	src.FS.(*Remote).ConfigDir = configDir
	dst := Endpoint{FS: &Local{}, Root: filepath.Join(dstDir, "resume.bin")}

	previous := runTransferWorker
	defer func() { runTransferWorker = previous }()
	attempt := 0
	runTransferWorker = func(ctx context.Context, kind string, _ uint64, _, to string, _ int64) error {
		if kind != "download" {
			return nil
		}
		attempt++
		reportProgress(ctx, transferProgress{Total: 8, ETag: `"etag-resume"`})
		if attempt == 1 {
			if err := os.WriteFile(to, []byte("part"), 0600); err != nil {
				return err
			}
			if err := os.WriteFile(to+pcsdownload.DownloadSuffix, []byte("ranges"), 0600); err != nil {
				return err
			}
			return errors.New("interrupted")
		}
		_ = os.Remove(to + pcsdownload.DownloadSuffix)
		return os.WriteFile(to, []byte("complete"), 0600)
	}

	plan, err := FilePlan(context.Background(), src, dst, false, opts())
	if err != nil {
		t.Fatal(err)
	}
	res, _ := Execute(context.Background(), plan, opts())
	if res.Failed != 1 {
		t.Fatalf("expected first attempt to fail: %+v", res)
	}
	stageDir := filepath.Join(dstDir, ".pcsclone-partials")
	if !ownedStageDirectory(stageDir) {
		t.Fatal("interrupted download did not preserve owned .pcsclone-partials directory")
	}

	// Second attempt completes and removes .pcsclone-partials.
	plan2, err := FilePlan(context.Background(), src, dst, false, opts())
	if err != nil {
		t.Fatal(err)
	}
	res2, err := Execute(context.Background(), plan2, opts())
	if err != nil || res2.Copied != 1 {
		t.Fatalf("resume failed: res=%+v err=%v", res2, err)
	}
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf(".pcsclone-partials still exists after resumed download completed: %v", err)
	}
}

func TestConcurrentDownloadsKeepStageDirUntilLastFinishes(t *testing.T) {
	configDir := t.TempDir()
	dstDir := t.TempDir()
	cloud := &fakeCloud{files: map[string][]byte{
		"/Temp/a.bin": []byte("aaaa"),
		"/Temp/b.bin": []byte("bbbb"),
	}, id: 70}
	src := cloud.endpoint(7, "/Temp")
	src.FS.(*Remote).ConfigDir = configDir
	dst := Endpoint{FS: &Local{}, Root: dstDir}

	previous := runTransferWorker
	defer func() { runTransferWorker = previous }()

	// Hold download A before it writes its .part file while download B finishes completely.
	aEntered := make(chan struct{})
	bFinished := make(chan struct{})
	var bOnce sync.Once
	runTransferWorker = func(ctx context.Context, kind string, _ uint64, remotePath, to string, _ int64) error {
		if kind != "download" {
			return nil
		}
		reportProgress(ctx, transferProgress{Total: 4, ETag: `"etag"`})
		if filepath.Base(remotePath) == "a.bin" {
			close(aEntered)
			<-bFinished
			// Stage directory must still exist for A to create its .part file.
			return os.WriteFile(to, []byte("aaaa"), 0600)
		}
		<-aEntered
		err := os.WriteFile(to, []byte("bbbb"), 0600)
		go func() {
			// Signal A after B returns and triggers its cleanup/release path.
			bOnce.Do(func() { close(bFinished) })
		}()
		return err
	}

	entryA, err := src.FS.Stat(context.Background(), src.At("a.bin"))
	if err != nil {
		t.Fatal(err)
	}
	entryB, err := src.FS.Stat(context.Background(), src.At("b.bin"))
	if err != nil {
		t.Fatal(err)
	}
	plan := &Plan{
		Source:      src,
		Destination: dst,
		Actions: []Action{
			{Kind: "copy", Path: "a.bin", Source: &entryA},
			{Kind: "copy", Path: "b.bin", Source: &entryB},
		},
	}
	o := opts()
	o.Transfers = 2
	res, err := Execute(context.Background(), plan, o)
	if err != nil || res.Copied != 2 || res.Failed != 0 {
		t.Fatalf("concurrent downloads failed: res=%+v err=%v", res, err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, ".pcsclone-partials")); !os.IsNotExist(err) {
		t.Fatalf(".pcsclone-partials still exists after all concurrent downloads finished: %v", err)
	}
}

func TestCleanupStageDirectoryNeverRemovesUserOwnedDir(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".pcsclone-partials")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	cleanupStageDirectory(dir)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("unowned .pcsclone-partials directory was removed: %v", err)
	}
}
