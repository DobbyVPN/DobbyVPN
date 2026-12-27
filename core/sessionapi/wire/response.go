// Package wire owns the JSON response contract for every Go control transport.
package wire

import (
	"core/buildinfo"
	"core/sessionapi"
)

// ProtocolVersion is the snapshot schema version. Bump it on any change that an
// older window or CLI cannot handle; every client compares it to its own copy.
// Version 1 includes ParseImportLink as well as the session lifecycle commands.
const ProtocolVersion = 1

// RestartMessage is shown when a client and the service disagree on ProtocolVersion.
const RestartMessage = "The app and the VPN service are different versions. Restart the app."

// Response is the shared JSON envelope used by mobile, desktop and CLI clients.
type Response[T any] struct {
	OK     bool     `json:"ok"`
	Result T        `json:"result,omitempty"`
	Error  *Failure `json:"error,omitempty"`
}

type Profile struct {
	Index       int32  `json:"index"`
	Protocol    string `json:"protocol"`
	Description string `json:"description"`
}
type Failure struct {
	Reason  string `json:"reason,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}
type Configuration struct {
	Digest     string    `json:"digest"`
	Sequence   uint64    `json:"sequence,omitempty"`
	SourceKind string    `json:"source_kind"`
	Profiles   []Profile `json:"profiles"`
}
type Generation struct {
	ActivationID uint64 `json:"activation_id,omitempty"`
	Generation   uint64 `json:"generation"`
	Sequence     uint64 `json:"sequence"`
}
type Selection struct {
	Digest string `json:"digest"`
	Mode   string `json:"mode"`
	Index  int    `json:"index"`
}

// PendingApproval describes an outstanding native authorization operation.
type PendingApproval struct {
	Kind string `json:"kind"`
}

type Snapshot struct {
	SavedProfilesVisible *bool `json:"saved_profiles_visible,omitempty"`

	OfflineAcceptedAt   string           `json:"offline_accepted_at,omitempty"`
	ProtocolVersion     int              `json:"protocol_version"`
	ServiceVersion      string           `json:"service_version"`
	ActiveDigest        string           `json:"active_digest"`
	ActiveMode          string           `json:"active_mode"`
	ActiveIndex         int              `json:"active_index"`
	PendingTarget       *Selection       `json:"pending_target,omitempty"`
	PendingApproval     *PendingApproval `json:"pending_approval,omitempty"`
	CanSwitch           bool             `json:"can_switch"`
	SessionID           string           `json:"session_id"`
	Sequence            uint64           `json:"sequence"`
	Generation          uint64           `json:"generation"`
	ActivationID        *uint64          `json:"activation_id,omitempty"`
	NetworkGeneration   uint64           `json:"network_generation"`
	VPNActive           bool             `json:"vpn_active"`
	CanRetry            bool             `json:"can_retry"`
	State               string           `json:"state"`
	Configured          bool             `json:"configured"`
	LogsUploadAvailable bool             `json:"logs_upload_available"`
	Digest              string           `json:"digest"`
	SourceKind          string           `json:"source_kind"`
	SourceURL           string           `json:"source_url,omitempty"`
	SourceError         string           `json:"source_error,omitempty"`
	Profiles            []Profile        `json:"profiles"`
	ActiveProfile       *Profile         `json:"active_profile,omitempty"`
	LastFailure         *Failure         `json:"last_failure,omitempty"`
	FailureAcknowledged bool             `json:"failure_acknowledged,omitempty"`
	FailureProfile      *Profile         `json:"failure_profile,omitempty"`
	CleanupComplete     bool             `json:"cleanup_complete"`
	Recovering          bool             `json:"recovering"`
	PrimaryAction       string           `json:"primary_action"`

	ServiceRestorePending bool `json:"service_restore_pending,omitempty"`
	// NextRetryAtUnixMs is when a FAILED session retries by itself, in Unix
	// milliseconds; absent when no automatic retry is scheduled.
	NextRetryAtUnixMs int64 `json:"next_retry_at_unix_ms,omitempty"`
	// PublicIP carries the current attempt's before/after public-address
	// observations; absent when no attempt record exists.
	PublicIP *PublicIP `json:"public_ip,omitempty"`
}

// PublicIPMeasurement is one public-address observation. State is "measuring",
// "observed", "unavailable", or "" (not measured yet); Value is present only
// when State is "observed".
type PublicIPMeasurement struct {
	State string `json:"state"`
	Value string `json:"value,omitempty"`
}

// PublicIP is the public-address observation pair of one connection attempt.
type PublicIP struct {
	Before PublicIPMeasurement `json:"before"`
	After  PublicIPMeasurement `json:"after"`
}

func profileResultDTO(in sessionapi.ProfileSummary) Profile {
	return Profile{Index: in.Index, Protocol: string(in.Protocol), Description: in.Description}
}
func profileResultPtr(in *sessionapi.ProfileSummary) *Profile {
	if in == nil {
		return nil
	}
	out := profileResultDTO(*in)
	return &out
}
func profilesDTO(in []sessionapi.ProfileSummary) []Profile {
	out := make([]Profile, len(in))
	for i := range in {
		out[i] = profileResultDTO(in[i])
	}
	return out
}

// SavedInventory is a local presentation projection, not a live snapshot.
type SavedInventory struct {
	SourceURL  string    `json:"source_url"`
	Digest     string    `json:"digest"`
	Profiles   []Profile `json:"profiles"`
	AcceptedAt string    `json:"accepted_at"`
}

func SavedInventoryFrom(in sessionapi.SavedInventory) SavedInventory {
	return SavedInventory{
		SourceURL: in.SourceURL, Digest: in.Digest,
		Profiles: profilesDTO(in.Profiles), AcceptedAt: in.AcceptedAt,
	}
}

func ConfigurationFrom(in sessionapi.ConfigureResult) Configuration {
	return Configuration{
		Digest: in.Digest, Sequence: in.Sequence, SourceKind: string(in.SourceKind),
		Profiles: profilesDTO(in.Profiles),
	}
}
func SnapshotFrom(in sessionapi.SnapshotResult) Snapshot {
	out := Snapshot{
		ProtocolVersion: ProtocolVersion, ServiceVersion: buildinfo.Version,
		ActiveDigest: in.ActiveDigest, ActiveMode: string(in.ActiveMode), ActiveIndex: in.ActiveIndex, CanSwitch: in.CanSwitch,
		SessionID: in.SessionID, Sequence: in.Sequence, Generation: in.Generation,
		ActivationID:      &in.ActivationID,
		NetworkGeneration: in.NetworkGeneration, VPNActive: in.VPNActive, CanRetry: in.CanRetry,
		State: string(in.State), Configured: in.Configured, LogsUploadAvailable: in.LogsUploadAvailable, Digest: in.Digest,
		SourceKind: string(in.SourceKind), SourceURL: in.SourceURL, SourceError: in.SourceError,
		Profiles:            profilesDTO(in.Profiles),
		ActiveProfile:       profileResultPtr(in.ActiveProfile),
		FailureAcknowledged: in.FailureAcknowledged,
		FailureProfile:      profileResultPtr(in.FailureProfile),
		CleanupComplete:     in.CleanupComplete,
		Recovering:          in.Recovering,
		PrimaryAction:       in.PrimaryAction,

		ServiceRestorePending: in.ServiceRestorePending, OfflineAcceptedAt: in.OfflineAcceptedAt,
	}
	// During fallback explicit false means the notice is still delayed.
	// Older protocol-v1 producers only sent the acceptance timestamp.
	if in.OfflineAcceptedAt != "" {
		out.SavedProfilesVisible = &in.SavedProfilesVisible
	}
	if in.PendingApproval != nil {
		out.PendingApproval = &PendingApproval{Kind: string(in.PendingApproval.Kind)}
	}
	if !in.NextRetryAt.IsZero() {
		out.NextRetryAtUnixMs = in.NextRetryAt.UnixMilli()
	}
	if in.PendingTarget != nil {
		out.PendingTarget = &Selection{Digest: in.PendingTarget.Digest, Mode: string(in.PendingTarget.Mode), Index: in.PendingTarget.Index}
	}
	if in.LastFailure != "" {
		out.LastFailure = &Failure{Code: string(in.LastFailure), Message: in.LastFailureMessage}
	}
	if in.PublicIP != nil {
		out.PublicIP = &PublicIP{
			Before: PublicIPMeasurement{State: in.PublicIP.Before.State, Value: in.PublicIP.Before.Value},
			After:  PublicIPMeasurement{State: in.PublicIP.After.State, Value: in.PublicIP.After.Value},
		}
	}
	return out
}
