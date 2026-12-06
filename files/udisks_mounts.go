package files

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/godbus/dbus/v5"
)

const (
	udisksBusName     = "org.freedesktop.UDisks2"
	udisksRootPath    = dbus.ObjectPath("/org/freedesktop/UDisks2")
	udisksBlockPrefix = "/org/freedesktop/UDisks2/block_devices/"
	udisksBlockIface  = udisksBusName + ".Block"
	udisksFsIface     = udisksBusName + ".Filesystem"
	udisksDriveIface  = udisksBusName + ".Drive"
	dbusObjMgrIface   = "org.freedesktop.DBus.ObjectManager"
)

type udisksObjects map[dbus.ObjectPath]map[string]map[string]dbus.Variant

func listUDisksRemovableMounts() []Mount {
	conn, err := dbus.SystemBus()
	if err != nil {
		return nil
	}
	var objects udisksObjects
	obj := conn.Object(udisksBusName, udisksRootPath)
	if err := obj.Call(dbusObjMgrIface+".GetManagedObjects", 0).Store(&objects); err != nil {
		return nil
	}
	return udisksRemovableMounts(objects)
}

func udisksRemovableMounts(objects udisksObjects) []Mount {
	var out []Mount
	for path, ifaces := range objects {
		block, hasBlock := ifaces[udisksBlockIface]
		fs, hasFs := ifaces[udisksFsIface]
		if !hasBlock || !hasFs {
			continue
		}
		if udisksBool(block["HintIgnore"]) {
			continue
		}
		drivePath := udisksObjectPath(block["Drive"])
		drive := objects[drivePath][udisksDriveIface]
		removable := udisksBool(drive["Removable"]) || udisksBool(drive["MediaRemovable"]) || udisksString(drive["ConnectionBus"]) == "usb"
		if !removable && udisksBool(block["HintSystem"]) {
			continue
		}
		if !removable {
			continue
		}

		mps := udisksMountPoints(fs["MountPoints"])
		mountPoint := ""
		if len(mps) > 0 {
			mountPoint = mps[0]
		}
		name := udisksString(block["IdLabel"])
		if name == "" {
			name = strings.TrimSpace(udisksString(drive["Model"]))
		}
		if name == "" {
			dev := udisksByteString(block["Device"])
			if dev != "" {
				name = filepath.Base(dev)
			} else {
				name = filepath.Base(string(path))
			}
		}
		icon := "drive-removable-media"
		if udisksBool(drive["Optical"]) {
			icon = "media-optical"
		}
		out = append(out, Mount{
			ID:       string(path),
			Name:     name,
			Path:     mountPoint,
			Kind:     "device",
			IconName: icon,
			Mounted:  mountPoint != "",
		})
	}
	return out
}

// MountDevice mounts a UDisks2 filesystem object and returns its mount point.
func MountDevice(id string) (string, error) {
	if !strings.HasPrefix(id, udisksBlockPrefix) {
		return "", fmt.Errorf("invalid device id: %s", id)
	}
	conn, err := dbus.SystemBus()
	if err != nil {
		return "", err
	}
	var mountPoint string
	obj := conn.Object(udisksBusName, dbus.ObjectPath(id))
	if err := obj.Call(udisksFsIface+".Mount", 0, map[string]dbus.Variant{}).Store(&mountPoint); err != nil {
		return "", err
	}
	return mountPoint, nil
}

func udisksBool(v dbus.Variant) bool {
	b, _ := v.Value().(bool)
	return b
}

func udisksString(v dbus.Variant) string {
	s, _ := v.Value().(string)
	return s
}

func udisksObjectPath(v dbus.Variant) dbus.ObjectPath {
	p, _ := v.Value().(dbus.ObjectPath)
	return p
}

func udisksByteString(v dbus.Variant) string {
	b, ok := v.Value().([]byte)
	if !ok {
		return ""
	}
	return strings.TrimRight(string(b), "\x00")
}

func udisksMountPoints(v dbus.Variant) []string {
	raw, ok := v.Value().([][]byte)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s := strings.TrimRight(string(item), "\x00"); s != "" {
			out = append(out, s)
		}
	}
	return out
}
