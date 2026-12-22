package tunnel

import (
	"core/log"
	"core/tunnel/platform_engine"
	"fmt"
	"math"
	"runtime"
	"runtime/metrics"
)

type processResourceSample struct {
	OpenFDs, EventFDs            int64
	HeapInuseBytes, HeapSysBytes int64
	Goroutines, RSSBytes         int64
}

func boundedInt64(value uint64) int64 {
	if value > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(value) // #nosec G115 -- value is bounded by math.MaxInt64 above.
}

func sampleProcessResources() processResourceSample {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	openFDs, eventFDs, rssBytes := readProcResources("/proc/self")
	return processResourceSample{
		OpenFDs: openFDs, EventFDs: eventFDs,
		HeapInuseBytes: boundedInt64(mem.HeapInuse), HeapSysBytes: boundedInt64(mem.HeapSys),
		Goroutines: int64(runtime.NumGoroutine()), RSSBytes: rssBytes,
	}
}

func (e *Engine) logProcessResources(event string) {
	if e == nil {
		return
	}
	sample := sampleProcessResources()
	log.Infof(Category,
		"[Engine] session resources event=%s session=%s network_generation=%d cleanup_complete=%t open_fds=%d eventfd=%d go_heap_inuse_bytes=%d go_heap_sys_bytes=%d go_goroutines=%d rss_bytes=%d",
		event, e.networkSession, e.networkGeneration, event == "end", sample.OpenFDs, sample.EventFDs,
		sample.HeapInuseBytes, sample.HeapSysBytes, sample.Goroutines, sample.RSSBytes)
}

// ResourceDiagnostics samples the current attempt without waiting for lifecycle
// locks. It is safe to call from a platform state notification during teardown.
func ResourceDiagnostics() string {
	samples := []metrics.Sample{
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
	}
	metrics.Read(samples)
	heap := samples[0].Value.Uint64()
	total := samples[1].Value.Uint64()
	released := samples[2].Value.Uint64()
	var activeTCP, peakTCP, activeUDP, peakUDP int64
	var generation, udpRefused uint64
	if proxy := activeFlowDiagnostics.Load(); proxy != nil {
		generation = proxy.generation
		activeTCP, peakTCP = proxy.activeTCP.Load(), proxy.peakTCP.Load()
		activeUDP, peakUDP = proxy.activeUDP.Load(), proxy.peakUDP.Load()
		udpRefused = proxy.udpRefused.Load()
	}
	sample := fmt.Sprintf("go_heap_bytes=%d go_runtime_bytes=%d generation=%d activeTCP=%d peakTCP=%d activeUDP=%d peakUDP=%d",
		heap, total-released, generation, activeTCP, peakTCP, activeUDP, peakUDP)
	// Only the iOS stack limits TCP admission; other platforms keep the sample unchanged.
	if active, pending, waited, refused, ok := platform_engine.TCPAdmissionDiagnostics(); ok {
		sample += fmt.Sprintf(" admitActiveTCP=%d admitPendingTCP=%d admitWaitedTCP=%d admitRefusedTCP=%d admitRefusedUDP=%d", active, pending, waited, refused, udpRefused)
	}
	return sample
}
