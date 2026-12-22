namespace DobbyVPN.Windows;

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

    private sealed record RetryConflict(string SessionId, ulong ActivationId, long Generation);

    internal string Operation { get; set; } = "";
    internal string ConnectionAction { get; private set; } = "";

    internal void FailConnectionAction(string message, Snapshot? retryOrigin = null)
    {
        ConnectionAction = message;
        _retryConflict = retryOrigin is { ActivationId: ulong activation } && activation > 0
            ? new RetryConflict(retryOrigin.SessionId, activation, retryOrigin.Generation)
            : null;
    }

    internal void ClearConnectionAction()
    {
        ConnectionAction = "";
        _retryConflict = null;
    }

    internal void ObserveConnection(Snapshot? snapshot)
    {
        // A background retry can beat the manual Retry's sequence fence.
        // Clear only that conflict after the same activation actually connects.
        if (_retryConflict is { } retry &&
            snapshot is { State: "CONNECTED", Recovering: false, PendingTarget: null } &&
            snapshot.SessionId == retry.SessionId && snapshot.ActivationId == retry.ActivationId &&
            snapshot.Generation > retry.Generation)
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
