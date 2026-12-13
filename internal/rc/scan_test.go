package rc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qjfoidnh/BaiduPCS-Go/baidupcs"
	"github.com/qjfoidnh/BaiduPCS-Go/requester"
)

func TestParallelRemoteScan(t *testing.T) {
	for _, mode := range []string{"list", "size", "snapshot", "fail", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var active, calls atomic.Int32
			started := make(chan struct{})
			var once sync.Once
			client := requester.NewHTTPClient()
			client.Client.Transport = fakeTransport(func(req *http.Request) (*http.Response, error) {
				dir := req.URL.Query().Get("dir")
				body := func(entries string) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Header: make(http.Header), Request: req,
						Body: io.NopCloser(strings.NewReader(`{"errno":0,"list":[` + entries + `]}`))}, nil
				}
				if dir == "/" {
					var entries []string
					for i := 0; i < 2*remoteScanParallel; i++ {
						entries = append(entries, fmt.Sprintf(`{"path":"/d%d","fs_id":%d,"isdir":1}`, i, i+1))
					}
					return body(strings.Join(entries, ","))
				}
				n := calls.Add(1)
				current := active.Add(1)
				defer active.Add(-1)
				if current > remoteScanParallel {
					t.Errorf("too many active requests: %d", current)
				}
				if current == remoteScanParallel {
					once.Do(func() { close(started) })
				}
				select {
				case <-req.Context().Done():
					return nil, req.Context().Err()
				case <-started:
				}
				if mode == "cancel" {
					cancel()
				}
				if mode == "fail" && n == 1 {
					return body(`{"path":"/wrong/child","fs_id":22}`)
				}
				if mode == "fail" || mode == "cancel" {
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				return body(fmt.Sprintf(`{"path":"%s/file","fs_id":%d,"size":2}`, dir, n+10))
			})
			r := &Remote{PCS: baidupcs.NewPCSWithClient(1, client)}
			e := Endpoint{FS: r, Root: "/"}
			switch mode {
			case "list":
				items, err := Listing(ctx, e, true, -1, Filter{})
				if err != nil || len(items) != 4*remoteScanParallel {
					t.Fatalf("items=%d, err=%v", len(items), err)
				}
				for i := 1; i < len(items); i++ {
					if items[i-1].Path >= items[i].Path {
						t.Fatal("listing not strictly sorted")
					}
				}
			case "size":
				count, total, err := DirectorySize(ctx, e, -1, Filter{})
				if err != nil || count != 2*remoteScanParallel || total != 4*remoteScanParallel {
					t.Fatalf("count=%d, total=%d, err=%v", count, total, err)
				}
			default:
				items, err := snapshot(ctx, e)
				if mode == "snapshot" {
					if err != nil || len(items) != 4*remoteScanParallel {
						t.Fatalf("snapshot=%d err=%v", len(items), err)
					}
				} else {
					if items != nil || err == nil || calls.Load() != remoteScanParallel {
						t.Fatalf("snapshot=%v err=%v calls=%d", items, err, calls.Load())
					}
					if mode == "fail" && !strings.Contains(err.Error(), "incomplete directory listing") ||
						mode == "cancel" && !errors.Is(err, context.Canceled) {
						t.Fatalf("lost original error: %v", err)
					}
				}
			}
			if active.Load() != 0 {
				t.Fatal("unjoined requests")
			}
			follow, stop := context.WithTimeout(context.Background(), time.Second)
			defer stop()
			if _, err := r.List(follow, "/"); err != nil {
				t.Fatalf("client unavailable after scan: %v", err)
			}
		})
	}
}

func TestSnapshotOwnsBorrowedEntries(t *testing.T) {
	// Some backends reuse their listing buffer for subsequent calls, even
	// for different directories. Neither the backend nor the plan may alias it.
	shared := []Entry{{Name: "same", Path: "original", Size: 7}}
	fs := &directoryFixture{children: map[string][]Entry{
		"/":  {{Name: "a", IsDir: true}, {Name: "b", IsDir: true}},
		"/a": shared, "/b": shared,
	}}
	m, err := snapshot(context.Background(), Endpoint{FS: fs, Root: "/"})
	if err != nil {
		t.Fatal(err)
	}
	if shared[0].Path != "original" {
		t.Fatal("snapshot changed a backend listing")
	}
	shared[0].Size = 0
	for _, path := range []string{"a/same", "b/same"} {
		if entry := m[path]; entry == nil || entry.Path != path || entry.Size != 7 {
			t.Fatalf("borrowed entry changed at %s: %+v", path, entry)
		}
	}
}

type comparisonCounter struct {
	*directoryFixture
	hashes atomic.Int32
}

func (f *comparisonCounter) Hash(context.Context, string) (string, error) {
	f.hashes.Add(1)
	return "same", nil
}

func TestSyncLimitPrecedesContentComparison(t *testing.T) {
	fs := &comparisonCounter{directoryFixture: &directoryFixture{children: map[string][]Entry{
		"/src":         {{Name: "same", Size: 1}},
		"/dst":         {{Name: "same", Size: 1}, {Name: "z"}, {Name: "y"}, {Name: "b", IsDir: true}, {Name: "a", IsDir: true}},
		"/dst/b":       {{Name: "child", IsDir: true}},
		"/dst/b/child": {{Name: "file"}},
	}}}
	src, dst := Endpoint{fs, "/src"}, Endpoint{fs, "/dst"}
	o := Options{MaxDelete: 1, Checksum: true}
	plan, err := BuildPlan(context.Background(), src, dst, "sync", o)
	if err == nil || !strings.Contains(err.Error(), "planned deletions 3 exceed --max-delete 1") || plan != nil || fs.hashes.Load() != 0 {
		t.Fatalf("limit check: err=%v plan=%v hash calls=%d", err, plan, fs.hashes.Load())
	}
	plan, err = BuildPlan(context.Background(), src, dst, "sync", Options{MaxDelete: 3, IgnoreExisting: true})
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, a := range plan.Actions {
		actions = append(actions, a.Kind+" "+a.Path)
	}
	want := []string{"skip same", "delete b/child/file", "delete y", "delete z", "rmdir b/child", "rmdir a", "rmdir b"}
	if !slices.Equal(actions, want) {
		t.Fatalf("plan order: got %v want %v", actions, want)
	}
}

func TestRecheckSourceRetainsInventoryAndRejectsDuplicates(t *testing.T) {
	ctx := context.Background()
	fs := &directoryFixture{children: map[string][]Entry{"/": {{Name: "a"}, {Name: "b"}}}}
	e := Endpoint{FS: fs, Root: "/"}
	original, err := snapshot(ctx, e)
	if err != nil {
		t.Fatal(err)
	}
	for _, entries := range [][]Entry{
		{{Name: "a"}, {Name: "a"}}, {{Name: "b"}}, {{Name: "a", Size: 2}, {Name: "b"}},
		{{Name: "a"}, {Name: "b", ID: "new"}}, {{Name: "a"}, {Name: "b"}, {Name: "c"}},
	} {
		fs.children["/"] = entries
		if err := recheckSource(ctx, e, original); err == nil {
			t.Fatalf("accepted change %v", entries)
		}
	}
	fs.children["/"] = []Entry{{Name: "b"}, {Name: "a"}}
	if err := recheckSource(ctx, e, original); err != nil {
		t.Fatalf("retry with unchanged entries: %v", err)
	}
}
