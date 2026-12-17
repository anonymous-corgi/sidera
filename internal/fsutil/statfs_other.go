//go:build !linux

package fsutil

// CheckLocalDisk is a no-op on non-Linux platforms.
func CheckLocalDisk(_ string) error { return nil }

// IsNetworkFS returns false on non-Linux platforms.
func IsNetworkFS(_ string) (bool, string) { return false, "" }
