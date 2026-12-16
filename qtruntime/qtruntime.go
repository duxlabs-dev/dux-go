// Package qtruntime runs the quickshell runtime from libdux-qt-runtime.so inside the host binary's `qs` subcommand.
// The library is dlopen'd through purego only there, so other commands never map Qt.
package qtruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/duxlabs-dev/dux-go/log"
	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

const (
	// Subcommand marks a re-exec of the host binary that should run the runtime.
	Subcommand = "qs"
	Soname     = "libdux-qt-runtime.so.0"
)

type library struct {
	path   string
	prefix string
}

// libdux-qt-base is the pre-rename runtime, still installed on some systems.
var runtimes = []library{
	{path: Soname, prefix: "dqr_"},
	{path: "libdux-qt-base.so.0", prefix: "dqb_"},
}

var ErrTestReexec = errors.New("a test binary cannot re-exec itself")

// Locator returns the path of a runtime library the host carries itself
// (an embedded copy it extracted), or "" when this build has none.
type Locator func() (string, error)

// Qt requires the main thread; init runs on it before the goroutine can migrate.
func init() {
	if _, ok := runtimeArgs(os.Args); ok {
		runtime.LockOSThread()
	}
}

func Command(ctx context.Context, args ...string) *exec.Cmd {
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	cmd := exec.CommandContext(ctx, exe, append([]string{Subcommand}, args...)...)
	if testing.Testing() {
		cmd.Err = ErrTestReexec
	}
	return cmd
}

func MaybeRunAndExit(embedded Locator) {
	args, ok := runtimeArgs(os.Args)
	if !ok {
		return
	}
	libs, err := candidates(embedded)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(127)
	}
	os.Exit(run(libs, args))
}

// Locate returns the first library the runtime will try to load.
func Locate(embedded Locator) (string, error) {
	libs, err := candidates(embedded)
	if err != nil {
		return "", err
	}
	return libs[0].path, nil
}

func candidates(embedded Locator) ([]library, error) {
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	return locate(embedded, exe, fileExists)
}

func locate(embedded Locator, exe string, exists func(string) bool) ([]library, error) {
	if embedded != nil {
		path, err := embedded()
		if err != nil {
			return nil, err
		}
		if path != "" {
			return []library{{path: path, prefix: runtimes[0].prefix}}, nil
		}
	}
	var found []library
	for _, rt := range runtimes {
		found = append(found, rt.near(exe, exists)...)
	}
	return found, nil
}

func (rt library) near(exe string, exists func(string) bool) []library {
	dir := filepath.Dir(exe)
	var found []library
	for _, path := range []string{
		filepath.Join(dir, rt.path),
		filepath.Join(dir, "..", "lib", filepath.Base(exe), rt.path),
	} {
		if exists(path) {
			found = append(found, library{path: path, prefix: rt.prefix})
		}
	}
	return append(found, rt)
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// crashRelaunch is set when quickshell's crash handler re-execs
// /proc/self/exe with no arguments and state in the environment.
func crashRelaunch() bool {
	return os.Getenv("__QUICKSHELL_CRASH_INFO_FD") != "" || os.Getenv("__QUICKSHELL_CRASH_DUMP_FD") != ""
}

func runtimeArgs(args []string) ([]string, bool) {
	if len(args) > 1 && args[1] == Subcommand {
		return append([]string{Subcommand}, args[2:]...), true
	}
	if crashRelaunch() {
		return []string{Subcommand}, true
	}
	return nil, false
}

func open(candidates []library) (library, uintptr, uintptr, error) {
	var errs []error
	for _, lib := range candidates {
		handle, entry, err := lib.open()
		if err == nil {
			return lib, handle, entry, nil
		}
		log.Debug("Runtime library unavailable", "library", lib.path, "err", err)
		errs = append(errs, fmt.Errorf("load %s: %w", lib.path, err))
	}
	return library{}, 0, 0, errors.Join(errs...)
}

func (lib library) open() (handle, entry uintptr, err error) {
	handle, err = purego.Dlopen(lib.path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return 0, 0, err
	}
	entry, err = purego.Dlsym(handle, lib.prefix+"main")
	if err != nil {
		_ = purego.Dlclose(handle)
		return 0, 0, err
	}
	return handle, entry, nil
}

func run(candidates []library, args []string) int {
	lib, handle, entry, err := open(candidates)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 127
	}
	path, err := loadedLibraryPath(entry)
	if err != nil {
		log.Warn("Could not resolve loaded runtime path", "library", lib.path, "err", err)
		path = lib.path
	}
	version := libraryString(handle, lib.prefix+"version")
	revision := libraryString(handle, lib.prefix+"git_revision")
	if err := publishRuntime(path, version, revision); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 127
	}
	log.Info("Loaded runtime library", "path", path, "version", version, "revision", revision)
	var runtimeMain func(argc int32, argv **byte) int32
	purego.RegisterFunc(&runtimeMain, entry)

	// QCoreApplication keeps the argv pointers for the whole run.
	argv := make([]*byte, len(args)+1)
	for i, arg := range args {
		cstr := append([]byte(arg), 0)
		argv[i] = &cstr[0]
	}
	code := runtimeMain(int32(len(args)), &argv[0])
	runtime.KeepAlive(argv)
	return int(code)
}

type dlInfo struct {
	filename *byte
	_        [3]uintptr
}

func loadedLibraryPath(entry uintptr) (string, error) {
	symbol, err := purego.Dlsym(purego.RTLD_DEFAULT, "dladdr")
	if err != nil {
		return "", err
	}
	var dladdr func(uintptr, *dlInfo) int32
	purego.RegisterFunc(&dladdr, symbol)
	var info dlInfo
	if dladdr(entry, &info) == 0 || info.filename == nil {
		return "", errors.New("dladdr found no object containing the runtime entry point")
	}
	library, err := filepath.EvalSymlinks(unix.BytePtrToString(info.filename))
	if err != nil {
		return "", err
	}
	return filepath.Abs(library)
}

func libraryString(handle uintptr, name string) string {
	symbol, err := purego.Dlsym(handle, name)
	if err != nil {
		return ""
	}
	var read func() string
	purego.RegisterFunc(&read, symbol)
	return read()
}

func publishRuntime(library, version, revision string) error {
	for key, value := range map[string]string{
		"QTRUNTIME_LIBRARY":  library,
		"QTRUNTIME_VERSION":  version,
		"QTRUNTIME_REVISION": revision,
		"QTRUNTIME_PID":      strconv.Itoa(os.Getpid()),
	} {
		if err := os.Setenv(key, value); err != nil {
			return err
		}
	}
	return nil
}
