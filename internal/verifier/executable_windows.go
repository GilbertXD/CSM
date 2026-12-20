package verifier

import (
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

// Resolve the actual opened executable. A Windows tool cache may contain
// directory junctions across drives that cannot be walked component by component.
func canonicalExecutable(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	buf := make([]uint16, windows.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(windows.Handle(file.Fd()), &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if n >= uint32(len(buf)) {
			buf = make([]uint16, n+1)
			continue
		}
		result := windows.UTF16ToString(buf[:n])
		if unc, ok := strings.CutPrefix(result, "\\\\?\\UNC\\"); ok {
			return "\\\\" + unc, nil
		}
		return strings.TrimPrefix(result, "\\\\?\\"), nil
	}
}
