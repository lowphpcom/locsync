package main

import (
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

// Never guess a rename from equal content. Many unrelated files can be empty.
// Birth time distinguishes a moved inode from a recycled inode after unlink.
func sourceIdentity(path string, st *syscall.Stat_t) string {
	if st.Mode&unix.S_IFMT == unix.S_IFREG && st.Nlink != 1 {
		return ""
	}
	var x unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BTIME|unix.STATX_INO, &x); err != nil ||
		x.Mask&unix.STATX_BTIME == 0 || x.Ino != st.Ino || x.Btime.Sec == 0 {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d:%d:%d", x.Dev_major, x.Dev_minor, x.Ino, x.Btime.Sec, x.Btime.Nsec)
}

func uniqueIdentities(entries []entry) map[string]entry {
	ids := map[string]entry{}
	for _, e := range entries {
		if e.Identity == "" {
			continue
		}
		if _, seen := ids[e.Identity]; seen {
			ids[e.Identity] = entry{}
			continue
		}
		ids[e.Identity] = e
	}
	return ids
}

func renameSources(before, after manifest) map[string]bool {
	old := uniqueIdentities(before.Entries)
	result := map[string]bool{}
	for id, dst := range uniqueIdentities(after.Entries) {
		src := old[id]
		if src.Path != "" && dst.Path != "" && src.Path != dst.Path && src.Dir == dst.Dir {
			result[src.Path] = true
		}
	}
	return result
}
