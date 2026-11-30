//go:build !linux

package db

// CheckLocalDisk is a no-op on non-Linux platforms; documentation still advises
// keeping SQLite WAL databases on local disk.
func CheckLocalDisk(_ string) error {
	return nil
}

// IsNetworkFS returns false on non-Linux platforms.
func IsNetworkFS(_ string) (bool, string) {
	return false, ""
}
