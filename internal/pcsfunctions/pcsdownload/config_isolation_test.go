package pcsdownload

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/qjfoidnh/BaiduPCS-Go/baidupcs"
	"github.com/qjfoidnh/BaiduPCS-Go/internal/pcsconfig"
	"github.com/qjfoidnh/BaiduPCS-Go/pcsutil/taskframework"
	"github.com/qjfoidnh/BaiduPCS-Go/requester"
)

func TestDownloadTaskUnitUsesExplicitConfigInsteadOfUninitializedGlobal(t *testing.T) {
	previousGlobal := pcsconfig.Config
	pcsconfig.Config = pcsconfig.NewConfig("") // Uninitialized zero-value config: PanUA=="", EnableHTTPS==false.
	t.Cleanup(func() { pcsconfig.Config = previousGlobal })

	cfg := pcsconfig.NewConfig("")
	cfg.InitDefaultConfig()
	cfg.PanUA = "netdisk;custom-explicit-ua"
	cfg.EnableHTTPS = true

	unit := &DownloadTaskUnit{Config: cfg}
	client := unit.panHTTPClient()
	if client.UserAgent != cfg.PanUA {
		t.Fatalf("panHTTPClient UserAgent = %q, want %q", client.UserAgent, cfg.PanUA)
	}

	rawURL, err := url.Parse("http://d.pcs.baidu.com/file/example")
	if err != nil {
		t.Fatal(err)
	}
	FixHTTPLinkURLWithHTTPS(rawURL, cfg.EnableHTTPS)
	if rawURL.Scheme != "https" {
		t.Fatalf("FixHTTPLinkURLWithHTTPS scheme = %q, want https", rawURL.Scheme)
	}

	pcsClient := requester.NewHTTPClient()
	pcsClient.Client.Transport = downloadRoundTrip(func(req *http.Request) (*http.Response, error) {
		body := `{"urls":[{"url":"http://d.pcs.baidu.com/file/example"}]}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	pcs := baidupcs.NewPCSWithClient(1, pcsClient)
	pcs.SetUID(1)
	links, err := GetLocateDownloadLinksWithConfig(context.Background(), pcs, "/example", cfg)
	if err != nil {
		t.Fatalf("GetLocateDownloadLinksWithConfig failed: %v", err)
	}
	if len(links) != 1 || links[0].Scheme != "https" {
		t.Fatalf("locate download links = %v, want single https link", links)
	}
}

func TestDownloadTaskUnitRecordsLastFailedResult(t *testing.T) {
	unit := &DownloadTaskUnit{}
	unit.SetTaskInfo(&taskframework.TaskInfo{})
	wantErr := errors.New("HTTP 403 Forbidden")
	res := &taskframework.TaskUnitRunResult{ResultMessage: StrDownloadFailed, Err: wantErr}
	unit.OnFailed(res)
	if got := unit.LastFailedResult(); got != res || !errors.Is(got.Err, wantErr) {
		t.Fatalf("LastFailedResult = %+v, want %+v", got, res)
	}
}
