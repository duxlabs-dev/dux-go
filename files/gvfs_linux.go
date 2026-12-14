package files

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	vfsBusName     = "org.gtk.vfs.Daemon"
	vfsTrackerPath = dbus.ObjectPath("/org/gtk/vfs/mounttracker")
	vfsTrackerName = "org.gtk.vfs.MountTracker"
	vfsMountName   = "org.gtk.vfs.Mount"
	vfsEnumName    = "org.gtk.vfs.Enumerator"
	vfsEnumRoot    = "/dev/duxlabs/files/gvfsenum/"

	gvfsAttributes = "standard::name,standard::type,standard::size,standard::is-symlink," +
		"standard::symlink-target,time::modified,time::accessed,time::changed,unix::mode"

	gvfsEnumerateTimeout = 60 * time.Second

	gioFileTypeDirectory = 2
	gioFileTypeSymlink   = 3
)

type wireAttribute struct {
	Name   string
	Status uint32
	Value  dbus.Variant
}

type wireFuseMount struct {
	DBusID      string
	ObjectPath  dbus.ObjectPath
	DisplayName string
	StableName  string
	Icon        string
	IconString  string
	IconString2 string
	ContentType string
	CanMount    bool
	DefaultLoc  []byte
	Spec        struct {
		Path  []byte
		Items map[string]dbus.Variant
	}
	Related []byte
}

func (m *wireFuseMount) fusePath() string {
	return string(bytesTrimNul(m.DefaultLoc))
}

type gvfsCollector struct {
	path  dbus.ObjectPath
	done  chan struct{}
	once  sync.Once
	mu    sync.Mutex
	infos [][]wireAttribute
}

func (c *gvfsCollector) GotInfo(infos [][]wireAttribute) *dbus.Error { return nil }

func (c *gvfsCollector) Done() *dbus.Error { return nil }

func (c *gvfsCollector) receive(member string, body []any) {
	switch member {
	case "GotInfo":
		var infos [][]wireAttribute
		if err := dbus.Store(body, &infos); err != nil {
			return
		}
		c.mu.Lock()
		c.infos = append(c.infos, infos...)
		c.mu.Unlock()
	case "Done":
		c.once.Do(func() { close(c.done) })
	}
}

var gvfsEnumCounter atomic.Uint64

func gvfsRoot() string {
	if runtime, ok := os.LookupEnv("XDG_RUNTIME_DIR"); ok && runtime != "" {
		return filepath.Join(runtime, "gvfs")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".gvfs")
}

func isGvfsMountPath(dir string) bool {
	root := gvfsRoot()
	if root == "" || dir == root {
		return false
	}
	rel, err := filepath.Rel(root, dir)
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..")
}

func gvfsBytestring(value string) []byte {
	return append([]byte(value), 0)
}

func gvfsEnumerate(b *builder, dir string) ([]Entry, error) {
	collector := &gvfsCollector{
		path: dbus.ObjectPath(vfsEnumRoot + strconv.FormatUint(gvfsEnumCounter.Add(1), 10)),
		done: make(chan struct{}),
	}
	conn, err := dbus.ConnectSessionBus(dbus.WithIncomingInterceptor(func(msg *dbus.Message) {
		if msg.Type != dbus.TypeMethodCall {
			return
		}
		path, _ := msg.Headers[dbus.FieldPath].Value().(dbus.ObjectPath)
		if path != collector.path {
			return
		}
		member, _ := msg.Headers[dbus.FieldMember].Value().(string)
		collector.receive(member, msg.Body)
	}))
	if err != nil {
		return nil, Wrap(dir, err)
	}
	defer conn.Close()
	if err := conn.Export(collector, collector.path, vfsEnumName); err != nil {
		return nil, Wrap(dir, err)
	}

	var mount wireFuseMount
	if err := conn.Object(vfsBusName, vfsTrackerPath).Call(vfsTrackerName+".LookupMountByFusePath", 0, gvfsBytestring(dir)).Store(&mount); err != nil {
		return nil, Wrap(dir, err)
	}
	fusePath := mount.fusePath()
	if fusePath == "" || mount.ObjectPath == "" {
		return nil, Wrap(dir, errors.New("gvfs mount not found for path"))
	}
	rel, err := filepath.Rel(fusePath, dir)
	if err != nil {
		return nil, Wrap(dir, err)
	}
	rel = filepath.Join("/", rel)

	if err := conn.Object(mount.DBusID, mount.ObjectPath).Call(vfsMountName+".Enumerate", 0,
		gvfsBytestring(rel), string(collector.path), gvfsAttributes, uint32(0), dir).Store(); err != nil {
		return nil, Wrap(dir, err)
	}

	select {
	case <-collector.done:
	case <-time.After(gvfsEnumerateTimeout):
		return nil, Wrap(dir, errors.New("gvfs enumeration timed out"))
	}

	entries := make([]Entry, 0, len(collector.infos))
	names := make(map[string]bool, len(collector.infos))
	for _, info := range collector.infos {
		for _, attr := range info {
			if attr.Name == "standard::name" {
				names[variantString(attr.Value)] = true
			}
		}
	}
	// Reading a missing .hidden costs one QueryInfo round trip, which is
	// seconds on slow servers; the listing already tells us it is absent.
	hidden := map[string]bool{}
	if names[".hidden"] {
		hidden = hiddenNames(dir)
	}
	for _, info := range collector.infos {
		if e, ok := b.gvfsEntry(dir, info, hidden); ok {
			entries = append(entries, e)
		}
	}
	return entries, nil
}

func (b *builder) gvfsEntry(dir string, info []wireAttribute, hidden map[string]bool) (Entry, bool) {
	var name string
	var fileType uint32
	var size uint64
	var mtime, atime, ctime uint64
	var mode uint32
	var isSymlink bool
	var symlinkTarget string
	haveType := false

	for _, attr := range info {
		switch attr.Name {
		case "standard::name":
			name = variantString(attr.Value)
		case "standard::type":
			fileType, _ = attr.Value.Value().(uint32)
			haveType = true
		case "standard::size":
			size, _ = attr.Value.Value().(uint64)
		case "time::modified":
			mtime, _ = attr.Value.Value().(uint64)
		case "time::accessed":
			atime, _ = attr.Value.Value().(uint64)
		case "time::changed":
			ctime, _ = attr.Value.Value().(uint64)
		case "unix::mode":
			mode, _ = attr.Value.Value().(uint32)
		case "standard::is-symlink":
			isSymlink, _ = attr.Value.Value().(bool)
		case "standard::symlink-target":
			symlinkTarget = variantString(attr.Value)
		}
	}
	if name == "" || !haveType {
		return Entry{}, false
	}

	full := filepath.Join(dir, name)
	fileMode := fs.FileMode(mode & 0o777)
	isDir := fileType == gioFileTypeDirectory
	if isDir {
		fileMode |= fs.ModeDir
	}
	if isSymlink || fileType == gioFileTypeSymlink {
		fileMode |= fs.ModeSymlink
	}

	e := Entry{
		Name:          name,
		Path:          full,
		Hidden:        hidden[name] || strings.HasPrefix(name, "."),
		Extension:     strings.ToLower(strings.TrimPrefix(filepath.Ext(name), ".")),
		IsDir:         isDir,
		IsSymlink:     isSymlink || fileType == gioFileTypeSymlink,
		SymlinkTarget: symlinkTarget,
		Size:          int64(size),
		MtimeMs:       int64(mtime) * 1000,
		AtimeMs:       int64(atime) * 1000,
		CtimeMs:       int64(ctime) * 1000,
		Mode:          fileMode.String(),
		Executable:    !isDir && mode&0o111 != 0,
		noSniff:       true,
	}
	if isDir {
		e.Size = -1
		e.Mime = MimeDirectory
	} else {
		e.Mime = b.mime.FromName(e.Name)
	}
	e.Untrusted = e.Mime == MimeDesktop && !e.Executable
	e.Thumbnailable = b.supports(e.Mime)
	e.IconName = b.icons.best(e)
	e.nameKey = b.keys.key(e.Name)
	return e, true
}

func variantString(value dbus.Variant) string {
	switch v := value.Value().(type) {
	case string:
		return v
	case []byte:
		return string(bytesTrimNul(v))
	}
	return ""
}

func bytesTrimNul(raw []byte) []byte {
	for len(raw) > 0 && raw[len(raw)-1] == 0 {
		raw = raw[:len(raw)-1]
	}
	return raw
}

// gvfsStat resolves one path by enumerating its parent directory: a single
// fast round trip instead of a FUSE getattr, which costs seconds on slow
// servers because gvfs turns every QueryInfo into a synchronous SMB call.
func (b *builder) gvfsStat(path string) (Entry, error) {
	dir, name := splitPath(path)
	if gvfsRoot() == dir {
		return Entry{
			Name:  name,
			Path:  path,
			IsDir: true,
			Size:  -1,
			Mime:  MimeDirectory,
			Mode:  fs.ModeDir.String(),
		}, nil
	}
	entries, err := gvfsEnumerate(b, dir)
	if err != nil {
		return Entry{}, Wrap(path, err)
	}
	for _, entry := range entries {
		if entry.Name == name {
			return entry, nil
		}
	}
	return Entry{}, Wrap(path, os.ErrNotExist)
}

func (s *Service) gvfsCount(path string, includeHidden bool) Count {
	entry, err := s.Stat(path)
	if err != nil {
		return Count{Code: string(CodeOf(err))}
	}
	if !entry.IsDir {
		return Count{Code: string(CodeNotDir)}
	}
	if cached, ok := s.counts.get(path, entry.MtimeMs); ok {
		return cached
	}
	entries, err := s.builder.readDir(path)
	if err != nil {
		return Count{Code: string(CodeOf(Wrap(path, err)))}
	}
	total := 0
	capped := false
	for _, e := range entries {
		if !includeHidden && e.Hidden {
			continue
		}
		if total == CountCap {
			capped = true
			break
		}
		total++
	}
	counted := Count{Count: total, Capped: capped}
	s.counts.put(path, entry.MtimeMs, counted)
	return counted
}

const gvfsStatCacheTTL = 3 * time.Second

// gvfsStatCache deduplicates stat calls: the UI stats the same path from
// several components at once, and every miss costs a directory round trip
// serialized by gvfsd-smb.
type gvfsStatCache struct {
	mu      sync.Mutex
	entries map[string]statCacheEntry
	flights map[string]*statFlight
}

type statCacheEntry struct {
	expires time.Time
	entry   Entry
}

type statFlight struct {
	wg    sync.WaitGroup
	entry Entry
	err   error
}

func newGvfsStatCache() *gvfsStatCache {
	return &gvfsStatCache{entries: map[string]statCacheEntry{}, flights: map[string]*statFlight{}}
}

// get requires c.mu to be held.
func (c *gvfsStatCache) get(path string) (Entry, bool) {
	cached, ok := c.entries[path]
	if !ok || time.Now().After(cached.expires) {
		return Entry{}, false
	}
	return cached.entry, true
}

// do collapses concurrent calls for one path into a single enumeration.
func (c *gvfsStatCache) do(path string, fn func() (Entry, error)) (Entry, error) {
	c.mu.Lock()
	if entry, ok := c.get(path); ok {
		c.mu.Unlock()
		return entry, nil
	}
	if flight, ok := c.flights[path]; ok {
		c.mu.Unlock()
		flight.wg.Wait()
		return flight.entry, flight.err
	}
	flight := &statFlight{}
	flight.wg.Add(1)
	c.flights[path] = flight
	c.mu.Unlock()

	entry, err := fn()
	c.mu.Lock()
	flight.entry, flight.err = entry, err
	flight.wg.Done()
	delete(c.flights, path)
	if err == nil {
		now := time.Now()
		for p, e := range c.entries {
			if now.After(e.expires) {
				delete(c.entries, p)
			}
		}
		c.entries[path] = statCacheEntry{expires: now.Add(gvfsStatCacheTTL), entry: entry}
	}
	c.mu.Unlock()
	return entry, err
}
