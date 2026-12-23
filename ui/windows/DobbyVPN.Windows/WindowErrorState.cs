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
    private StartTarget? _submittedStart;
    private Snapshot? _startOutcome;
    private bool _startReplyLost;

    private sealed record RetryConflict(string SessionId, ulong ActivationId, long Generation);
    internal readonly record struct StartTarget(Snapshot Origin, string Mode, int Index, string Digest);

    internal string Operation { get; set; } = "";
    internal string ConnectionAction { get; private set; } = "";

    internal void FailConnectionAction(string message, Snapshot? retryOrigin = null)
    {
        ConnectionAction = message;
        FinishStart();
        _retryConflict = retryOrigin is { ActivationId: ulong activation } && activation > 0
            ? new RetryConflict(retryOrigin.SessionId, activation, retryOrigin.Generation)
            : null;
    }

    internal void BeginStart(StartTarget target)
    {
        FinishStart();
        _submittedStart = target;
    }

    internal void FinishStart()
    {
        _submittedStart = null;
        _startOutcome = null;
        _startReplyLost = false;
    }

    internal Snapshot? FailStartAction(Exception error, StartTarget target, bool retry, string? observedSession, Snapshot? snapshot)
    {
        if (observedSession is not null && observedSession != target.Origin.SessionId) return null;
        if (error is OperationCanceledException)
        {
            FinishStart();
            return null;
        }
        if (error is StartResponseLostException)
        {
            if (_submittedStart != target) return null;
            ConnectionAction = error.Message;
            _startReplyLost = true;
        }
        else
            FailConnectionAction(error.Message,
                retry && error is BackendCommandException { Code: "CONFLICT" } ? target.Origin : null);
        return ObserveConnection(snapshot);
    }

    internal void ClearConnectionAction()
    {
        ConnectionAction = "";
        _retryConflict = null;
        FinishStart();
    }

    internal Snapshot? ObserveConnection(Snapshot? snapshot)
    {
        if (snapshot is null) return null;
        var connected = snapshot is { State: "CONNECTED", Recovering: false, PendingTarget: null };
        // A background retry can beat the manual Retry's sequence fence.
        // Clear only that conflict after the same activation actually connects.
        if (connected && _retryConflict is { } retry &&
            snapshot.SessionId == retry.SessionId && snapshot.ActivationId == retry.ActivationId &&
            snapshot.Generation > retry.Generation)
            ClearConnectionAction();
        if (_submittedStart is not { } start) return null;
        var previous = start.Origin.ActivationId ?? 0;
        if (snapshot.SessionId != start.Origin.SessionId ||
            snapshot.ActivationId is { } newer && newer > previous && newer - previous != 1)
        {
            if (_startReplyLost && snapshot.SessionId == start.Origin.SessionId)
                ConnectionAction = "";
            FinishStart();
            return null;
        }
        // An accepted Start advances the activation once. A pending switch
        // still reports the old active target until the new one takes over.
        if (snapshot.ActivationId is not { } activation || activation <= previous ||
            snapshot.Sequence <= start.Origin.Sequence || snapshot.PendingTarget is not null ||
            snapshot.Recovering || snapshot.ServiceRestorePending) return null;
        if (snapshot.ActiveMode != start.Mode || snapshot.ActiveDigest != start.Digest ||
            start.Mode == "PROFILE_INDEX" && snapshot.ActiveIndex != start.Index || snapshot.FailureAcknowledged ||
            snapshot.State is "STOPPING" or "IDLE" or "CONFIGURED")
        {
            FinishStart();
            return null;
        }

        if (connected) _startOutcome = snapshot;
        else if (start.Mode == "AUTO_SELECT" && snapshot.State == "FAILED" && snapshot.LastFailure?.Code == "PROBE_FAILED")
            _startOutcome ??= snapshot;
        if (!_startReplyLost || _startOutcome is not { } outcome) return null;
        ClearConnectionAction();
        return outcome.State == "FAILED" ? outcome : null;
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
