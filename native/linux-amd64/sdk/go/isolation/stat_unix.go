//go:build unix

package isolation

import "os"

func snapshotHandle(_ *os.File, info os.FileInfo) (statFingerprint, error) {
	return snapshotStat(info), nil
}
