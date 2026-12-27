package files

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
)

const (
	pendingCap      = 64
	coalesceWindow  = 100 * time.Millisecond
	enrichChunk     = 64
	thumbChunk      = 4
	firstPageBudget = 40 * time.Millisecond
	burstLimit      = 2 * DefaultPageSize
)

var errWatchClosed = &Error{Code: CodeInvalid, Err: errors.New("watch closed")}

type notifier interface {
	Add(path string) error
	Events() <-chan fsnotify.Event
	Errors() <-chan error
	Close() error
}

type fsnotifyWatcher struct{ inner *fsnotify.Watcher }

func newFsnotifyWatcher() (notifier, error) {
	inner, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	return &fsnotifyWatcher{inner: inner}, nil
}

func (w *fsnotifyWatcher) Add(path string) error         { return w.inner.Add(path) }
func (w *fsnotifyWatcher) Events() <-chan fsnotify.Event { return w.inner.Events }
func (w *fsnotifyWatcher) Errors() <-chan error          { return w.inner.Errors }
func (w *fsnotifyWatcher) Close() error                  { return w.inner.Close() }

type batch struct {
	WatchID    string   `json:"watchId"`
	Kind       string   `json:"kind"`
	Seq        int      `json:"seq"`
	Added      []Entry  `json:"added,omitempty"`
	AddedAt    []int    `json:"addedAt,omitempty"`
	Changed    []Entry  `json:"changed,omitempty"`
	Removed    []string `json:"removed,omitempty"`
	Thumbnails []Entry  `json:"thumbnails,omitempty"`
	Hidden     *int     `json:"hidden,omitempty"`
}

type watch struct {
	id          string
	topic       string
	path        string
	svc         *Service
	notifier    notifier
	watching    bool
	pollOnFocus bool
	done        chan struct{}
	closeOnce   sync.Once

	// refresh orders directory reads and is taken before mu; close, page and enrich must never wait for it.
	refresh sync.Mutex

	mu            sync.Mutex
	stopFromCtx   func() bool
	entries       []Entry
	spec          SortSpec
	includeHidden bool
	filters       nameFilter
	thumbSize     string
	seq           int
	hidden        int
	misplaced     bool
	resumeAt      int
	served        int
	subscribed    bool
	pending       []batch
	dropped       bool
}

func (s *Service) openWatch(ctx context.Context, path string, opts ListOptions) (*watch, error) {
	// On a gvfs FUSE mount inotify only sees changes made through the mount; pollOnFocus covers the rest.
	notify := s.armNotifier(path)
	entries, err := s.builder.readDir(path)
	if err != nil {
		if notify != nil {
			_ = notify.Close()
		}
		return nil, err
	}
	sortEntries(entries, opts.Sort)
	pending := unenriched(entries)

	w := &watch{
		path:          path,
		svc:           s,
		notifier:      notify,
		watching:      notify != nil,
		done:          make(chan struct{}),
		entries:       entries,
		served:        len(entries),
		spec:          opts.Sort,
		includeHidden: opts.IncludeHidden,
		filters:       opts.Filters,
		thumbSize:     ParseThumbSize(opts.ThumbSize),
		subscribed:    s.attachOnOpen.Load(),
		pollOnFocus:   needsFocusRefresh(path),
	}
	s.register(w)
	if w.watching {
		go w.run()
	}
	w.closeWith(ctx)
	w.awaitEnrich(pending)
	return w, nil
}

// A small directory's sniffed mimes land in the first page instead of a second paint.
func (w *watch) awaitEnrich(pending []Entry) {
	done := w.enrich(pending)
	budget := time.NewTimer(firstPageBudget)
	defer budget.Stop()
	select {
	case <-done:
	case <-budget.C:
	}
}

func (s *Service) armNotifier(path string) notifier {
	notify, err := s.newNotifier()
	if err != nil {
		s.log("watch %s: notifications unavailable: %v", path, err)
		return nil
	}
	if err := notify.Add(path); err != nil {
		s.log("watch %s: %v", path, err)
		_ = notify.Close()
		return nil
	}
	return notify
}

func (w *watch) closeWith(ctx context.Context) {
	stop := context.AfterFunc(ctx, w.close)
	w.mu.Lock()
	w.stopFromCtx = stop
	w.mu.Unlock()
	if w.closed() {
		stop()
	}
}

func (w *watch) run() {
	pending := map[string]bool{}
	flush := time.NewTimer(coalesceWindow)
	if !flush.Stop() {
		<-flush.C
	}
	armed := false

	for {
		select {
		case <-w.done:
			return
		case event, ok := <-w.notifier.Events():
			if !ok {
				return
			}
			if w.isSelf(event) {
				w.publishGone()
				return
			}
			pending[filepath.Base(event.Name)] = true
			if !armed {
				flush.Reset(coalesceWindow)
				armed = true
			}
		case err, ok := <-w.notifier.Errors():
			if !ok {
				return
			}
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				w.resync()
				clear(pending)
				flush.Stop()
				armed = false
			}
		case <-flush.C:
			armed = false
			names := slices.Collect(maps.Keys(pending))
			clear(pending)
			w.flush(names)
		}
	}
}

func (w *watch) isSelf(event fsnotify.Event) bool {
	if event.Name != w.path {
		return false
	}
	return event.Op&(fsnotify.Remove|fsnotify.Rename) != 0
}

func (w *watch) flush(names []string) {
	w.refresh.Lock()
	defer w.refresh.Unlock()

	lookup, err := w.entryLookup()
	if err != nil {
		w.readFailed(err)
		return
	}
	fresh := make([]Entry, 0, len(names))

	w.mu.Lock()
	if w.closed() {
		w.mu.Unlock()
		return
	}
	burst := len(names) > burstLimit
	var before []string
	if !burst {
		before = w.viewNames()
	}
	touched := make(map[string]bool, len(names))
	for _, name := range names {
		touched[name] = true
	}
	at := w.positions(touched)
	leaving := make(map[int]bool, len(at))
	for _, name := range names {
		entry, err := lookup(name)
		index, known := at[name]
		switch {
		case errors.Is(err, fs.ErrNotExist) && known:
			leaving[index] = true
		case err != nil:
			continue
		case known:
			entry.Thumbnail = carryThumbnail(w.entries[index], entry)
			leaving[index] = true
			fresh = append(fresh, entry)
		default:
			fresh = append(fresh, entry)
		}
	}
	w.entries = mergeSorted(without(w.entries, leaving), fresh, w.spec)
	changes := batch{Kind: "resync"}
	if !burst {
		changes = w.diff(before, touched)
		w.served += len(changes.Added)
	}
	if hidden := hiddenCount(w.entries, w.includeHidden, w.filters); hidden != w.hidden {
		w.hidden = hidden
		changes.Hidden = &hidden
	}
	w.publishLocked(changes)
	w.mu.Unlock()

	w.enrich(unenriched(fresh))
}

// entryLookup resolves changed names; on gvfs one listing replaces a server round trip per name.
func (w *watch) entryLookup() (func(name string) (Entry, error), error) {
	if !isGvfsMountPath(w.path) {
		if _, err := os.Stat(w.path); err != nil {
			return nil, err
		}
		hidden := hiddenNames(w.path)
		return func(name string) (Entry, error) {
			return w.svc.builder.entry(w.path, name, hidden[name])
		}, nil
	}

	entries, err := w.readDir()
	if err != nil {
		return nil, err
	}
	listed := make(map[string]Entry, len(entries))
	for _, e := range entries {
		listed[e.Name] = e
	}
	return func(name string) (Entry, error) {
		e, ok := listed[name]
		if !ok {
			return Entry{}, fs.ErrNotExist
		}
		return e, nil
	}, nil
}

// readFailed keeps a gvfs watch whose directory still exists: a slow server can time out one listing.
func (w *watch) readFailed(err error) {
	if isGvfsMountPath(w.path) && !w.closed() {
		if _, statErr := os.Stat(w.path); statErr == nil {
			w.svc.log("watch %s: %v", w.path, err)
			return
		}
	}
	if w.closed() {
		return
	}
	w.publishGone()
}

func (w *watch) view() []Entry {
	return filterView(w.entries, w.includeHidden, w.filters)
}

func (w *watch) shows(e *Entry) bool {
	if e.Hidden && !w.includeHidden {
		return false
	}
	return len(w.filters) == 0 || w.filters.passes(*e)
}

func (w *watch) filteredOut() int {
	out := 0
	for i := range w.entries {
		if !w.shows(&w.entries[i]) {
			out++
		}
	}
	return out
}

func (w *watch) viewNames() []string {
	out := make([]string, 0, len(w.entries))
	for i := range w.entries {
		if w.shows(&w.entries[i]) {
			out = append(out, w.entries[i].Name)
		}
	}
	return out
}

func (w *watch) positions(names map[string]bool) map[string]int {
	at := make(map[string]int, len(names))
	count := len(w.entries)
	if w.resumeAt >= count {
		w.resumeAt = 0
	}
	start := w.resumeAt
	for step := 0; step < count && len(at) < len(names); step++ {
		i := (start + step) % count
		if !names[w.entries[i].Name] {
			continue
		}
		at[w.entries[i].Name] = i
		w.resumeAt = i + 1
	}
	return at
}

func without(entries []Entry, leaving map[int]bool) []Entry {
	first := len(entries)
	for index, gone := range leaving {
		if gone {
			first = min(first, index)
		}
	}
	if first == len(entries) {
		return entries
	}

	kept := entries[:first]
	for i := first; i < len(entries); i++ {
		if !leaving[i] {
			kept = append(kept, entries[i])
		}
	}
	clear(entries[len(kept):])
	return kept
}

func namesOf(entries []Entry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Name
	}
	return out
}

// diff targets a client that removes by name first, then inserts at final indices in order.
func (w *watch) diff(before []string, touched map[string]bool) batch {
	view := make([]*Entry, 0, len(w.entries))
	at := make(map[string]int, len(w.entries))
	for i := range w.entries {
		if !w.shows(&w.entries[i]) {
			continue
		}
		at[w.entries[i].Name] = len(view)
		view = append(view, &w.entries[i])
	}

	changes := batch{Kind: "batch"}
	existed := make(map[string]bool, len(before))
	last, inOrder := -1, true
	for _, name := range before {
		index, kept := at[name]
		if !kept {
			changes.Removed = append(changes.Removed, name)
			continue
		}
		existed[name] = true
		inOrder = inOrder && index > last
		last = index
	}

	for index, entry := range view {
		switch {
		case !existed[entry.Name]:
			changes.Added = append(changes.Added, *entry)
			changes.AddedAt = append(changes.AddedAt, index)
		case !touched[entry.Name]:
			continue
		case inOrder:
			changes.Changed = append(changes.Changed, *entry)
		default:
			changes.Removed = append(changes.Removed, entry.Name)
			changes.Added = append(changes.Added, *entry)
			changes.AddedAt = append(changes.AddedAt, index)
		}
	}
	return changes
}

func (w *watch) indexOf(name string) int {
	return slices.IndexFunc(w.entries, func(e Entry) bool { return e.Name == name })
}

func carryThumbnail(old, fresh Entry) string {
	if old.MtimeMs == fresh.MtimeMs {
		return old.Thumbnail
	}
	return ""
}

func (w *watch) resync() {
	w.refresh.Lock()
	defer w.refresh.Unlock()

	entries, err := w.readDir()
	if err != nil {
		w.readFailed(err)
		return
	}

	w.mu.Lock()
	if w.closed() {
		w.mu.Unlock()
		return
	}
	sortEntries(entries, w.spec)
	w.entries = entries
	pending := unenriched(entries)
	w.publishLocked(batch{Kind: "resync"})
	w.mu.Unlock()

	w.enrich(pending)
}

// reread serves the caller's own page request, so it publishes no resync.
func (w *watch) reread() error {
	w.refresh.Lock()
	defer w.refresh.Unlock()

	entries, err := w.readDir()
	if err != nil {
		return err
	}

	w.mu.Lock()
	if w.closed() {
		w.mu.Unlock()
		return errWatchClosed
	}
	sortEntries(entries, w.spec)
	w.entries = entries
	pending := unenriched(entries)
	w.mu.Unlock()

	w.awaitEnrich(pending)
	return nil
}

// readDir skips the read when the watch closed while its caller waited for refresh.
func (w *watch) readDir() ([]Entry, error) {
	if w.closed() {
		return nil, errWatchClosed
	}
	return w.svc.builder.readDir(w.path)
}

func unenriched(entries []Entry) []Entry {
	pending := make([]Entry, 0, len(entries))
	for _, e := range entries {
		if e.Unreadable || e.IsDir || e.SymlinkBroken {
			continue
		}
		if e.noSniff && !e.Thumbnailable && !needsDesktop(e) {
			continue
		}
		if !needsSniff(e.Mime) && !e.Thumbnailable && !needsDesktop(e) {
			continue
		}
		pending = append(pending, e)
	}
	return pending
}

func (w *watch) enrich(pending []Entry) <-chan struct{} {
	done := make(chan struct{})
	chunks := slices.Collect(slices.Chunk(pending, enrichChunk))
	if len(chunks) == 0 {
		close(done)
		return done
	}
	var remaining atomic.Int32
	remaining.Store(int32(len(chunks)))
	for _, chunk := range chunks {
		w.svc.pool.submit(func() {
			w.enrichChunk(chunk)
			if remaining.Add(-1) == 0 {
				w.settleOrder()
				close(done)
			}
		})
	}
	return done
}

func (w *watch) enrichChunk(chunk []Entry) {
	thumbSize := w.thumbnailSize()
	changed := make([]Entry, 0, len(chunk))
	for _, e := range chunk {
		if w.closed() {
			return
		}
		updated := e
		if !updated.noSniff && needsSniff(updated.Mime) {
			if sniffed := w.svc.builder.mime.Sniff(updated.Path); sniffed != "" {
				updated.Mime = sniffed
			}
		}
		updated.Thumbnailable = w.svc.thumbs.Supports(updated.Mime)
		if updated.Thumbnailable {
			updated.Thumbnail, _ = w.svc.thumbs.Lookup(updated.Path, updated.MtimeMs, thumbSize)
		}
		updated.IconName = w.svc.builder.icons.best(updated)
		w.svc.builder.display(&updated)
		if updated.Mime == e.Mime && updated.IconName == e.IconName && updated.Thumbnail == e.Thumbnail && updated.Thumbnailable == e.Thumbnailable && updated.DisplayName == e.DisplayName {
			continue
		}
		changed = append(changed, updated)
	}
	w.applyChanged(changed, "batch")
}

func (w *watch) applyChanged(changed []Entry, kind string) {
	if len(changed) == 0 {
		return
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	names := make(map[string]bool, len(changed))
	for _, e := range changed {
		names[e.Name] = true
	}
	at := w.positions(names)
	unseen := w.served + w.filteredOut()

	applied := make([]Entry, 0, len(changed))
	for _, e := range changed {
		index, known := at[e.Name]
		if !known || w.entries[index].MtimeMs != e.MtimeMs {
			continue
		}
		if kind == "thumbnails" {
			w.entries[index].Thumbnail = e.Thumbnail
			applied = append(applied, w.entries[index])
			continue
		}
		e.nameKey = w.entries[index].nameKey
		w.misplaced = w.misplaced || (w.spec.Key == SortType && w.entries[index].Mime != e.Mime)
		w.entries[index] = e
		if index < unseen {
			applied = append(applied, e)
		}
	}
	applied = filterView(applied, w.includeHidden, w.filters)
	if len(applied) == 0 {
		return
	}

	switch kind {
	case "thumbnails":
		w.publishLocked(batch{Kind: kind, Thumbnails: applied})
	default:
		w.publishLocked(batch{Kind: kind, Changed: applied})
	}
}

func (w *watch) settleOrder() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.misplaced || w.closed() {
		return
	}
	w.misplaced = false

	before := namesOf(w.view())
	sortEntries(w.entries, w.spec)
	after := w.view()
	moved := map[string]bool{}
	for i, e := range after {
		if i >= len(before) || before[i] != e.Name {
			moved[e.Name] = true
		}
	}
	if len(moved) == 0 {
		return
	}
	w.publishLocked(w.diff(before, moved))
}

// Closed first so a client told "gone" can no longer resolve the watch id.
func (w *watch) publishGone() {
	w.close()
	w.mu.Lock()
	w.publishLocked(batch{Kind: "gone"})
	w.mu.Unlock()
}

func (w *watch) publishLocked(payload batch) {
	if payload.Kind == "batch" && len(payload.Added)+len(payload.Changed)+len(payload.Removed) == 0 && payload.Hidden == nil {
		return
	}
	w.seq++
	payload.WatchID = w.id
	payload.Seq = w.seq

	if w.subscribed {
		w.svc.publish(w.topic, payload)
		return
	}
	if len(w.pending) >= pendingCap {
		w.pending = nil
		w.dropped = true
		return
	}
	w.pending = append(w.pending, payload)
}

// attach flushes events buffered before the subscribe; an overflowed buffer becomes one resync.
func (w *watch) attach() {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.subscribed = true
	buffered := w.pending
	w.pending = nil

	if w.dropped {
		w.dropped = false
		w.seq++
		w.svc.publish(w.topic, batch{WatchID: w.id, Kind: "resync", Seq: w.seq})
		return
	}
	for _, payload := range buffered {
		w.svc.publish(w.topic, payload)
	}
}

func (w *watch) sequence() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seq
}

func (w *watch) page(opts ListOptions) (Page, int) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if opts.Sort != w.spec || w.misplaced {
		w.spec = opts.Sort
		w.misplaced = false
		sortEntries(w.entries, w.spec)
	}
	w.includeHidden = opts.IncludeHidden
	w.filters = opts.Filters
	w.thumbSize = ParseThumbSize(opts.ThumbSize)
	w.hidden = hiddenCount(w.entries, w.includeHidden, w.filters)
	view := w.view()
	page := pageOf(view, opts.Cursor, opts.Limit)
	reach := resumeAt(view, opts.Cursor) + len(page.Entries)
	if opts.Cursor == "" || reach > w.served {
		w.served = reach
	}
	page.Entries = slices.Clone(page.Entries)
	page.Hidden = w.hidden
	return page, w.seq
}

func (w *watch) thumbnailSize() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.thumbSize
}

func (w *watch) entry(name string) (Entry, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	index := w.indexOf(name)
	if index < 0 {
		return Entry{}, false
	}
	return w.entries[index], true
}

func (w *watch) closed() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

func (w *watch) close() {
	w.closeOnce.Do(func() {
		close(w.done)
		w.mu.Lock()
		stop := w.stopFromCtx
		w.mu.Unlock()
		if stop != nil {
			stop()
		}
		if w.notifier != nil {
			_ = w.notifier.Close()
		}
		w.svc.unregister(w.id)
	})
}

func needsFocusRefresh(path string) bool {
	runtime := os.Getenv("XDG_RUNTIME_DIR")
	if runtime == "" {
		return false
	}
	for _, prefix := range []string{"gvfs", "doc"} {
		mount := filepath.Join(runtime, prefix)
		if path == mount || isUnder(path, mount) {
			return true
		}
	}
	return false
}

func isUnder(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !filepath.IsAbs(rel) && rel != "." && !hasParentEscape(rel)
}

func hasParentEscape(rel string) bool {
	return rel == ".." || len(rel) > 3 && rel[:3] == "../"
}
