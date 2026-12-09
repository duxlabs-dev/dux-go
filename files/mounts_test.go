package files

import (
	"io/fs"
	"testing"

	"github.com/godbus/dbus/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeDirEntry struct {
	name string
	dir  bool
}

func (f fakeDirEntry) Name() string               { return f.name }
func (f fakeDirEntry) IsDir() bool                { return f.dir }
func (f fakeDirEntry) Type() fs.FileMode          { return 0 }
func (f fakeDirEntry) Info() (fs.FileInfo, error) { return nil, nil }

func TestParseMountinfo_OctalEscapes(t *testing.T) {
	raw := "42 29 8:17 / /run/media/alice/My\\040USB rw,relatime - exfat /dev/sdb1 rw\n"
	entries := ParseMountinfo(raw)
	require.Len(t, entries, 1)
	assert.Equal(t, "/run/media/alice/My USB", entries[0].Path)
	assert.Equal(t, "exfat", entries[0].Fstype)
	assert.Equal(t, "/dev/sdb1", entries[0].Source)
}

func TestListMountsFrom_FiltersSystemAndListsRemovableNetworkAndGVfs(t *testing.T) {
	mountinfo := `
29 1 259:2 / / rw,relatime - btrfs /dev/nvme0n1p2 rw
30 29 0:6 / /dev rw,nosuid - devtmpfs devtmpfs rw
31 29 259:1 / /boot rw,relatime - vfat /dev/nvme0n1p1 rw
32 29 0:45 / /run/user/1000 tmpfs,rw - tmpfs tmpfs rw
33 29 8:17 / /run/media/alice/Backup\040Drive rw,relatime - ext4 /dev/sdb1 rw
34 29 8:33 / /run/media/bob/OtherUser rw,relatime - ext4 /dev/sdc1 rw
35 29 8:49 / /mnt/games rw,relatime - ext4 /dev/sdd1 rw
36 29 0:50 / /mnt/nas rw,relatime - cifs //nas.local/media rw
37 29 0:51 / /run/user/1000/gvfs rw,nosuid - fuse.gvfsd-fuse gvfsd-fuse rw
38 29 0:52 / /home/alice/.local/share/ignored rw,relatime - fuse.sshfs user@host:/dir rw
`
	readDir := func(path string) ([]fs.DirEntry, error) {
		if path != "/run/user/1000/gvfs" {
			return nil, nil
		}
		return []fs.DirEntry{
			fakeDirEntry{name: "smb-share:server=nas.local,share=photos", dir: true},
			fakeDirEntry{name: "sftp:host=devbox", dir: true},
			fakeDirEntry{name: "mtp:host=Pixel_8", dir: true},
			fakeDirEntry{name: ".hidden", dir: true},
		}, nil
	}

	udisks := []Mount{
		{ID: "/org/freedesktop/UDisks2/block_devices/sda3", Name: "writable", Path: "", Kind: "device", IconName: "drive-removable-media", Mounted: false},
		{ID: "/org/freedesktop/UDisks2/block_devices/sda1", Name: "USB", Path: "/", Kind: "device", IconName: "drive-removable-media", Mounted: true},
		{ID: "/org/freedesktop/UDisks2/block_devices/sdb1", Name: "Backup Drive", Path: "/run/media/alice/Backup Drive", Kind: "device", IconName: "drive-removable-media", Mounted: true},
	}

	mounts := listMountsFrom(mountinfo, readDir, udisks, "/home/alice", "alice")
	assert.Equal(t, []Mount{
		{ID: "/org/freedesktop/UDisks2/block_devices/sdb1", Name: "Backup Drive", Path: "/run/media/alice/Backup Drive", Kind: "device", IconName: "drive-removable-media", Mounted: true},
		{Name: "Pixel_8", Path: "/run/user/1000/gvfs/mtp:host=Pixel_8", Kind: "device", IconName: "drive-removable-media", Mounted: true},
		{Name: "games", Path: "/mnt/games", Kind: "device", IconName: "drive-removable-media", Mounted: true},
		{ID: "/org/freedesktop/UDisks2/block_devices/sda3", Name: "writable", Path: "", Kind: "device", IconName: "drive-removable-media", Mounted: false},
		{Name: "devbox", Path: "/run/user/1000/gvfs/sftp:host=devbox", Kind: "network", IconName: "folder-remote", Mounted: true},
		{Name: "nas", Path: "/mnt/nas", Kind: "network", IconName: "folder-remote", Mounted: true},
		{Name: "photos (nas.local)", Path: "/run/user/1000/gvfs/smb-share:server=nas.local,share=photos", Kind: "network", IconName: "folder-remote", Mounted: true},
	}, mounts)
}

func TestMountDevice_RejectsInvalidID(t *testing.T) {
	_, err := mountDevice("/etc/passwd")
	require.Error(t, err)
}

func TestUdisksRemovableMounts(t *testing.T) {
	objects := udisksObjects{
		"/org/freedesktop/UDisks2/drives/usb0": {
			udisksDriveIface: {
				"Removable": dbus.MakeVariant(true),
				"Model":     dbus.MakeVariant("SanDisk USB"),
			},
		},
		"/org/freedesktop/UDisks2/drives/nvme0": {
			udisksDriveIface: {
				"Removable": dbus.MakeVariant(false),
			},
		},
		"/org/freedesktop/UDisks2/block_devices/sda1": {
			udisksBlockIface: {
				"Drive":   dbus.MakeVariant(dbus.ObjectPath("/org/freedesktop/UDisks2/drives/usb0")),
				"Device":  dbus.MakeVariant([]byte("/dev/sda1\x00")),
				"IdLabel": dbus.MakeVariant("writable"),
			},
			udisksFsIface: {
				"MountPoints": dbus.MakeVariant([][]byte{}),
			},
		},
		"/org/freedesktop/UDisks2/block_devices/nvme0n1p3": {
			udisksBlockIface: {
				"Drive":      dbus.MakeVariant(dbus.ObjectPath("/org/freedesktop/UDisks2/drives/nvme0")),
				"HintSystem": dbus.MakeVariant(true),
			},
			udisksFsIface: {
				"MountPoints": dbus.MakeVariant([][]byte{[]byte("/\x00")}),
			},
		},
	}

	mounts := udisksRemovableMounts(objects)
	assert.Equal(t, []Mount{
		{
			ID:       "/org/freedesktop/UDisks2/block_devices/sda1",
			Name:     "writable",
			Path:     "",
			Kind:     "device",
			IconName: "drive-removable-media",
			Mounted:  false,
		},
	}, mounts)
}
