namespace DobbyVPN.Windows;

// A notice belongs to an explicit Auto activation accepted for this window.
// A recreated window displays retained failures inline until its own Start.
internal sealed class AutoConnectFailureNotice
{
    internal readonly record struct UploadOwner(string SessionId, ulong ActivationId);
    private string? _sessionId;
    private ulong _activationId;
    private string? _uploadDigest;
    private bool _presented;
    private bool _open;
    private UploadOwner? _connectedFeedbackOwner;

    internal void Track(string sessionId, ulong activationId)
    {
        Reset();
        _connectedFeedbackOwner = null;
        _sessionId = sessionId;
        _activationId = activationId;
    }

    internal void Reset()
    {
        _sessionId = null;
        _activationId = 0;
        _uploadDigest = null;
        _presented = _open = false;
    }

    internal void Dismiss() => _open = false;

    internal string? UploadDigest(Snapshot? snapshot) =>
        _open && _uploadDigest is { Length: > 0 } digest && snapshot is { LogsUploadAvailable: true } &&
        snapshot.SessionId == _sessionId && snapshot.ActivationId == _activationId && snapshot.BackendDigest == digest
            ? digest : null;

    internal UploadOwner? OpenUploadOwner => _open && _sessionId is { } sessionId
        ? new UploadOwner(sessionId, _activationId) : null;

    // Dismissal leaves this activation's completed upload eligible for the
    // footer. Stop, success and a replacement activation end that ownership.
    internal bool OwnsUploadFeedback(UploadOwner owner, Snapshot? snapshot) =>
        TracksLogFeedback(owner) && snapshot is not null && snapshot.SessionId == owner.SessionId &&
        snapshot.ActivationId == owner.ActivationId && !EndsNotice(snapshot);

    // Polling can temporarily lose Snapshot without closing the card. Keep an
    // owned result in memory until a fresh snapshot can confirm or retire it.
    internal bool RetainsLogFeedback(UploadOwner owner, Snapshot? snapshot) =>
        snapshot is null ? TracksLogFeedback(owner) : OwnsUploadFeedback(owner, snapshot);

    // Success ends the card but can leave its receipt or export error in the main window.
    internal bool RetainsConnectedFeedback(UploadOwner owner, Snapshot? snapshot) =>
        snapshot is null ? _connectedFeedbackOwner == owner :
        MatchesOwner(owner, snapshot) && (_connectedFeedbackOwner == owner ||
            TracksLogFeedback(owner) && snapshot.State == "CONNECTED");

    private static bool MatchesOwner(UploadOwner owner, Snapshot snapshot) =>
        snapshot.SessionId == owner.SessionId && snapshot.ActivationId == owner.ActivationId;

    private bool TracksLogFeedback(UploadOwner owner) =>
        _presented && _sessionId == owner.SessionId && _activationId == owner.ActivationId;

    private static bool EndsNotice(Snapshot snapshot) =>
        snapshot.FailureAcknowledged || snapshot.State is "CONNECTED" or "STOPPING" or "IDLE" or "CONFIGURED" ||
        snapshot.State == "FAILED" && (snapshot.ActiveMode != "AUTO_SELECT" || snapshot.LastFailure?.Code != "PROBE_FAILED");

    internal bool Update(Snapshot? snapshot, bool canPresent)
    {
        if (snapshot is not null && _connectedFeedbackOwner is { } connected && !MatchesOwner(connected, snapshot))
            _connectedFeedbackOwner = null;
        if (_sessionId is null) return false;
        if (snapshot is null) return canPresent && _open;
        if (snapshot.SessionId != _sessionId || (snapshot.ActivationId is { } current && current > _activationId))
        {
            Reset();
            return false;
        }
        // Polling can still be applying a pre-Start snapshot.
        if (snapshot.ActivationId != _activationId) return canPresent && _open;
        if (snapshot.PendingTarget is not null || snapshot.Recovering || snapshot.ServiceRestorePending)
        {
            _open = false;
            return false;
        }
        if (EndsNotice(snapshot))
        {
            if (snapshot.State == "CONNECTED" && _presented)
                _connectedFeedbackOwner = new UploadOwner(_sessionId, _activationId);
            Reset();
            return false;
        }
        // PROBE_FAILED ends the observed batch even when another batch is scheduled.
        // Keep the first exhaustion and its recipient through a modal import and later probes.
        if (snapshot.State == "FAILED" && !_presented)
        {
            // The loaded subscription can change while this activation still
            // owns the failed connection. Never borrow its upload recipient.
            _uploadDigest = snapshot.ActiveDigest;
            _presented = true;
            _open = true;
        }
        return canPresent && _open;
    }
}
