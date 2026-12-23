//go:build !linux && !android

package tunnel

func readProcResources(string) (openFDs, eventFDs, rssBytes int64) {
	return -1, -1, -1
}
