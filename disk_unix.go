//go:build unix

package pulse

import "syscall"

// diskSpace returns a directory's disk's size and the space free for
// unprivileged users, in bytes, as PHP's disk_total_space and
// disk_free_space do.
func diskSpace(directory string) (total, free uint64, err error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(directory, &stat); err != nil {
		return 0, 0, err
	}
	size := uint64(stat.Bsize)

	return uint64(stat.Blocks) * size, uint64(stat.Bavail) * size, nil
}
