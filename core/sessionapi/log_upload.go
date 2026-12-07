package sessionapi

import (
	"context"
	"encoding/base64"
	"net/url"

	"github.com/google/uuid"
)

const (
	LogUploadMaxBytes       int64 = 150000000
	LogUploadTimeoutSeconds int64 = 900
)

type LogUploadPreparation struct {
	Reference      string `json:"reference"`
	Destination    string `json:"destination"`
	Authorization  string `json:"authorization"`
	Provider       string `json:"provider"`
	MaxBytes       int64  `json:"max_bytes"`
	TimeoutSeconds int64  `json:"timeout_seconds"`
}

// PrepareLogUpload fences the accepted inventory and returns immutable upload
// parameters. The caller owns archive creation and the network transfer, so it
// supplies the completed archive's exact size before this fenced preparation.
//
// Only the configuration digest is fenced: the same digest is the same
// accepted body, so the same logs endpoint. The session ID is accepted for
// wire compatibility and ignored, because an ID from before a provider or
// service restart must not block an upload to the same destination.
func (m *Manager) PrepareLogUpload(_ context.Context, _ string, digest string, archiveBytes int64) (LogUploadPreparation, error) {
	if digest == "" {
		return LogUploadPreparation{}, failure(FailureInvalidArgument, "configuration digest is required")
	}
	s, err := m.get("")
	if err != nil {
		return LogUploadPreparation{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The messages below are shown to the user as they are.
	if s.loaded.digest == "" {
		return LogUploadPreparation{}, failure(FailureNotConfigured, "The VPN service hasn't loaded the configuration yet, so logs weren't uploaded. Try again later, or export logs to share them.")
	}
	if digest != s.loaded.digest {
		return LogUploadPreparation{}, failure(FailureConflict, "The configuration changed while logs were being prepared. Try again.")
	}
	if s.logsEndpoint == "" {
		return LogUploadPreparation{}, failure(FailureConflict, "Log upload isn't available for this configuration. Export logs to share them.")
	}
	if err = validateLogsEndpoint(s.logsEndpoint); err != nil {
		return LogUploadPreparation{}, failure(FailureInternal, "accepted log endpoint is invalid")
	}
	if archiveBytes <= 0 {
		return LogUploadPreparation{}, failure(FailureInvalidArgument, "diagnostics archive is empty")
	}
	if archiveBytes > LogUploadMaxBytes {
		return LogUploadPreparation{}, failure(FailureInvalidArgument, "diagnostics archive exceeds upload size limit")
	}
	endpoint, err := url.Parse(s.logsEndpoint)
	if err != nil {
		return LogUploadPreparation{}, failure(FailureInternal, "accepted log endpoint is invalid")
	}
	authorization := ""
	if endpoint.User != nil {
		password, _ := endpoint.User.Password()
		authorization = "Basic " + base64.StdEncoding.EncodeToString([]byte(endpoint.User.Username()+":"+password))
		endpoint.User = nil
	}
	provider := endpoint.String()
	id, err := uuid.NewV7()
	if err != nil {
		return LogUploadPreparation{}, failureWithCause(FailureInternal, "could not allocate upload reference", err)
	}
	reference := id.String()
	return LogUploadPreparation{
		Reference:      reference,
		Destination:    provider + reference + ".gz",
		Authorization:  authorization,
		Provider:       provider,
		MaxBytes:       LogUploadMaxBytes,
		TimeoutSeconds: LogUploadTimeoutSeconds,
	}, nil
}
