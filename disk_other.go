//go:build !unix

package pulse

// diskSpace isn't supported here, so the Servers card shows no disks.
func diskSpace(string) (total, free uint64, err error) {
	return 0, 0, errUnsupported
}
