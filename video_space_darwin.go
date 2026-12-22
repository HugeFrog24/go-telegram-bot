package main

import "golang.org/x/sys/unix"

// readDiskSpace reads the space of the file system that holds dir: Bavail,
// what a process that is not root may still take. It gives no inodes, as
// APFS makes them as it needs them.
func readDiskSpace(dir string) (diskSpace, error) {
	var st unix.Statfs_t
	for {
		err := unix.Statfs(dir, &st)
		if err == nil {
			break
		}
		if err != unix.EINTR {
			return diskSpace{}, err
		}
	}
	return diskSpace{free: blocksBytes(st.Bavail, uint64(st.Bsize)), total: blocksBytes(st.Blocks, uint64(st.Bsize))}, nil
}
