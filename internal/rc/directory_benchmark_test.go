package rc

import (
	"context"
	"fmt"
	"testing"
)

// Keep filesystem latency out of the traversal and planning measurements.
type directoryFixture struct {
	Backend
	children map[string][]Entry
	lists    int
}

func (*directoryFixture) Identity() string { return "directory-fixture" }
func (*directoryFixture) Stat(context.Context, string) (Entry, error) {
	return Entry{IsDir: true}, nil
}
func (f *directoryFixture) List(_ context.Context, dir string) ([]Entry, error) {
	f.lists++
	return f.children[dir], nil
}

func fixtureFiles(n int) []Entry {
	files := make([]Entry, n)
	for i := range files {
		files[i] = Entry{Name: fmt.Sprintf("file-%05d", i), Size: 1}
	}
	return files
}

func BenchmarkDirectorySize(b *testing.B) {
	fs := &directoryFixture{children: map[string][]Entry{"/": fixtureFiles(10000)}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		count, total, err := DirectorySize(context.Background(), Endpoint{fs, "/"}, -1, Filter{})
		if err != nil || count != 10000 || total != 10000 {
			b.Fatalf("count=%d total=%d err=%v", count, total, err)
		}
	}
}

func BenchmarkListingExcludedTree(b *testing.B) {
	fs := &directoryFixture{children: map[string][]Entry{
		"/":      {{Name: "cache", IsDir: true}, {Name: "data", IsDir: true}},
		"/cache": fixtureFiles(10000),
		"/data":  fixtureFiles(100),
	}}
	filter, err := NewFilter(nil, []string{"/cache/"}, "")
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		items, err := Listing(context.Background(), Endpoint{fs, "/"}, true, -1, filter)
		if err != nil || len(items) != 101 {
			b.Fatalf("entries=%d err=%v", len(items), err)
		}
	}
	b.ReportMetric(float64(fs.lists)/float64(b.N), "lists/op")
}

func BenchmarkRemoveEmptySiblings(b *testing.B) {
	dirs := make([]Entry, 2000)
	for i := range dirs {
		dirs[i] = Entry{Name: fmt.Sprintf("dir-%05d", i), IsDir: true}
	}
	fs := &directoryFixture{children: map[string][]Entry{"/": dirs}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := removeEmpty(context.Background(), Endpoint{fs, "/"}, false, Options{DryRun: true}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSyncPlanIgnoreExisting(b *testing.B) {
	files := fixtureFiles(10000)
	fs := &directoryFixture{children: map[string][]Entry{"/src": files, "/dst": files}}
	src, dst := Endpoint{fs, "/src"}, Endpoint{fs, "/dst"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		plan, err := BuildPlan(context.Background(), src, dst, "sync", Options{IgnoreExisting: true})
		if err != nil || len(plan.Actions) != len(files) {
			b.Fatalf("unexpected plan, err=%v", err)
		}
	}
}
