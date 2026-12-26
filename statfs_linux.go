//go:build linux

package main

import "syscall"

// statfsPath returns total and used bytes of the filesystem containing path.
func statfsPath(path string) (total, used uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bsize := uint64(st.Bsize)
	total = uint64(st.Blocks) * bsize
	if st.Blocks >= st.Bfree {
		used = uint64(st.Blocks-st.Bfree) * bsize
	}
	return total, used, nil
}
