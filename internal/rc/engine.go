package rc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

type Options struct {
	ShowProgress                                       bool
	DryRun, Checksum, SizeOnly, IgnoreExisting, Update bool
	CreateEmptyDirs, DeleteEmptyDirs, DeleteExcluded   bool
	Transfers, Checkers, Retries, MaxDelete            int
	DownloadThreads, MaxConnections                    int
	BWLimit                                            int64
	Filter                                             Filter
	Emit                                               func(string, string)
	Progress                                           func(ProgressSnapshot)
}
type Action struct {
	Kind, Path, Reason  string
	Source, Destination *Entry
}
type Plan struct {
	Source, Destination Endpoint
	Actions             []Action
	Move                bool
	SourceSnapshot      inventory
}
type Result struct {
	Copied, Skipped, Deleted, Failed int
	Canceled, Pending                int
	Bytes                            int64
}

type comparisonParallelKey struct{}

// Entries are immutable after capture. Plans share them with their snapshots
// instead of allocating a second copy of every source and destination entry.
type inventory map[string]*Entry

func snapshot(ctx context.Context, e Endpoint) (inventory, error) {
	root, err := e.FS.Stat(ctx, e.Root)
	if err != nil {
		return nil, err
	}
	return snapshotDirectory(ctx, e, root)
}

func snapshotDirectory(ctx context.Context, e Endpoint, root Entry) (inventory, error) {
	if !root.IsDir {
		return nil, errors.New("directory expected")
	}
	var out inventory
	err := walkDirectories(ctx, e, true, func(dir scanDir, items []Entry, enqueue func(scanDir)) error {
		if out == nil {
			out = make(inventory, len(items))
		}
		// Our backends allocate a fresh slice per directory. Retain that
		// storage as the snapshot. Other backends may return borrowed data.
		switch e.FS.(type) {
		case *Local, *Remote:
		default:
			items = slices.Clone(items)
		}
		for i := range items {
			if err := ctx.Err(); err != nil {
				return err
			}
			v := &items[i]
			name, err := listingPath(dir.rel, v.Name)
			if err != nil {
				return err
			}
			if _, ok := out[name]; ok {
				return fmt.Errorf("duplicate path %s", name)
			}
			v.Path = name
			out[name] = v
			if v.IsDir {
				enqueue(scanDir{rel: name, level: dir.level + 1})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// A deletion preflight only needs to remember which original paths were
// seen. Never replace or consume the plan's inventory, even on a failed scan.
func recheckSource(ctx context.Context, e Endpoint, original inventory) error {
	root, err := e.FS.Stat(ctx, e.Root)
	if err != nil {
		return err
	}
	changed := errors.New("source tree changed; deletion blocked")
	if !root.IsDir {
		return changed
	}
	seen := make(map[string]struct{}, len(original))
	err = walkListing(ctx, e, true, -1, Filter{}, func(cur Entry) error {
		old := original[cur.Path]
		if old == nil || cur.IsDir != old.IsDir || !sameIdentity(cur, *old) ||
			(!cur.IsDir && (cur.Size != old.Size || !cur.ModTime.Equal(old.ModTime))) {
			return changed
		}
		if _, dup := seen[cur.Path]; dup {
			return changed
		}
		seen[old.Path] = struct{}{}
		return nil
	})
	if err != nil {
		return err
	}
	if len(seen) != len(original) {
		return changed
	}
	return ctx.Err()
}

func sortedKeys(m inventory) []string {
	keys := make([]string, 0, len(m))
	for p := range m {
		keys = append(keys, p)
	}
	sort.Strings(keys)
	return keys
}

// Filter once before sorting and Windows collision checks. Keep the complete
// source inventory for deletion safety, including every protected path.
func selectedKeys(ctx context.Context, source inventory, o Options) ([]string, error) {
	capacity := len(source)
	if o.Filter.Files != nil {
		capacity = min(capacity, len(o.Filter.Files))
	}
	keys := make([]string, 0, capacity)
	for name, entry := range source {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.IsDir {
			if !o.CreateEmptyDirs || !o.Filter.MatchDirectory(name) {
				continue
			}
		} else if !o.Filter.Match(name) {
			continue
		}
		keys = append(keys, name)
	}
	sort.Strings(keys)
	return keys, nil
}

// Reject an over-limit sync before comparing file contents. Only paths
// scheduled for removal need sorting. Directories follow their children.
func syncRemovals(ctx context.Context, source, dest inventory, o Options) (files, dirs []string, err error) {
	count := 0
	for name, entry := range dest {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		_, exists := source[name]
		if entry.IsDir {
			if !exists && (o.DeleteExcluded || o.Filter.MatchDirectory(name)) {
				dirs = append(dirs, name)
			}
			continue
		}
		if exists && (!o.DeleteExcluded || o.Filter.Match(name)) {
			continue
		}
		if !o.DeleteExcluded && !o.Filter.Match(name) {
			continue
		}
		count++
		if o.MaxDelete < 0 || count <= o.MaxDelete {
			files = append(files, name)
		}
	}
	if o.MaxDelete >= 0 && count > o.MaxDelete {
		return nil, nil, fmt.Errorf("planned deletions %d exceed --max-delete %d", count, o.MaxDelete)
	}
	sort.Strings(files)
	sort.Slice(dirs, func(i, j int) bool {
		if len(dirs[i]) == len(dirs[j]) {
			return dirs[i] < dirs[j]
		}
		return len(dirs[i]) > len(dirs[j])
	})
	return files, dirs, nil
}

func validatePair(a, b Endpoint) error {
	if err := ValidateDestination(b); err != nil {
		return err
	}
	if a.FS.Identity() != b.FS.Identity() {
		return nil
	}
	x, y := strings.TrimRight(filepath.ToSlash(a.Root), "/"), strings.TrimRight(filepath.ToSlash(b.Root), "/")
	overlap := x == y || strings.HasPrefix(x, y+"/") || strings.HasPrefix(y, x+"/")
	if a.FS.Identity() == "local" {
		var err error
		overlap, err = localPathsOverlap(x, y)
		if err != nil {
			return err
		}
	}
	if overlap {
		return errors.New("source and destination overlap")
	}
	if _, local := a.FS.(*Local); local {
		if _, local = b.FS.(*Local); local {
			return validateLocalOverlap(a.Root, b.Root)
		}
	}
	return nil
}

// Lexical comparisons miss Windows path aliases and hard links. Compare each
// existing root with the other path and its ancestors, including when a new
// destination is nested beneath an alias of the source directory.
func validateLocalOverlap(a, b string) error {
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		root, err := os.Stat(pair[0])
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for p := pair[1]; ; p = filepath.Dir(p) {
			info, err := os.Stat(p)
			if err == nil && os.SameFile(root, info) {
				return errors.New("source and destination overlap (same filesystem object)")
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if filepath.Dir(p) == p {
				break
			}
		}
	}
	return nil
}

// ValidateDestination checks local target names before previewing or executing
// a write. Remote paths retain their backend's naming rules.
func ValidateDestination(e Endpoint) error {
	if _, local := e.FS.(*Local); local {
		return validLocalPath(e.Root)
	}
	return nil
}

// Validate components after the volume separately: drive and UNC prefixes are
// path syntax, while every directory and filename must be representable.
func validLocalPath(p string) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	p = localCleanPath(p)
	p = strings.TrimLeft(p[len(localVolumeName(p)):], `/\`)
	if p == "" || p == "." {
		return nil
	}
	return validLocalName(filepath.ToSlash(p))
}

func validLocalName(p string) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	for _, n := range strings.Split(p, "/") {
		if strings.ContainsAny(n, `<>:"\|?*`) || strings.TrimRight(n, ". ") != n || strings.ContainsFunc(n, func(r rune) bool { return r < 32 }) {
			return fmt.Errorf("unsupported Windows filename %q", n)
		}
		// Device aliases also apply before an extension and after trimming base
		// spaces. Let the Windows path library cover console names and superscript
		// port digits; an empty base is valid for ordinary dotfiles.
		base := strings.TrimRight(strings.SplitN(n, ".", 2)[0], " ")
		if base != "" && !filepath.IsLocal(base) {
			return fmt.Errorf("reserved Windows filename %q", n)
		}
	}
	return nil
}
func same(ctx context.Context, src, dst Endpoint, p string, a, b Entry, o Options) (equal bool, compareErr error) {
	defer func() {
		if compareErr == nil {
			compareErr = unchanged(ctx, src, p, &a)
		}
		if compareErr == nil {
			compareErr = unchanged(ctx, dst, p, &b)
		}
		if compareErr != nil {
			equal = false
		}
	}()
	if a.Size != b.Size {
		return false, nil
	}
	if o.SizeOnly {
		return true, nil
	}
	if !o.Checksum {
		if sr, ok := src.FS.(*Remote); ok {
			if _, local := dst.FS.(*Local); local {
				if verified, err := verifiedDownloadedFile(ctx, sr, src.At(p), dst.At(p), a, b); err != nil || verified {
					return verified, err
				}
			}
		}
	}
	parallel, _ := ctx.Value(comparisonParallelKey{}).(int)
	ctx = hashContext(ctx, o, parallel)
	x, err := src.FS.Hash(ctx, src.At(p))
	if err != nil {
		return false, err
	}
	y, err := dst.FS.Hash(ctx, dst.At(p))
	return x == y, err
}
func BuildPlan(ctx context.Context, src, dst Endpoint, mode string, o Options) (*Plan, error) {
	if err := validatePair(src, dst); err != nil {
		return nil, err
	}
	sm, err := snapshot(ctx, src)
	if err != nil {
		return nil, fmt.Errorf("source scan: %w", err)
	}
	dm := inventory{}
	p := &Plan{Source: src, Destination: dst, Move: mode == "move"}
	root, statErr := dst.FS.Stat(ctx, dst.Root)
	if statErr == nil {
		dm, err = snapshotDirectory(ctx, dst, root)
		if err != nil {
			return nil, fmt.Errorf("destination scan: %w", err)
		}
	} else if errors.Is(statErr, os.ErrNotExist) {
		p.Actions = append(p.Actions, Action{Kind: "mkdir", Path: ""})
	} else {
		return nil, statErr
	}
	var deleteFiles, deleteDirs []string
	if mode == "sync" {
		deleteFiles, deleteDirs, err = syncRemovals(ctx, sm, dm, o)
		if err != nil {
			return nil, err
		}
	}
	keys, err := selectedKeys(ctx, sm, o)
	if err != nil {
		return nil, err
	}
	if _, local := dst.FS.(*Local); local {
		if err := validateSelectedLocalPaths(keys, dm); err != nil {
			return nil, err
		}
	}
	if o.CreateEmptyDirs {
		files := keys[:0]
		for _, k := range keys {
			if !sm[k].IsDir {
				files = append(files, k)
				continue
			}
			if d, exists := dm[k]; exists {
				if !d.IsDir {
					return nil, fmt.Errorf("file/directory conflict: %s", k)
				}
			} else {
				p.Actions = append(p.Actions, Action{Kind: "mkdir", Path: k})
			}
		}
		keys = files
	}
	firstFile := len(p.Actions)
	p.Actions = slices.Grow(p.Actions, len(keys)+len(deleteFiles)+len(deleteDirs))
	comparisons := 0
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s := sm[k]
		d, exists := dm[k]
		for parent := snapshotParent(k); parent != ""; parent = snapshotParent(parent) {
			if d, ok := dm[parent]; ok && !d.IsDir {
				return nil, fmt.Errorf("file blocks target directory: %s", parent)
			}
		}
		a := Action{Kind: "copy", Path: k, Source: s}
		if exists {
			if d.IsDir {
				return nil, fmt.Errorf("file/directory conflict: %s", k)
			}
			a.Destination = d
			if o.IgnoreExisting {
				a.Kind = "skip"
				a.Reason = "ignore-existing"
			} else if o.Update && d.ModTime.After(s.ModTime) {
				a.Kind = "skip"
				a.Reason = "destination-newer"
			} else {
				comparisons++
			}
		}
		p.Actions = append(p.Actions, a)
	}
	candidates := p.Actions[firstFile:]
	if err := validatePlannedBytes(candidates); err != nil {
		return nil, err
	}
	// Bounded parallel comparison. No mutations occur until every comparison succeeds.
	budget := o.MaxConnections
	if budget < 1 {
		budget = 16
	}
	n := min(max(1, o.Checkers), budget, comparisons)
	// Every active content worker needs at least one byte/s of integer quota.
	if !o.SizeOnly && o.BWLimit > 0 && o.BWLimit < int64(n) {
		n = int(o.BWLimit)
	}
	compareCtx := context.WithValue(ctx, comparisonParallelKey{}, n)
	jobs := make(chan int)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var compareErr error
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if ctx.Err() != nil {
					continue
				}
				a := &candidates[i]
				equal, e := same(compareCtx, src, dst, a.Path, *a.Source, *a.Destination, o)
				if e != nil {
					mu.Lock()
					compareErr = errors.Join(compareErr, fmt.Errorf("compare %s: %w", a.Path, e))
					mu.Unlock()
				} else if equal {
					a.Kind = "skip"
					a.Reason = "identical"
				}
			}
		}()
	}
dispatchComparisons:
	for i := range candidates {
		if ctx.Err() != nil {
			break
		}
		if candidates[i].Kind != "copy" || candidates[i].Destination == nil {
			continue
		}
		select {
		case jobs <- i:
		case <-ctx.Done():
			break dispatchComparisons
		}
	}
	close(jobs)
	wg.Wait()
	if ctx.Err() != nil {
		return nil, errors.Join(compareErr, ctx.Err())
	}
	if compareErr != nil {
		return nil, compareErr
	}
	for _, k := range deleteFiles {
		p.Actions = append(p.Actions, Action{Kind: "delete", Path: k, Destination: dm[k]})
	}
	for _, k := range deleteDirs {
		p.Actions = append(p.Actions, Action{Kind: "rmdir", Path: k, Destination: dm[k]})
	}
	if p.Move || len(deleteFiles)+len(deleteDirs) > 0 {
		p.SourceSnapshot = sm
	}
	return p, nil
}

func unchanged(ctx context.Context, e Endpoint, p string, old *Entry) error {
	current, err := e.FS.Stat(ctx, e.At(p))
	if old == nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		return fmt.Errorf("destination appeared after planning: %s", p)
	}
	if err != nil {
		return err
	}
	if current.Size != old.Size || current.IsDir != old.IsDir || !current.ModTime.Equal(old.ModTime) || !sameIdentity(current, *old) {
		return fmt.Errorf("file changed after planning: %s", p)
	}
	return nil
}

// Removing planned children legitimately changes a directory's size and mtime.
// Its identity must still match before removing the directory itself.
func unchangedDirectory(ctx context.Context, e Endpoint, p string, old *Entry) error {
	if old == nil || !old.IsDir {
		return fmt.Errorf("missing planned directory identity: %s", p)
	}
	current, err := e.FS.Stat(ctx, e.At(p))
	if err != nil {
		return err
	}
	if !current.IsDir || !sameIdentity(current, *old) {
		return fmt.Errorf("directory changed after planning: %s", p)
	}
	return nil
}
func actionPath(p *Plan, a Action) string {
	if a.Path != "" {
		return a.Path
	}
	return p.Source.Root + " -> " + p.Destination.Root
}

// ErrLogCallback identifies a failed action-log observer.
var ErrLogCallback = errors.New("action log callback failed")

func logAction(o Options, kind, p string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			cause, ok := r.(error)
			if !ok {
				cause = fmt.Errorf("%v", r)
			}
			err = fmt.Errorf("%w (%s): %w", ErrLogCallback, kind, cause)
		}
	}()
	if o.Emit != nil {
		o.Emit(kind, p)
	}
	return nil
}
func preserveContextError(ctx context.Context, err error) error {
	if canceled := ctx.Err(); canceled != nil && !errors.Is(err, canceled) {
		return errors.Join(err, canceled)
	}
	return err
}

func Execute(ctx context.Context, p *Plan, o Options) (out Result, executeErr error) {
	return execute(ctx, p, o, time.Now)
}

func execute(ctx context.Context, p *Plan, o Options, sampleTime func() time.Time) (out Result, executeErr error) {
	defer func(parent context.Context) { executeErr = preserveContextError(parent, executeErr) }(ctx)
	result := Result{}
	// Validate before dry-run logging, directory creation or worker dispatch, also
	// for plans constructed directly rather than returned by BuildPlan.
	if err := validatePlannedBytes(p.Actions); err != nil {
		return result, err
	}
	if o.DryRun {
		var removedFiles []string
		removedDestination := make(map[string]bool)
		for _, a := range p.Actions {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			if a.Kind == "rmdir" {
				if err := unchangedDirectory(ctx, p.Destination, a.Path, a.Destination); err != nil {
					return result, err
				}
				empty, err := directoryEmptyAfterRemovals(ctx, p.Destination, a.Path, removedDestination)
				if err != nil {
					return result, err
				}
				if !empty {
					continue
				}
				if err := unchangedDirectory(ctx, p.Destination, a.Path, a.Destination); err != nil {
					return result, err
				}
			}
			if err := logAction(o, "would-"+a.Kind, actionPath(p, a)); err != nil {
				return result, err
			}
			if a.Kind == "delete" || a.Kind == "rmdir" {
				removedDestination[a.Path] = true
			}
			if p.Move && (a.Kind == "copy" || a.Reason == "identical") {
				if err := ctx.Err(); err != nil {
					return result, err
				}
				if err := logAction(o, "would-remove-source", actionPath(p, a)); err != nil {
					return result, err
				}
				removedFiles = append(removedFiles, a.Path)
			}
		}
		if p.Move && o.DeleteEmptyDirs && p.SourceSnapshot != nil {
			return result, removeEmptyPlanned(ctx, p.Source, false, o, p.SourceSnapshot, removedFiles...)
		}
		return result, nil
	}
	// Directory preparation can fail before dispatch begins. Those file
	// actions remain pending just as they do for an already canceled context.
	for _, a := range p.Actions {
		if a.Kind == "copy" || a.Kind == "skip" {
			result.Pending++
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	for _, a := range p.Actions {
		if a.Kind == "mkdir" {
			if err := p.Destination.FS.Mkdir(ctx, p.Destination.At(a.Path)); err != nil {
				return result, err
			}
		}
	}
	progress := newProgress(p)
	budget := o.MaxConnections
	if budget < 1 {
		budget = 16
	}
	n := min(max(1, o.Transfers), budget, max(1, progress.totalFiles))
	contentJobs := 0
	for _, a := range p.Actions {
		if a.Kind == "copy" || p.Move && a.Kind == "skip" && a.Reason == "identical" {
			contentJobs++
		}
	}
	if o.BWLimit > 0 && o.BWLimit < int64(min(n, contentJobs)) {
		n = int(o.BWLimit)
	}
	// Metadata-only skips do not consume download or bandwidth shares.
	o.Transfers = min(n, max(1, contentJobs))
	_, remoteSource := p.Source.FS.(*Remote)
	_, localTarget := p.Destination.FS.(*Local)
	var grants *downloadBudget
	if remoteSource && localTarget {
		grants = newDownloadBudget(o, contentJobs)
	}
	watchTails := remoteSource && localTarget && o.Transfers > 1 && o.Retries > 0 && o.BWLimit == 0
	fastPeerCompleted := false // protected by mu, like the completed-file counters
	jobs := make(chan Action)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs error
	active := 0
	if o.ShowProgress {
		done := make(chan struct{})
		joined := make(chan struct{})
		var progressErr error // Published when the progress goroutine closes joined.
		defer func() {
			close(done)
			<-joined
			if progressErr != nil && !errors.Is(executeErr, progressErr) {
				executeErr = errors.Join(executeErr, progressErr)
			}
		}()
		go func() {
			defer close(joined)
			ticker := time.NewTicker(500 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					mu.Lock()
					snapshot := progress.snapshot(result, active)
					mu.Unlock()
					snapshot.Final = true
					progressErr = runProgressCallback(o, snapshot)
					return
				case <-ticker.C:
					mu.Lock()
					snapshot := progress.snapshot(result, active)
					mu.Unlock()
					if progressErr = runProgressCallback(o, snapshot); progressErr != nil {
						cancel(progressErr)
						return
					}
				}
			}
		}()
	}
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for a := range jobs {
				if ctx.Err() != nil {
					continue
				}
				mu.Lock()
				active++
				progress.start(a)
				mu.Unlock()
				actionCtx := context.WithValue(ctx, transferSettingsKey{}, workerSettings{Threads: downloadThreads(o), UploadThreads: uploadThreads(o), budget: grants})
				actionCtx = context.WithValue(actionCtx, progressKey{}, func(v transferProgress) { mu.Lock(); progress.update(a.Path, v); mu.Unlock() })
				var err error
				if a.Kind == "skip" {
					err = unchanged(ctx, p.Source, a.Path, a.Source)
					if err == nil {
						err = unchanged(ctx, p.Destination, a.Path, a.Destination)
					}
					if err == nil && p.Move && a.Reason == "identical" {
						err = verifyAndRemove(ctx, p.Source, p.Destination, a, o)
					}
					if err == nil {
						mu.Lock()
						result.Skipped++
						mu.Unlock()
					}
				} else {
					serverMoved := false
					if p.Move {
						serverMoved, err = tryServerMove(ctx, p.Source, p.Destination, a, o)
					}
					for attempt := 0; !serverMoved && attempt <= o.Retries; attempt++ {
						attemptCtx := actionCtx
						var tail *downloadTail
						if watchTails && attempt == 0 {
							tail = &downloadTail{now: sampleTime, isLastAfterFastPeer: func() bool {
								mu.Lock()
								defer mu.Unlock()
								return fastPeerCompleted && active == 1 && result.Copied+result.Skipped == progress.totalFiles-1
							}}
							attemptCtx = context.WithValue(actionCtx, downloadTailKey{}, tail)
						}
						err = copyAction(attemptCtx, p.Source, p.Destination, &a, o)
						if err == nil && tail != nil && tail.fastPeerCandidate {
							mu.Lock()
							fastPeerCompleted = true
							mu.Unlock()
						}
						// Restarting a worker must not hide failures saving state or
						// observing its output, even if a later attempt could succeed.
						if err == nil || ctx.Err() != nil || errors.Is(err, ErrCheckpointSave) || errors.Is(err, ErrWorkerProtocol) || errors.Is(err, ErrProgressCallback) || errors.Is(err, ErrLogCallback) {
							break
						}
						if attempt < o.Retries {
							if errors.Is(err, errSlowDownloadTail) {
								mu.Lock()
								file := progress.files[a.Path]
								file.Reconnecting = true
								file.Rate = 0
								progress.files[a.Path] = file
								logErr := logAction(o, "reconnect", actionPath(p, a))
								mu.Unlock()
								if logErr != nil {
									err = logErr
									cancel(logErr)
									break
								}
							}
							select {
							case <-ctx.Done():
								err = ctx.Err()
							case <-time.After(time.Duration(attempt+1) * time.Second):
							}
						}
					}
					if err == nil && p.Move && !serverMoved {
						err = verifyAndRemove(ctx, p.Source, p.Destination, a, o)
					}
					if err == nil {
						mu.Lock()
						result.Copied++
						result.Bytes += a.Source.Size
						mu.Unlock()
					}
				}
				if grants != nil && (a.Kind == "copy" || p.Move && a.Kind == "skip" && a.Reason == "identical") {
					grants.finish()
				}
				if cause := context.Cause(ctx); err != nil && (errors.Is(cause, ErrProgressCallback) || errors.Is(cause, ErrLogCallback)) {
					err = errors.Join(err, cause)
				}
				mu.Lock()
				active--
				progress.finish(a, err == nil)
				// A request's own timeout is a failure while the parent task is live.
				canceled := errors.Is(err, context.Canceled) || ctx.Err() != nil && errors.Is(err, context.DeadlineExceeded)
				var logErr error
				if canceled && !errors.Is(err, ErrCheckpointSave) && !errors.Is(err, ErrWorkerProtocol) && !errors.Is(err, ErrProgressCallback) && !errors.Is(err, ErrLogCallback) {
					result.Canceled++
					errs = errors.Join(errs, err)
				} else if err != nil {
					result.Failed++
					errs = errors.Join(errs, fmt.Errorf("%s: %w", a.Path, err))
					logErr = logAction(o, "error", actionPath(p, a))
				} else {
					logErr = logAction(o, a.Kind, actionPath(p, a))
				}
				if logErr != nil {
					errs = errors.Join(errs, logErr)
					cancel(logErr)
				}
				mu.Unlock()
			}
		}()
	}
dispatch:
	for _, a := range p.Actions {
		if a.Kind == "copy" || a.Kind == "skip" {
			if ctx.Err() != nil {
				break
			}
			select {
			case jobs <- a:
			case <-ctx.Done():
				break dispatch
			}
		}
	}
	close(jobs)
	wg.Wait()
	mu.Lock()
	result.Pending = progress.totalFiles - result.Copied - result.Skipped - result.Failed - result.Canceled
	mu.Unlock()
	if errs != nil {
		return result, errors.Join(errs, ctx.Err())
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	// Refuse sync deletion if the source inventory changed after planning.
	hasDelete := false
	for _, a := range p.Actions {
		if a.Kind == "delete" || a.Kind == "rmdir" {
			hasDelete = true
		}
	}
	if hasDelete && p.SourceSnapshot != nil {
		if err := recheckSource(ctx, p.Source, p.SourceSnapshot); err != nil {
			return result, err
		}
	}
	// All deletion candidates are rechecked before the first delete.
	for _, a := range p.Actions {
		if a.Kind == "rmdir" {
			if err := unchangedDirectory(ctx, p.Destination, a.Path, a.Destination); err != nil {
				return result, err
			}
		}
		if a.Kind == "delete" {
			if err := unchanged(ctx, p.Destination, a.Path, a.Destination); err != nil {
				return result, err
			}
		}
	}
	for _, a := range p.Actions {
		if a.Kind == "delete" {
			// Earlier deletions may take long enough for later candidates to change.
			if err := unchanged(ctx, p.Destination, a.Path, a.Destination); err != nil {
				return result, err
			}
			if err := p.Destination.FS.Remove(ctx, p.Destination.At(a.Path), false); err != nil {
				return result, err
			}
			mu.Lock()
			result.Deleted++
			mu.Unlock()
			if err := logAction(o, "delete", a.Path); err != nil {
				return result, err
			}
		}
	}
	for _, a := range p.Actions {
		if a.Kind == "rmdir" {
			if err := unchangedDirectory(ctx, p.Destination, a.Path, a.Destination); err != nil {
				return result, err
			}
			empty, err := directoryEmptyAfterRemovals(ctx, p.Destination, a.Path, nil)
			if err != nil {
				return result, err
			}
			if empty {
				if err := unchangedDirectory(ctx, p.Destination, a.Path, a.Destination); err != nil {
					return result, err
				}
				if err = p.Destination.FS.Remove(ctx, p.Destination.At(a.Path), true); err != nil {
					return result, err
				}
				if err := logAction(o, "rmdir", a.Path); err != nil {
					return result, err
				}
			}
		}
	}
	if p.Move && o.DeleteEmptyDirs && p.SourceSnapshot != nil {
		if err := removeEmptyPlanned(ctx, p.Source, false, o, p.SourceSnapshot); err != nil {
			return result, err
		}
	}
	return result, nil
}
func verifyAndRemove(ctx context.Context, src, dst Endpoint, a Action, o Options) error {
	ctx = hashContext(ctx, o, o.Transfers)
	if err := unchanged(ctx, src, a.Path, a.Source); err != nil {
		return err
	}
	destination, err := dst.FS.Stat(ctx, dst.At(a.Path))
	if err != nil {
		return err
	}
	if destination.IsDir || destination.Size != a.Source.Size {
		return errors.New("destination changed before verification; source retained")
	}
	// Never let --size-only, --update or --ignore-existing authorize data loss.
	x, err := src.FS.Hash(ctx, src.At(a.Path))
	if err != nil {
		return err
	}
	y, err := dst.FS.Hash(ctx, dst.At(a.Path))
	if err != nil {
		return err
	}
	if x != y {
		return errors.New("content verification failed; source retained")
	}
	if err = unchanged(ctx, src, a.Path, a.Source); err != nil {
		return err
	}
	// Recheck immediately before removal: the destination may have become an
	// alias after planning. Equal hashes alone do not prove a second copy exists.
	if _, local := src.FS.(*Local); local {
		if _, local = dst.FS.(*Local); local {
			sourceInfo, err := os.Stat(src.At(a.Path))
			if err != nil {
				return err
			}
			destinationInfo, err := os.Stat(dst.At(a.Path))
			if err != nil {
				return err
			}
			if os.SameFile(sourceInfo, destinationInfo) {
				return errors.New("source and destination refer to the same file; source retained")
			}
		}
	}
	if err := unchanged(ctx, dst, a.Path, &destination); err != nil {
		return fmt.Errorf("destination changed during verification; source retained: %w", err)
	}
	return src.FS.Remove(ctx, src.At(a.Path), false)
}
func copyAction(ctx context.Context, src, dst Endpoint, a *Action, o Options) error {
	var completedStage *downloadStage
	var completedDigest string
	ctx = context.WithValue(ctx, hashRateKey{}, perTransferRate(o))
	if err := unchanged(ctx, src, a.Path, a.Source); err != nil {
		return err
	}
	if err := unchanged(ctx, dst, a.Path, a.Destination); err != nil {
		return err
	}
	sp, dp := src.At(a.Path), dst.At(a.Path)
	parent := path.Dir(dp)
	if _, ok := dst.FS.(*Local); ok {
		parent = filepath.Dir(dp)
	}
	if err := dst.FS.Mkdir(ctx, parent); err != nil {
		return err
	}
	sr, sremote := src.FS.(*Remote)
	dr, dremote := dst.FS.(*Remote)
	if sremote && dremote && sr.UID == dr.UID && a.Destination == nil {
		if err := sr.copyFile(ctx, sp, dp); err != nil {
			return err
		}
	} else if !dremote {
		if err := safeParents(dp); err != nil {
			return err
		}
		var tmp string
		var err error
		var stage *downloadStage
		if sremote {
			paths, e := downloadPathsFor(sr, sp, dp)
			if e != nil {
				return e
			}
			if e = prepareDownloadStateDirectory(paths.stateDir); e != nil {
				return e
			}
			lease, e := lockDownload(paths.stateBase + ".lock")
			if e != nil {
				return fmt.Errorf("download is already in use or state cannot be locked: %w", e)
			}
			defer lease.Close()
			if e = acquireStageDirectory(paths.stageDir); e != nil {
				return e
			}
			defer releaseStageDirectory(paths.stageDir)
			prepared, e := loadStage(ctx, sr, sp, paths, *a.Source)
			if e != nil {
				return e
			}
			stage = &prepared
			tmp = stage.payload
			settings, _ := ctx.Value(transferSettingsKey{}).(workerSettings)
			settings.ETag = stage.info.ETag
			settings.Modified = stage.info.LastModified
			transferCtx := context.WithValue(ctx, transferSettingsKey{}, settings)
			tail, _ := ctx.Value(downloadTailKey{}).(*downloadTail)
			var stop context.CancelCauseFunc
			if tail != nil {
				transferCtx, stop = context.WithCancelCause(transferCtx)
				defer stop(nil)
			}
			transferCtx = context.WithValue(transferCtx, progressKey{}, func(v transferProgress) {
				if v.ETag != "" {
					stage.info.ETag = v.ETag
				}
				if v.Modified != "" {
					stage.info.LastModified = v.Modified
				}
				reportProgress(ctx, v)
				if tail != nil && transferCtx.Err() == nil && tail.observe(tail.now(), v) && stage.hasResumableRanges() {
					stop(errSlowDownloadTail)
				}
			})
			err = runTransferWorker(transferCtx, "download", sr.UID, sp, tmp, perTransferRate(o))
			if err == context.Canceled && ctx.Err() == nil && context.Cause(transferCtx) == errSlowDownloadTail {
				err = errSlowDownloadTail
			}
			if errors.Is(err, errResumeIdentity) {
				return errors.Join(err, stage.reset())
			}
			if saveErr := stage.save(); saveErr != nil {
				return errors.Join(err, saveErr)
			}
		} else {
			f, errCreate := os.CreateTemp(filepath.Dir(dp), ".pcs-rc-*")
			if errCreate != nil {
				return errCreate
			}
			tmp = f.Name()
			defer os.Remove(tmp)
			if err := f.Close(); err != nil {
				return err
			}
			err = copyLocal(ctx, sp, tmp, perTransferRate(o))
		}
		if err != nil {
			return err
		}
		st, err := os.Stat(tmp)
		if err != nil {
			return err
		}
		if st.Size() != a.Source.Size {
			return errors.New("downloaded size mismatch")
		}
		if stage != nil && stage.canRecordCompletion() {
			// Bind the completion record to the downloaded payload before the
			// destination becomes visible to other programs. Hashing the published
			// file later could accidentally certify a concurrent editor's changes.
			completedDigest, err = hashSHA256(ctx, tmp)
			if err != nil {
				return err
			}
		}
		if err = unchanged(ctx, src, a.Path, a.Source); err != nil {
			return err
		}
		if err = unchanged(ctx, dst, a.Path, a.Destination); err != nil {
			return err
		}
		if err = os.Chtimes(tmp, a.Source.ModTime, a.Source.ModTime); err != nil {
			return err
		}
		if err = os.Rename(tmp, dp); err != nil {
			return err
		}
		if stage != nil {
			stage.cleanup()
			completedStage = stage
		}
	} else {
		local := sp
		if sremote {
			temp, err := os.MkdirTemp("", "pcs-rc-relay-")
			if err != nil {
				return err
			}
			defer os.RemoveAll(temp)
			local = filepath.Join(temp, "content")
			if err = runTransferWorker(ctx, "download", sr.UID, sp, local, perTransferRate(o)); err != nil {
				return err
			}
		}
		if err := runTransferWorker(ctx, "upload", dr.UID, local, dp, perTransferRate(o)); err != nil {
			return err
		}
	}
	if err := unchanged(ctx, src, a.Path, a.Source); err != nil {
		return err
	}
	got, err := dst.FS.Stat(ctx, dp)
	if err != nil {
		return err
	}
	if got.IsDir || got.Size != a.Source.Size {
		return errors.New("post-transfer size mismatch")
	}
	// A successful write replaces the planned destination. Keep its snapshot
	// for retries after verification errors, without accepting later changes.
	// If the write or stat failed, retain the old snapshot and fail closed.
	a.Destination = &got
	if o.Checksum {
		x, err := src.FS.Hash(ctx, sp)
		if err != nil {
			return err
		}
		y, err := dst.FS.Hash(ctx, dp)
		if err != nil {
			return err
		}
		if x != y {
			return errors.New("post-transfer checksum mismatch")
		}
	}
	if err := unchanged(ctx, src, a.Path, a.Source); err != nil {
		return err
	}
	if err := unchanged(ctx, dst, a.Path, a.Destination); err != nil {
		return err
	}
	if completedStage != nil {
		_ = completedStage.complete(ctx, dp, completedDigest)
	}
	return nil
}
func perTransferRate(o Options) int64 {
	if o.BWLimit <= 0 {
		return 0
	}
	n := o.Transfers
	if n < 1 {
		n = 1
	}
	v := o.BWLimit / int64(n)
	if v < 1 {
		return 1
	}
	return v
}

func hashContext(ctx context.Context, o Options, parallel int) context.Context {
	o.Transfers = max(1, parallel)
	ctx = context.WithValue(ctx, hashRateKey{}, perTransferRate(o))
	return context.WithValue(ctx, transferSettingsKey{}, workerSettings{Threads: downloadThreads(o)})
}

type localCopyOutput interface {
	io.Writer
	Sync() error
	Close() error
}

var openLocalCopyOutput = func(path string) (localCopyOutput, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0600)
}

func copyLocal(ctx context.Context, src, dst string, rate int64) (resultErr error) {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	out, err := openLocalCopyOutput(dst)
	if err != nil {
		return err
	}
	defer func() {
		if err := out.Close(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close local copy: %w", err))
		}
	}()
	buf := make([]byte, 128*1024)
	start := time.Now()
	var total int64
	for {
		if err = ctx.Err(); err != nil {
			return err
		}
		n, re := f.Read(buf)
		if n > 0 {
			if _, err = out.Write(buf[:n]); err != nil {
				return err
			}
			total += int64(n)
			reportProgress(ctx, transferProgress{Done: total, Total: -1, Rate: int64(float64(total) / time.Since(start).Seconds())})
			if rate > 0 {
				wait := time.Duration(float64(total)/float64(rate)*float64(time.Second)) - time.Since(start)
				if wait > 0 {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(wait):
					}
				}
			}
		}
		if re == io.EOF {
			break
		}
		if re != nil {
			return re
		}
	}
	return out.Sync()
}
func removeEmpty(ctx context.Context, e Endpoint, includeRoot bool, o Options) error {
	return removeEmptyPlanned(ctx, e, includeRoot, o, nil)
}

// Snapshot paths are slash-separated and use "" for the root.
func snapshotParent(name string) string {
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		return name[:i]
	}
	return ""
}

func removeEmptyPlanned(ctx context.Context, e Endpoint, includeRoot bool, o Options, planned inventory, removedFiles ...string) (removeErr error) {
	defer func() { removeErr = preserveContextError(ctx, removeErr) }()
	var root Entry
	if includeRoot {
		var err error
		root, err = e.FS.Stat(ctx, e.Root)
		if err != nil {
			return err
		}
	}
	m, err := snapshot(ctx, e)
	if err != nil {
		return err
	}
	removed := make(map[string]bool)
	if o.DryRun {
		// A move preview has not removed its files. Simulate only the source
		// removals already reported so cleanup sees the predicted empty tree.
		for _, name := range removedFiles {
			if item, ok := m[name]; ok && !item.IsDir {
				delete(m, name)
				removed[name] = true
			}
		}
	}
	// Each surviving direct child keeps its parent nonempty. Process children
	// first and decrement only after a successful or simulated removal.
	children := make(map[string]int)
	var keys []string
	for name, entry := range m {
		children[snapshotParent(name)]++
		if entry.IsDir {
			keys = append(keys, name)
		}
	}
	sort.Strings(keys)
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	if includeRoot {
		keys = append(keys, "")
	}
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		if children[k] != 0 {
			continue
		}
		if k != "" && o.Filter.excluded(k) {
			continue
		}
		old := m[k]
		if k == "" {
			old = &root
		}
		if planned != nil && k != "" {
			var ok bool
			old, ok = planned[k]
			if !ok || !old.IsDir {
				continue
			}
		}
		empty, err := directoryEmptyAfterRemovals(ctx, e, k, removed)
		if err != nil {
			return err
		}
		if !empty {
			continue
		}
		if err = unchangedDirectory(ctx, e, k, old); err != nil {
			return err
		}
		if o.DryRun {
			if err := logAction(o, "would-rmdir", k); err != nil {
				return err
			}
		} else {
			if err = e.FS.Remove(ctx, e.At(k), true); err != nil {
				return err
			}
			if err := logAction(o, "rmdir", k); err != nil {
				return err
			}
		}
		if k != "" {
			children[snapshotParent(k)]--
		}
		if o.DryRun {
			removed[k] = true
		}
	}
	return nil
}

func tryServerMove(ctx context.Context, src, dst Endpoint, a Action, o Options) (bool, error) {
	sr, ok := src.FS.(*Remote)
	if !ok {
		return false, nil
	}
	dr, ok := dst.FS.(*Remote)
	if !ok || sr.UID != dr.UID || a.Destination != nil {
		return false, nil
	}
	if err := unchanged(ctx, src, a.Path, a.Source); err != nil {
		return true, err
	}
	if err := unchanged(ctx, dst, a.Path, nil); err != nil {
		return true, err
	}
	sp, dp := src.At(a.Path), dst.At(a.Path)
	if err := dr.Mkdir(ctx, path.Dir(dp)); err != nil {
		return true, err
	}
	if err := sr.moveFile(ctx, sp, dp); err != nil {
		return true, err
	}
	got, err := dr.Stat(ctx, dp)
	if err != nil {
		return true, err
	}
	if got.Size != a.Source.Size || got.IsDir || (a.Source.ID != "" && got.ID != a.Source.ID) {
		return true, errors.New("server move result could not be verified")
	}
	if _, err = sr.Stat(ctx, sp); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return true, fmt.Errorf("server move source removal could not be verified: %w", err)
		}
		return true, errors.New("server move source removal could not be verified")
	}
	return true, nil
}
