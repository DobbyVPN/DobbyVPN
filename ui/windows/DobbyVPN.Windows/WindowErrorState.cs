using System.IO;

namespace DobbyVPN.Windows;

internal sealed class StartResponseLostException(Exception cause) : IOException(cause.Message, cause) { }

internal enum SnapshotFailure
{
    ServiceUnavailable,
    ProtocolMismatch,
}

/// <summary>Keeps service availability separate from errors in user operations.</summary>
internal sealed class WindowErrorState
{
    private SnapshotFailure? _snapshotFailure;
    private RetryConflict? _retryConflict;
    private StartTarget? _unansweredStart;

    private sealed record RetryConflict(string SessionId, ulong ActivationId, long Generation);
    internal readonly record struct StartTarget(Snapshot Origin, string Mode, int Index, string Digest);

    internal string Operation { get; set; } = "";
    internal string ConnectionAction { get; private set; } = "";

    internal void FailConnectionAction(string message, Snapshot? retryOrigin = null)
    {
        ConnectionAction = message;
        _unansweredStart = null;
        _retryConflict = retryOrigin is { ActivationId: ulong activation } && activation > 0
            ? new RetryConflict(retryOrigin.SessionId, activation, retryOrigin.Generation)
            : null;
    }

    internal void FailStartAction(Exception error, StartTarget target, bool retry, string? observedSession, Snapshot? snapshot)
    {
        if (observedSession is not null && observedSession != target.Origin.SessionId) return;
        FailConnectionAction(error.Message,
            retry && error is BackendCommandException { Code: "CONFLICT" } ? target.Origin : null);
        if (error is StartResponseLostException) _unansweredStart = target;
        ObserveConnection(snapshot);
    }

    internal void ClearConnectionAction()
    {
        ConnectionAction = "";
        _retryConflict = null;
        _unansweredStart = null;
    }

    internal void ObserveConnection(Snapshot? snapshot)
    {
        if (snapshot is not { State: "CONNECTED", Recovering: false, PendingTarget: null }) return;
        // A background retry can beat the manual Retry's sequence fence.
        // Clear only that conflict after the same activation actually connects.
        if (_retryConflict is { } retry &&
            snapshot.SessionId == retry.SessionId && snapshot.ActivationId == retry.ActivationId &&
            snapshot.Generation > retry.Generation)
            ClearConnectionAction();
        // A written Start can succeed even when its reply is lost. Polling
        // must confirm the new activation and the requested target.
        else if (_unansweredStart is { } start &&
            snapshot.SessionId == start.Origin.SessionId && snapshot.ActivationId > (start.Origin.ActivationId ?? 0) &&
            snapshot.ActiveMode == start.Mode && snapshot.ActiveDigest == start.Digest &&
            (start.Mode != "PROFILE_INDEX" || snapshot.ActiveIndex == start.Index))
            ClearConnectionAction();
    }

    internal string Snapshot => _snapshotFailure switch
    {
        SnapshotFailure.ServiceUnavailable => "VPN service is unavailable. See logs for details.",
        SnapshotFailure.ProtocolMismatch => SessionProtocol.RestartMessage,
        _ => "",
    };
    internal bool SnapshotFailed => _snapshotFailure.HasValue;

    internal bool FailSnapshot(SnapshotFailure failure)
    {
        if (_snapshotFailure == failure) return false;
        _snapshotFailure = failure;
        return true;
    }

    internal bool RecoverSnapshot()
    {
        var recovering = SnapshotFailed;
        _snapshotFailure = null;
        return recovering;
    }
}
