//go:build linux || android

package tunnel

import (
	"errors"
	"math"
	"os"
	"strconv"
	"strings"
)

// readProcResources samples process-wide resources. Unavailable or unreadable
// sources return -1 independently instead of blocking lifecycle cleanup.
func readProcResources(root string) (openFDs, eventFDs, rssBytes int64) {
	openFDs, eventFDs, rssBytes = -1, -1, -1
	if file, err := os.Open(root + "/fd"); err == nil {
		own := strconv.FormatUint(uint64(file.Fd()), 10)
		names, readErr := file.Readdirnames(-1)
		closeErr := file.Close()
		if readErr == nil && closeErr == nil {
			openFDs, eventFDs = countProcFDs(root+"/fd/", own, names)
		}
	}
	if data, err := os.ReadFile(root + "/status"); err == nil {
		rssBytes = parseProcRSS(string(data))
	}
	return openFDs, eventFDs, rssBytes
}

func countProcFDs(directory, own string, names []string) (openFDs, eventFDs int64) {
	for _, name := range names {
		if name == own {
			continue
		}
		target, err := os.Readlink(directory + name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return -1, -1
		}
		openFDs++
		if target == "anon_inode:[eventfd]" {
			eventFDs++
		}
	}
	return openFDs, eventFDs
}

func parseProcRSS(status string) int64 {
	for _, line := range strings.Split(status, "\n") {
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[0] != "VmRSS:" || fields[2] != "kB" {
			return -1
		}
		kib, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || kib < 0 || kib > math.MaxInt64/1024 {
			return -1
		}
		return kib * 1024
	}
	return -1
}
