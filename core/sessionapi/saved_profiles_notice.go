package sessionapi

import "time"

const savedProfilesNoticeDelay = 30 * time.Second

// One owner per continuous use of an accepted cached inventory. The pointer
// fences queued callbacks even if the source, digest and saved date recur.
type savedProfilesUse struct {
	timer   *time.Timer
	visible bool
}

func (s *session) acceptSavedProfilesLocked(loaded LoadedConfig, digest string) {
	if s.savedProfiles != nil && loaded.OfflineAcceptedAt != "" &&
		loaded.OfflineAcceptedAt == s.offlineAcceptedAt &&
		loaded.SourceURL == s.loaded.sourceURL && digest == s.loaded.digest {
		return
	}
	if current := s.savedProfiles; current != nil {
		current.timer.Stop()
		s.savedProfiles = nil
	}
	if loaded.OfflineAcceptedAt == "" {
		return
	}
	use := &savedProfilesUse{}
	s.savedProfiles = use
	use.timer = time.AfterFunc(savedProfilesNoticeDelay, func() { s.savedProfilesDeadline(use) })
}

func (s *session) savedProfilesDeadline(use *savedProfilesUse) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.savedProfiles == use {
		s.revealSavedProfilesLocked()
	}
}

func (s *session) revealSavedProfilesLocked() {
	if current := s.savedProfiles; current != nil && !current.visible {
		current.visible = true
		current.timer.Stop()
		// Configure, Start and manual Refresh fence on sequence. This
		// presentation transition must not invalidate those requests.
		s.notifySnapshotLocked()
	}
}

func (s *session) savedProfilesVisibleLocked() bool {
	return s.savedProfiles != nil && s.savedProfiles.visible
}
