using System.Text.Json;
using System.Text.Json.Serialization;

namespace DobbyVPN.Windows;

internal sealed class Snapshot : IJsonOnDeserialized
{
    [JsonRequired, JsonPropertyName("protocol_version")] public int ProtocolVersion { get; init; }
    [JsonRequired, JsonPropertyName("service_version")] public string ServiceVersion { get; init; } = "";
    [JsonRequired, JsonPropertyName("session_id")] public string SessionId { get; init; } = "";
    [JsonRequired, JsonPropertyName("sequence")] public long Sequence { get; init; }
    [JsonRequired, JsonPropertyName("generation")] public long Generation { get; init; }
    [JsonPropertyName("activation_id")] public ulong? ActivationId { get; init; }
    [JsonRequired, JsonPropertyName("network_generation")] public ulong NetworkGeneration { get; init; }
    [JsonRequired, JsonPropertyName("vpn_active")] public bool VpnActive { get; init; }
    [JsonRequired, JsonPropertyName("can_retry")] public bool CanRetry { get; init; }
    [JsonRequired, JsonPropertyName("state")] public string State { get; init; } = "IDLE";
    [JsonRequired, JsonPropertyName("primary_action")] public string PrimaryAction { get; init; } = "NONE";
    [JsonRequired, JsonPropertyName("logs_upload_available")] public bool LogsUploadAvailable { get; init; }
    [JsonRequired, JsonPropertyName("source_kind")] public string SourceKind { get; init; } = "";
    [JsonRequired, JsonPropertyName("configured")] public bool Configured { get; set; }
    [JsonPropertyName("source_url")] public string SourceUrl { get; set; } = "";
    [JsonPropertyName("offline_accepted_at")] public string OfflineAcceptedAt { get; set; } = "";
    [JsonPropertyName("saved_profiles_visible")] public bool SavedProfilesVisible { get; set; }
    [JsonPropertyName("source_error")] public string SourceError { get; init; } = "";
    [JsonPropertyName("active_profile")] public Profile? ActiveProfile { get; init; }
    [JsonPropertyName("last_failure")] public Failure? LastFailure { get; init; }
    [JsonPropertyName("failure_acknowledged")] public bool FailureAcknowledged { get; init; }
    [JsonPropertyName("failure_profile")] public Profile? FailureProfile { get; init; }
    [JsonRequired, JsonPropertyName("cleanup_complete")] public bool CleanupComplete { get; init; }
    [JsonRequired, JsonPropertyName("recovering")] public bool Recovering { get; init; }
    [JsonPropertyName("service_restore_pending")] public bool ServiceRestorePending { get; init; }
    [JsonPropertyName("next_retry_at_unix_ms")] public long NextRetryAtUnixMs { get; init; }
    [JsonRequired, JsonPropertyName("digest")] public string Digest { get; set; } = "";
    [JsonRequired, JsonPropertyName("profiles")] public Profile[] Profiles { get; set; } = [];
    [JsonRequired, JsonPropertyName("active_digest")] public string ActiveDigest { get; init; } = "";
    [JsonRequired, JsonPropertyName("active_mode")] public string ActiveMode { get; init; } = "";
    [JsonRequired, JsonPropertyName("active_index")] public int ActiveIndex { get; init; }
    [JsonPropertyName("pending_target")] public Selection? PendingTarget { get; init; }
    [JsonRequired, JsonPropertyName("can_switch")] public bool CanSwitch { get; init; }
    [JsonPropertyName("public_ip")] public PublicIP? PublicIP { get; init; }

    private string? _backendDigest;
    private bool _legacySavedProfilesNotice;

    internal string BackendDigest => _backendDigest ?? Digest;

    internal bool CanUploadDisplayedInventory =>
        LogsUploadAvailable && Digest.Length > 0 && Digest == BackendDigest;

    internal void ObserveSavedProfiles(Snapshot previous)
    {
        if (previous.SavedProfilesVisible && !previous._legacySavedProfilesNotice &&
            previous.SessionId == SessionId && previous.Sequence == Sequence &&
            previous.SourceUrl == SourceUrl && previous.Digest == Digest &&
            previous.OfflineAcceptedAt == OfflineAcceptedAt && OfflineAcceptedAt.Length > 0)
            SavedProfilesVisible = true;
    }

    internal bool TryReconcileManualSnapshot(Snapshot displayed)
    {
        if (Sequence < displayed.Sequence) return false;
        // A poll can reveal the notice while the manual read is in flight.
        ObserveSavedProfiles(displayed);
        return true;
    }

    internal void RetainDisplayedInventory(Snapshot previous)
    {
        _backendDigest ??= Digest;
        if (SourceUrl != previous.SourceUrl || Digest != previous.Digest)
        {
            OfflineAcceptedAt = previous.OfflineAcceptedAt;
            SavedProfilesVisible = false;
        }
        Configured = previous.Configured;
        SourceUrl = previous.SourceUrl;
        Digest = previous.Digest;
        Profiles = previous.Profiles;
    }

    void IJsonOnDeserialized.OnDeserialized()
    {
        if (Sequence < 0 || Generation < 0)
            throw new JsonException("Negative snapshot generation or sequence.");
        if (Profiles.Any(profile => profile is null))
            throw new JsonException("Snapshot profiles must contain profile objects.");
    }

    internal static Snapshot Decode(JsonElement payload)
    {
        int version = payload.TryGetProperty("protocol_version", out var field) ? field.GetInt32() : 0;
        SessionProtocol.RequireCompatible(version);
        var snapshot = payload.Deserialize<Snapshot>(Options) ?? throw new JsonException("Missing snapshot.");
        // Older v1 services only sent the timestamp. Never carry this inferred
        // notice into a current service's explicit delay for the same inventory.
        if (snapshot.OfflineAcceptedAt.Length > 0 && !payload.TryGetProperty("saved_profiles_visible", out _))
        {
            snapshot._legacySavedProfilesNotice = true;
            snapshot.SavedProfilesVisible = true;
        }
        return snapshot;
    }

    internal void RequireUnchangedConnection(Snapshot latest)
    {
        static bool SameTarget(Selection? left, Selection? right) => left is null ? right is null
            : right is not null && left.Digest == right.Digest && left.Mode == right.Mode && left.Index == right.Index;
        if (latest.Sequence < Sequence || latest.SessionId != SessionId || latest.Digest != Digest ||
            latest.Generation != Generation || latest.ActivationId != ActivationId || latest.NetworkGeneration != NetworkGeneration ||
            latest.VpnActive != VpnActive || latest.State != State || latest.PrimaryAction != PrimaryAction ||
            latest.ActiveDigest != ActiveDigest || latest.ActiveMode != ActiveMode || latest.ActiveIndex != ActiveIndex ||
            latest.CleanupComplete != CleanupComplete || latest.Recovering != Recovering ||
            !SameTarget(PendingTarget, latest.PendingTarget))
            throw new InvalidOperationException("Connection changed before Start. Refresh and try again.");
    }

    internal bool MatchesRetryTarget(Snapshot? other) =>
        other is not null && other.SessionId == SessionId && other.ActivationId == ActivationId &&
        other.ActiveDigest == ActiveDigest && other.ActiveMode == ActiveMode &&
        (ActiveMode != "PROFILE_INDEX" || other.ActiveIndex == ActiveIndex);

    internal bool HasUnacknowledgedTerminalFailure => Generation > 0 && LastFailure is not null &&
        !FailureAcknowledged && CleanupComplete && !VpnActive && State is "IDLE" or "FAILED";

    internal string? SessionStatus => Recovering ? "reconnecting" : State switch
    {
        "CONNECTED" => "connected",
        "PROBING" or "PREPARING" => "connecting",
        "STOPPING" => "stopping",
        _ => LastFailure is not null && !FailureAcknowledged ? "failed" : null
    };

    internal string? ProfileStatus(int index)
    {
        if (ActiveDigest != Digest) return null;
        var target = SessionStatus == "failed" ? FailureProfile ?? ActiveProfile : ActiveProfile;
        var matches = target is not null ? target.Index == index : ActiveMode == "PROFILE_INDEX" && ActiveIndex == index;
        return matches ? SessionStatus : null;
    }

    internal Profile? Orphan => ActiveDigest == Digest ? null
        : SessionStatus == "failed" ? FailureProfile ?? ActiveProfile
        : PrimaryAction == "STOP" && State != "FAILED" ? ActiveProfile : null;

    internal object StopParameters() => ActivationId is { } activation && activation > 0
        ? new { session_id = SessionId, generation = Generation, activation_id = activation }
        : (object)new { session_id = SessionId, generation = Generation };

    private static readonly JsonSerializerOptions Options = new() { RespectNullableAnnotations = true };
}

internal sealed class Selection
{
    [JsonRequired, JsonPropertyName("digest")] public string Digest { get; init; } = "";
    [JsonRequired, JsonPropertyName("mode")] public string Mode { get; init; } = "";
    [JsonRequired, JsonPropertyName("index")] public int Index { get; init; }
}

internal sealed class Profile
{
    [JsonRequired, JsonPropertyName("index")] public int Index { get; init; }
    [JsonRequired, JsonPropertyName("protocol")] public string Protocol { get; init; } = "";
    [JsonRequired, JsonPropertyName("description")] public string Description { get; init; } = "";
}

internal sealed class Failure
{
    [JsonRequired, JsonPropertyName("code")] public string Code { get; init; } = "";
    [JsonRequired, JsonPropertyName("message")] public string Message { get; init; } = "";
}

internal sealed class PublicIP
{
    [JsonPropertyName("before")] public PublicIPMeasurement Before { get; init; } = new();
    [JsonPropertyName("after")] public PublicIPMeasurement After { get; init; } = new();
}

internal sealed class PublicIPMeasurement
{
    [JsonPropertyName("state")] public string State { get; init; } = "";
    [JsonPropertyName("value")] public string Value { get; init; } = "";
}
