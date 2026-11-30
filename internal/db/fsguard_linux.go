//go:build linux

package db

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Known Linux filesystem magic numbers for network / FUSE / distributed mounts
// where SQLite WAL shared-memory and byte-range locks are unreliable.
var networkFSMagics = map[uint64]string{
	0x6969:     "nfs",
	0x517b:     "smb",
	0xff534d42: "cifs",
	0xfe534d42: "smb2",
	0x65735546: "fuse",
	0x01021997: "9p",
	0x5346414f: "afs",
	0x00c36400: "ceph",
	0x47504653: "gpfs",
	0x0bd00bd0: "lustre",
	0x65735543: "fusectl",
}

// CheckLocalDisk verifies that dbPath does not reside on a network or FUSE
// filesystem where SQLite WAL locking is unsafe.
func CheckLocalDisk(dbPath string) error {
	dir := filepath.Dir(dbPath)
	// Walk upward to the nearest existing directory so the check works even
	// before parent directories are created.
	probe := dir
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

	var st unix.Statfs_t
	if err := unix.Statfs(probe, &st); err != nil {
		// If statfs fails unexpectedly, do not silently break exotic local setups.
		return nil
	}
	if fsName, blocked := networkFSMagics[uint64(st.Type)]; blocked {
		return fmt.Errorf(
			"refusing to open SQLite WAL database %q on network/FUSE filesystem (%s); keep memory.db on local disk (or set database.allow_network_fs: true / --allow-network-fs to override)",
			dbPath, fsName,
		)
	}
	return nil
}

// IsNetworkFS reports whether path resides on a detected network/FUSE filesystem.
func IsNetworkFS(path string) (bool, string) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return false, ""
	}
	name, ok := networkFSMagics[uint64(st.Type)]
	return ok, name
}
