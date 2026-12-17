//go:build !unix

package fsutil

func isPlatformUnsupported(_ error) bool { return false }
