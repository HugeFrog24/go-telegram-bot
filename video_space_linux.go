package main

import "golang.org/x/sys/unix"

// readDiskSpace reads the space of the file system that holds dir: Bavail,
// what a process that is not root may still take (Bfree counts root's
// reserve too), in blocks of Frsize, or of Bsize where that is 0.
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
	block := uint64(st.Frsize)
	if block == 0 {
		block = uint64(st.Bsize)
	}
	return diskSpace{free: blocksBytes(st.Bavail, block), total: blocksBytes(st.Blocks, block), inodesFree: st.Ffree, inodes: st.Files}, nil
}
