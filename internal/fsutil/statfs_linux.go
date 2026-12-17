//go:build linux

package fsutil

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

var networkFSMagics = map[uint64]string{
	0x6969: "nfs", 0x517b: "smb", 0xff534d42: "cifs", 0xfe534d42: "smb2",
	0x65735546: "fuse", 0x01021997: "9p", 0x5346414f: "afs", 0x00c36400: "ceph",
	0x47504653: "gpfs", 0x0bd00bd0: "lustre", 0x65735543: "fusectl",
}

// CheckLocalDisk refuses to open SQLite WAL databases on network/FUSE filesystems.
func CheckLocalDisk(dbPath string) error {
	if isNet, fsName := IsNetworkFS(dbPath); isNet {
		return fmt.Errorf("refusing to open SQLite WAL database %q on network/FUSE filesystem (%s); keep database on local disk", dbPath, fsName)
	}
	return nil
}

// IsNetworkFS reports whether path resides on a detected network/FUSE filesystem.
func IsNetworkFS(path string) (bool, string) {
	probe := ResolveSymlinksEvenDangling(path)
	for {
		if _, err := os.Stat(probe); err == nil {
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		probe = parent
	}
	if real, err := filepath.EvalSymlinks(probe); err == nil {
		probe = real
	}
	var st unix.Statfs_t
	if err := unix.Statfs(probe, &st); err != nil {
		return false, ""
	}
	name, ok := networkFSMagics[uint64(st.Type)]
	return ok, name
}
