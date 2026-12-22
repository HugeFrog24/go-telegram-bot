package main

import "golang.org/x/sys/windows"

// readDiskSpace reads the space of the volume that holds dir: the bytes
// available to the caller, which a disk quota may make fewer than the
// volume's free ones. A volume counts no inodes. The path ends in a
// backslash, as GetDiskFreeSpaceEx wants a UNC name to.
func readDiskSpace(dir string) (space diskSpace, err error) {
	path, err := windows.UTF16PtrFromString(dir + `\`)
	if err != nil {
		return diskSpace{}, err
	}
	err = windows.GetDiskFreeSpaceEx(path, &space.free, &space.total, nil)
	return space, err
}
