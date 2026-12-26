//go:build !linux

package main

import "errors"

// statfsPath is only meaningful on Linux nodes; other platforms are supported for local UI development.
func statfsPath(string) (total, used uint64, err error) {
	return 0, 0, errors.New("statfs 仅在 Linux 上可用")
}
