package files

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/duxlabs-dev/dux-go/ipc"
	"github.com/fsnotify/fsnotify"
	"github.com/godbus/dbus/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type gvfsListing struct {
	names []string
	err   error
}

// fakeGvfs stands in for the gvfs daemon: once armed, every enumeration waits for the test's answer.
type fakeGvfs struct {
	entered chan struct{}
	answers chan gvfsListing
}

func openGvfsWatch(t *testing.T, names ...string) (*fakeBus, *fakeNotifier, *fakeGvfs, *watch) {
	t.Helper()
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	root := filepath.Join(runtimeDir, "gvfs", "smb-share:server=nas,share=data")
	require.NoError(t, os.MkdirAll(root, 0o755))

	bus := &fakeBus{}
	svc := NewService(bus, t.TempDir(), nil)
	t.Cleanup(svc.Close)
	svc.AttachOnOpen()
	fake := newFakeNotifier()
	svc.newNotifier = func() (notifier, error) { return fake, nil }

	gvfs := &fakeGvfs{entered: make(chan struct{}, 16), answers: make(chan gvfsListing, 16)}
	// Frees a read that a failed test left waiting, before svc.Close needs the watch.
	t.Cleanup(func() { close(gvfs.answers) })
	svc.builder.enumerate = func(b *builder, dir string) ([]Entry, error) {
		gvfs.entered <- struct{}{}
		answer := <-gvfs.answers
		return gvfsEntries(b, dir, answer.names), answer.err
	}

	gvfs.answers <- gvfsListing{names: names}
	w, err := svc.openWatch(context.Background(), root, ListOptions{Sort: nameSort()})
	require.NoError(t, err)
	<-gvfs.entered
	return bus, fake, gvfs, w
}

func gvfsEntries(b *builder, dir string, names []string) []Entry {
	entries := make([]Entry, 0, len(names))
	for _, name := range names {
		e, _ := b.gvfsEntry(dir, []wireAttribute{
			{Name: "standard::name", Value: dbus.MakeVariant(name)},
			{Name: "standard::type", Value: dbus.MakeVariant(uint32(1))},
		}, nil)
		entries = append(entries, e)
	}
	return entries
}

func within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	receive(t, what, done)
}

func receive[T any](t *testing.T, what string, from <-chan T) T {
	t.Helper()
	select {
	case v := <-from:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("%s is stuck", what)
		panic("unreachable")
	}
}

func TestGvfsSlowReadBlocksNeitherPagingNorUnwatch(t *testing.T) {
	bus, fake, gvfs, w := openGvfsWatch(t, "a.txt", "b.txt")

	reread := make(chan error, 1)
	go func() { reread <- w.reread() }()
	receive(t, "reread", gvfs.entered)

	within(t, "page", func() {
		assert.Equal(t, []string{"a.txt", "b.txt"}, viewNames(w, ListOptions{Sort: nameSort()}))
	})
	within(t, "enrich", func() {
		changed, _ := w.entry("a.txt")
		changed.Mime = "text/x-enriched"
		w.svc.pool.submit(func() { w.applyChanged([]Entry{changed}, "batch") })
		w.svc.pool.drain()
	})
	within(t, "files.unwatch", func() {
		resultOf(t, call(t, w.svc, ipc.Request{ID: 1, Method: "files.unwatch", Params: map[string]any{"watchId": w.id}}))
	})
	receive(t, "notifier close", fake.closed)

	published := len(bus.snapshot())
	gvfs.answers <- gvfsListing{names: []string{"late.txt"}}
	require.ErrorIs(t, receive(t, "reread", reread), errWatchClosed)
	assert.Equal(t, []string{"a.txt", "b.txt"}, viewNames(w, ListOptions{Sort: nameSort()}))
	assert.Len(t, bus.snapshot(), published)
}

func TestGvfsReadsFinishedAfterCloseStaySilent(t *testing.T) {
	reads := map[string]func(*watch){
		"flush":  func(w *watch) { w.flush([]string{"a.txt", "late.txt"}) },
		"resync": (*watch).resync,
	}
	answers := map[string]gvfsListing{
		"listing": {names: []string{"late.txt"}},
		"error":   {err: errors.New("mount is gone")},
	}
	for readName, read := range reads {
		for answerName, answer := range answers {
			t.Run(readName+" "+answerName, func(t *testing.T) {
				bus, _, gvfs, w := openGvfsWatch(t, "a.txt")
				done := make(chan struct{})
				go func() {
					defer close(done)
					read(w)
				}()
				receive(t, readName, gvfs.entered)
				within(t, "close", w.close)
				require.NoError(t, os.Remove(w.path))

				gvfs.answers <- answer
				receive(t, readName, done)
				assert.Empty(t, bus.snapshot())
				assert.Equal(t, []string{"a.txt"}, viewNames(w, ListOptions{Sort: nameSort()}))

				within(t, "read after close", func() { read(w) })
				assert.Empty(t, gvfs.entered, "a closed watch must not start another read")
			})
		}
	}
}

func TestGvfsSlowReadDoesNotOverwriteNewerState(t *testing.T) {
	reads := map[string]func(*watch){
		"flush":  func(w *watch) { w.flush([]string{"old.txt", "new.txt"}) },
		"resync": (*watch).resync,
		"reread": func(w *watch) { _ = w.reread() },
	}
	for slowName, slow := range reads {
		for freshName, fresh := range reads {
			t.Run(slowName+" then "+freshName, func(t *testing.T) {
				_, _, gvfs, w := openGvfsWatch(t, "old.txt")
				slowAnswer := make(chan gvfsListing)
				defer close(slowAnswer)
				inner := w.svc.builder.enumerate
				first := true
				w.svc.builder.enumerate = func(b *builder, dir string) ([]Entry, error) {
					if !first {
						return inner(b, dir)
					}
					first = false
					gvfs.entered <- struct{}{}
					return gvfsEntries(b, dir, (<-slowAnswer).names), nil
				}

				slowDone, freshDone := make(chan struct{}), make(chan struct{})
				go func() {
					defer close(slowDone)
					slow(w)
				}()
				receive(t, slowName, gvfs.entered)

				gvfs.answers <- gvfsListing{names: []string{"new.txt"}}
				go func() {
					defer close(freshDone)
					fresh(w)
				}()
				// Unserialized, the fresh read finishes here; serialized, it has to wait.
				select {
				case <-freshDone:
				case <-time.After(50 * time.Millisecond):
				}

				slowAnswer <- gvfsListing{names: []string{"old.txt"}}
				receive(t, slowName, slowDone)
				receive(t, freshName, freshDone)
				assert.Equal(t, []string{"new.txt"}, viewNames(w, ListOptions{Sort: nameSort()}))
			})
		}
	}
}

func TestGvfsFlushListsOnceForManyChanges(t *testing.T) {
	bus, fake, gvfs, w := openGvfsWatch(t, "changed", "deleted.txt")

	names := []string{"changed"}
	for i := range 20 {
		names = append(names, "copied"+strconv.Itoa(i))
	}
	for _, name := range names {
		// Sniffing would turn these into shell scripts.
		require.NoError(t, os.WriteFile(filepath.Join(w.path, name), []byte("#!/bin/sh\n"), 0o644))
		fake.events <- fsnotify.Event{Name: filepath.Join(w.path, name), Op: fsnotify.Write}
	}
	fake.events <- fsnotify.Event{Name: filepath.Join(w.path, "deleted.txt"), Op: fsnotify.Remove}

	gvfs.answers <- gvfsListing{names: names}
	changes := bus.await(t, func(b batch) bool { return b.Kind == "batch" })
	assert.Equal(t, []string{"deleted.txt"}, changes.Removed)
	assert.Equal(t, []string{"changed"}, namesOf(changes.Changed))
	assert.Len(t, changes.Added, 20)

	w.svc.pool.drain()
	assert.Len(t, gvfs.entered, 1, "one listing answers the whole window")
	for _, name := range names {
		e, ok := w.entry(name)
		require.True(t, ok, name)
		assert.True(t, e.noSniff, name)
		assert.Empty(t, e.Mime, "%s was read from the server", name)
	}
}

func TestGvfsFailedReadKeepsTheWatchWhileItsDirectoryExists(t *testing.T) {
	reads := map[string]func(*watch){
		"flush":  func(w *watch) { w.flush([]string{"a.txt"}) },
		"resync": (*watch).resync,
	}
	for name, read := range reads {
		t.Run(name, func(t *testing.T) {
			bus, _, gvfs, w := openGvfsWatch(t, "a.txt")
			failed := gvfsListing{err: errors.New("gvfs enumeration timed out")}

			gvfs.answers <- failed
			read(w)
			assert.False(t, w.closed())
			assert.Empty(t, bus.snapshot())
			assert.Equal(t, []string{"a.txt"}, viewNames(w, ListOptions{Sort: nameSort()}))

			require.NoError(t, os.Remove(w.path))
			gvfs.answers <- failed
			read(w)
			assert.True(t, w.closed())
			events := bus.snapshot()
			require.Len(t, events, 1)
			assert.Equal(t, "gone", events[0].Kind)
		})
	}
}
