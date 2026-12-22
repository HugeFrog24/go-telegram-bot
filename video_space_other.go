//go:build !linux && !darwin && !windows

package main

import "errors"

// readDiskSpace is not written for this platform: videos are kept whatever
// the disk has free (roomForVideo).
func readDiskSpace(string) (diskSpace, error) { return diskSpace{}, errors.ErrUnsupported }
