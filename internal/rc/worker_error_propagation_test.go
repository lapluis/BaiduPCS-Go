package rc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestSanitizeWorkerErrorStripsQueriesAndBoundsLength(t *testing.T) {
	raw := errors.New("GET https://d.pcs.baidu.com/file/abc?sign=SECRET_TOKEN&BDUSS=SECRET_COOKIE: 403 Forbidden\nsecond line\t" + strings.Repeat("a", 600))
	got := sanitizeWorkerError(raw)
	if strings.Contains(got, "SECRET_TOKEN") || strings.Contains(got, "SECRET_COOKIE") {
		t.Fatalf("query secrets leaked: %q", got)
	}
	if !strings.Contains(got, "https://d.pcs.baidu.com/file/abc?<redacted>") {
		t.Fatalf("expected redacted URL marker, got %q", got)
	}
	if strings.ContainsAny(got, "\r\n\t") {
		t.Fatalf("control characters not collapsed: %q", got)
	}
	if len(got) > maxWorkerErrorBytes {
		t.Fatalf("error length %d exceeds bound %d", len(got), maxWorkerErrorBytes)
	}
}

func TestWorkerErrorFramePropagatesCauseWithoutTriggeringProgress(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	progressCalls := 0
	ctx = context.WithValue(ctx, progressKey{}, func(transferProgress) { progressCalls++ })
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWorkerErrorFrameFixture$")
	cmd.Env = append(os.Environ(), "PCS_WORKER_ERROR_FRAME_FIXTURE=1")

	err := executeWorkerCommand(ctx, cmd, "download", 42)
	if err == nil {
		t.Fatal("expected error from failing worker")
	}
	if !strings.Contains(err.Error(), "download transfer failed (account 42); source retained: HTTP 403 Forbidden") {
		t.Fatalf("propagated error missing cause: %v", err)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("exit cause lost: %v", err)
	}
	if progressCalls != 0 {
		t.Fatalf("error-only frame triggered %d progress callbacks", progressCalls)
	}
}

func TestWorkerErrorFrameFixture(t *testing.T) {
	if os.Getenv("PCS_WORKER_ERROR_FRAME_FIXTURE") != "1" {
		return
	}
	fmt.Println(`@pcsclone {"Error":"HTTP 403 Forbidden"}`)
	os.Exit(1)
}
