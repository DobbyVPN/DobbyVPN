package sessionapi

import (
	"context"
	"runtime"

	"core/log"
)

// Mobile providers have separate subscription refresh admission.
const desktopOfflineRefresh = runtime.GOOS != "android" && runtime.GOOS != "ios"

type offlineRefreshRequest struct {
	source         string
	epoch          uint64
	generation     uint64
	cancel         context.CancelFunc
	retryOnFailure bool
}

func (s *session) offlineRefreshReadyLocked() bool {
	return s.offlineRefreshPending && s.offlineAcceptedAt != "" && s.loaded.sourceKind == ConfigSourceURL &&
		s.loaded.sourceURL != "" && s.configurationLoads == 0 && s.attemptCtx != nil && s.attemptCtx.Err() == nil &&
		s.vpnActive && s.state == StateConnected && !s.stopRequested && !s.closing
}

// CONNECTED and network events share one reservation per current owner. The
// cached inventory stays pending through a failed fetch or save. A network
// event that overlaps the fetch can supply one retry if it fails.
func (m *Manager) scheduleOfflineRefreshLocked(s *session, networkEvent bool) {
	if !s.offlineRefreshReadyLocked() {
		return
	}
	if current := s.offlineRefresh; current != nil {
		if current.epoch == s.restoreEpoch && current.generation == s.generation {
			current.retryOnFailure = current.retryOnFailure || networkEvent
			return
		}
		s.cancelOfflineRefreshLocked()
	}
	ctx, cancel := context.WithCancel(s.attemptCtx)
	request := &offlineRefreshRequest{source: s.loaded.sourceURL, epoch: s.restoreEpoch, generation: s.generation, cancel: cancel}
	s.offlineRefresh = request
	go m.refreshAfterOfflineRestore(ctx, s, request)
}

func (s *session) cancelOfflineRefreshLocked() {
	if s.offlineRefresh != nil {
		s.offlineRefresh.cancel()
		s.offlineRefresh = nil
	}
}

func (m *Manager) refreshAfterOfflineRestore(ctx context.Context, s *session, request *offlineRefreshRequest) {
	defer request.cancel()
	var loaded LoadedConfig
	var parsed parsedConfig
	err := ctx.Err()
	if err == nil {
		loaded, parsed, err = loadConfig(ctx, freshSubscriptionLoader(m.loader), []byte(request.source))
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.offlineRefresh != request {
		return
	}
	s.offlineRefresh = nil
	if ctx.Err() != nil || s.restoreEpoch != request.epoch || s.generation != request.generation ||
		s.loaded.sourceURL != request.source || !s.offlineRefreshReadyLocked() {
		return
	}

	if err == nil && (loaded.Kind != ConfigSourceURL || loaded.SourceURL != request.source || loaded.OfflineAcceptedAt != "") {
		err = failure(FailureConflict, "recovered configuration source changed")
	}
	if err == nil {
		_, err = m.acceptConfigurationLocked(ctx, s, loaded, parsed, configurationAcceptance{offlineRefresh: true})
	}
	if err != nil {
		log.Error("sessionapi", "offline inventory refresh failed", map[string]any{
			logGeneration: request.generation, "failure_code": string(CodeOf(err)),
		})
		if request.retryOnFailure {
			m.scheduleOfflineRefreshLocked(s, false)
		}
	}
}
