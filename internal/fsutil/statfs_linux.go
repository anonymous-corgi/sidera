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

func statfsFor(path string) (unix.Statfs_t, error) {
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
	return st, unix.Statfs(probe, &st)
}

// CheckLocalDisk refuses to open SQLite WAL databases on network/FUSE filesystems
// or when the filesystem type cannot be determined.
func CheckLocalDisk(dbPath string) error {
	st, err := statfsFor(dbPath)
	if err != nil {
		return fmt.Errorf("cannot verify local filesystem for database %q: %w", dbPath, err)
	}
	if fsName, isNet := networkFSMagics[uint64(st.Type)]; isNet {
		return fmt.Errorf("refusing to open SQLite WAL database %q on network/FUSE filesystem (%s); keep database on local disk", dbPath, fsName)
	}
	return nil
}

// IsNetworkFS reports whether path resides on a detected network/FUSE filesystem.
func IsNetworkFS(path string) (bool, string) {
	st, err := statfsFor(path)
	if err != nil {
		return false, ""
	}
	name, ok := networkFSMagics[uint64(st.Type)]
	return ok, name
}
