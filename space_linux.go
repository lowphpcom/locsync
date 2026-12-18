package main

import (
	"fmt"
	"golang.org/x/sys/unix"
	"path/filepath"
)

func space(path string, reserve int64) error {
	var st unix.Statfs_t
	if err := unix.Statfs(filepath.Dir(path), &st); err != nil {
		return err
	}
	if int64(st.Bavail)*st.Bsize < reserve<<20 {
		return fmt.Errorf("disk reserve: require %d MiB free", reserve)
	}
	return nil
}
