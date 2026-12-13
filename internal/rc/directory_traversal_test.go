package rc

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
)

func TestListingPrunesOnlyExcludedDirectories(t *testing.T) {
	fs := &directoryFixture{children: map[string][]Entry{
		"/":      {{Name: "data", IsDir: true}, {Name: "cache", IsDir: true}, {Name: "a.txt", Size: 2}},
		"/cache": {{Name: "hidden.txt", Size: 10}},
		"/data":  {{Name: "b.txt", Size: 3}, {Name: "c.bin", Size: 4}, {Name: "d.txt", Size: 5}},
	}}
	f, err := NewFilter([]string{"*.txt"}, []string{"/cache/"}, "")
	if err != nil {
		t.Fatal(err)
	}
	f.Files = map[string]bool{"a.txt": true, "data/b.txt": true, "data/c.bin": true, "cache/hidden.txt": true}
	e := Endpoint{fs, "/"}
	items, err := Listing(context.Background(), e, true, -1, f)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, item := range items {
		paths = append(paths, item.Path)
	}
	if fs.lists != 2 || !slices.Equal(paths, []string{"a.txt", "data", "data/b.txt"}) {
		t.Fatalf("paths=%v lists=%d", paths, fs.lists)
	}
	for _, tc := range []struct {
		depth, lists int
		count, bytes int64
	}{{1, 1, 1, 2}, {-1, 2, 2, 5}} {
		fs.lists = 0
		count, total, err := DirectorySize(context.Background(), e, tc.depth, f)
		if err != nil || count != tc.count || total != tc.bytes || fs.lists != tc.lists {
			t.Fatalf("depth=%d count=%d total=%d lists=%d err=%v", tc.depth, count, total, fs.lists, err)
		}
	}
}

func TestDirectorySizeDiscardsPartialResults(t *testing.T) {
	fs := &directoryFixture{children: map[string][]Entry{
		"/":    {{Name: "file", Size: math.MaxInt64}, {Name: "sub", IsDir: true}},
		"/sub": {{Name: "extra", Size: 1}},
	}}
	e := Endpoint{fs, "/"}
	count, total, err := DirectorySize(context.Background(), e, -1, Filter{})
	if err == nil || count != 0 || total != 0 {
		t.Fatalf("overflow: count=%d total=%d err=%v", count, total, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	count, total, err = DirectorySize(ctx, e, -1, Filter{})
	if !errors.Is(err, context.Canceled) || count != 0 || total != 0 {
		t.Fatalf("canceled: count=%d total=%d err=%v", count, total, err)
	}
}

func TestEmptyDirectoryPreviewRetainsProtectedParents(t *testing.T) {
	fs := &directoryFixture{children: map[string][]Entry{
		"/":            {{Name: "keep", IsDir: true}, {Name: "move", IsDir: true}, {Name: "mixed", IsDir: true}},
		"/keep":        {{Name: "excluded", IsDir: true}},
		"/move":        {{Name: "nested", IsDir: true}},
		"/move/nested": {{Name: "moved"}},
		"/mixed":       {{Name: "moved"}, {Name: "remaining"}},
	}}
	f, err := NewFilter(nil, []string{"/keep/excluded/"}, "")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	o := Options{DryRun: true, Filter: f, Emit: func(_, p string) { paths = append(paths, p) }}
	err = removeEmptyPlanned(context.Background(), Endpoint{fs, "/"}, true, o, nil, "move/nested/moved", "mixed/moved")
	if err != nil || !slices.Equal(paths, []string{"move/nested", "move"}) {
		t.Fatalf("paths=%v err=%v", paths, err)
	}
}
