package files

import (
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	mountinfoPath  = "/proc/self/mountinfo"
	gvfsFuseFstype = "fuse.gvfsd-fuse"
)

var networkFstypes = []string{
	"nfs", "nfs4", "cifs", "smb3", "smbfs", "9p", "afs", "ceph", "glusterfs", "davfs",
	"fuse.sshfs", "fuse.rclone", "fuse.ceph",
}

var systemFstypes = []string{
	"autofs", "binfmt_misc", "bpf", "cgroup", "cgroup2", "configfs", "debugfs", "devpts",
	"devtmpfs", "ecryptfs", "efivarfs", "fuse.portal", "fusectl", "hugetlbfs", "mqueue",
	"nfsd", "overlay", "proc", "pstore", "ramfs", "rpc_pipefs", "securityfs", "selinuxfs",
	"squashfs", "sysfs", "tmpfs", "tracefs",
}

var systemPaths = []string{
	"/", "/bin", "/boot", "/dev", "/etc", "/home", "/lib", "/lib64", "/libexec",
	"/media", "/mnt", "/net", "/nix", "/opt", "/proc", "/root", "/run", "/sbin",
	"/snap", "/srv", "/sys", "/tmp", "/usr", "/usr/local", "/var",
}

var systemPrefixes = []string{
	"/boot/", "/dev/", "/nix/", "/proc/", "/snap/", "/sys/", "/usr/", "/var/",
}

// MountEntry is a single entry parsed from /proc/self/mountinfo.
type MountEntry struct {
	Path   string
	Fstype string
	Source string
}

// Mount describes a user-facing removable or network mount for file browser sidebars.
type Mount struct {
	ID       string `json:"id,omitempty"`
	Name     string `json:"name"`
	Path     string `json:"path"`
	Kind     string `json:"kind"`
	IconName string `json:"iconName"`
	Mounted  bool   `json:"mounted"`
}

// ParseMountinfo parses Linux /proc/self/mountinfo content into MountEntry records.
func ParseMountinfo(text string) []MountEntry {
	var out []MountEntry
	for line := range strings.SplitSeq(text, "\n") {
		mount, filesystem, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		fields := strings.Fields(mount)
		kind := strings.Fields(filesystem)
		if len(fields) < 5 || len(kind) < 2 {
			continue
		}
		out = append(out, MountEntry{
			Path:   unescapeMountField(fields[4]),
			Fstype: kind[0],
			Source: unescapeMountField(kind[1]),
		})
	}
	return out
}

func unescapeMountField(field string) string {
	if !strings.Contains(field, `\`) {
		return field
	}
	var out strings.Builder
	for i := 0; i < len(field); i++ {
		if ch, ok := parseOctalEscape(field[i:]); ok {
			out.WriteByte(ch)
			i += 3
			continue
		}
		out.WriteByte(field[i])
	}
	return out.String()
}

func parseOctalEscape(text string) (byte, bool) {
	if len(text) < 4 || text[0] != '\\' {
		return 0, false
	}
	v, err := strconv.ParseUint(text[1:4], 8, 8)
	return byte(v), err == nil
}

// ListMounts returns removable devices (via UDisks2, including unmounted) and
// currently mounted external/network volumes from /proc/self/mountinfo and GVfs.
func ListMounts() []Mount {
	data, _ := os.ReadFile(mountinfoPath)
	home, _ := os.UserHomeDir()
	username := ""
	if acc, err := user.Current(); err == nil {
		username = acc.Username
	}
	return listMountsFrom(string(data), os.ReadDir, listUDisksRemovableMounts(), home, username)
}

func listMountsFrom(mountinfo string, readDir func(string) ([]os.DirEntry, error), udisks []Mount, home, username string) []Mount {
	entries := ParseMountinfo(mountinfo)
	seen := map[string]bool{}
	var out []Mount

	for _, m := range udisks {
		if m.Path != "" {
			if isHiddenUserPath(m.Path, home) || seen[m.Path] {
				continue
			}
			seen[m.Path] = true
		}
		out = append(out, m)
	}

	for _, entry := range entries {
		if entry.Fstype == gvfsFuseFstype {
			if readDir == nil {
				continue
			}
			subs, err := readDir(entry.Path)
			if err != nil {
				continue
			}
			for _, sub := range subs {
				if !sub.IsDir() || strings.HasPrefix(sub.Name(), ".") {
					continue
				}
				full := filepath.Join(entry.Path, sub.Name())
				if seen[full] {
					continue
				}
				seen[full] = true
				kind, icon := "network", "folder-remote"
				if isGvfsDeviceScheme(sub.Name()) {
					kind, icon = "device", "drive-removable-media"
				}
				out = append(out, Mount{
					Name:     gvfsMountName(sub.Name()),
					Path:     full,
					Kind:     kind,
					IconName: icon,
					Mounted:  true,
				})
			}
			continue
		}

		if seen[entry.Path] || !isUserMount(entry, home, username) {
			continue
		}
		seen[entry.Path] = true

		m := Mount{
			Name:     filepath.Base(entry.Path),
			Path:     entry.Path,
			Kind:     "device",
			IconName: "drive-removable-media",
			Mounted:  true,
		}
		if isNetworkMount(entry) {
			m.Kind = "network"
			m.IconName = "folder-remote"
		}
		out = append(out, m)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].ID < out[j].ID
	})
	if out == nil {
		return []Mount{}
	}
	return out
}

func isHiddenUserPath(path, home string) bool {
	if !filepath.IsAbs(path) || isSystemMountPath(path) || strings.Contains(path, "/.") {
		return true
	}
	return home != "" && (path == home || strings.HasPrefix(home, path+"/"))
}

func isUserMount(entry MountEntry, home, username string) bool {
	if slices.Contains(systemFstypes, entry.Fstype) || isHiddenUserPath(entry.Path, home) {
		return false
	}
	if isNetworkMount(entry) {
		return true
	}
	return isMediaMountPath(entry.Path, username)
}

func isNetworkMount(entry MountEntry) bool {
	return slices.Contains(networkFstypes, entry.Fstype) || strings.HasPrefix(entry.Source, "//")
}

func isSystemMountPath(path string) bool {
	if slices.Contains(systemPaths, path) {
		return true
	}
	for _, prefix := range systemPrefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func isMediaMountPath(path, username string) bool {
	if strings.HasPrefix(path, "/media/") || strings.HasPrefix(path, "/mnt/") {
		return true
	}
	rest, ok := strings.CutPrefix(path, "/run/media/")
	if !ok || rest == "" {
		return false
	}
	return !strings.Contains(rest, "/") || (username != "" && strings.HasPrefix(rest, username+"/"))
}

func isGvfsDeviceScheme(dirName string) bool {
	scheme, _, ok := strings.Cut(dirName, ":")
	if !ok {
		return false
	}
	switch scheme {
	case "mtp", "gphoto2", "afc":
		return true
	default:
		return false
	}
}

func gvfsMountName(dirName string) string {
	scheme, params, ok := strings.Cut(dirName, ":")
	if !ok {
		return dirName
	}
	var host, share string
	for part := range strings.SplitSeq(params, ",") {
		k, v, hasEq := strings.Cut(part, "=")
		if !hasEq {
			continue
		}
		if decoded, err := url.PathUnescape(v); err == nil {
			v = decoded
		}
		switch k {
		case "server", "host":
			host = v
		case "share":
			share = v
		}
	}
	switch {
	case share != "" && host != "":
		return share + " (" + host + ")"
	case host != "":
		return host
	case share != "":
		return share
	default:
		return scheme
	}
}
