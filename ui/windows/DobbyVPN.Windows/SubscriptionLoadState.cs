using System;

namespace DobbyVPN.Windows;

internal enum SubscriptionInputKind
{
    Typed,
    Paste,
    Import,
    Retry,
    Restore,
    Manual,
}

/// <summary>
/// Owns URL edit freshness, the typed-input debounce, and serialized Configure dispatch.
/// The latest editor text is the authoritative intent: a queued request that no longer
/// matches it can neither start nor report its outcome. Time is supplied by the caller so
/// the production decisions can be exercised deterministically.
/// </summary>
internal sealed class SubscriptionLoadState
{
    internal const int DebounceMilliseconds = 400;

    internal sealed record Request(long Revision, string Source, SubscriptionInputKind Kind);

    internal sealed record EditResult(long Revision, bool DuplicateSuppressed, bool DroppedQueued);

    private long _revision;
    private Request? _scheduled;
    private TimeSpan? _scheduledAt;
    private Request? _pending;
    private Request? _inFlight;
    private Request? _latestRequest;
    private string? _latestEditorSource;
    private string? _acceptedSource;
    private (Request Request, SubscriptionRefresh.Confirmation Confirmation, bool NoticeHiddenForRetry)? _manualConfirmation;
    internal sealed record ReconciledConfirmation(bool Verified, string? Message);

    internal long Revision => _revision;
    internal bool SourceDirty { get; private set; }
    internal bool IsLoading => _inFlight is not null;
    internal bool IsRefreshing => _inFlight?.Kind == SubscriptionInputKind.Manual;

    // Claim the same slot used by debounced input before the first await. Replacing
    // the queued edit here prevents a second Configure when its timer expires.
    internal Request? BeginManual(string source, TimeSpan now, bool noticeVisible = false)
    {
        if (IsLoading) return null;
        var saved = _manualConfirmation;
        Edit(source, true, SubscriptionInputKind.Manual, now);
        var request = BeginReady(now);
        if (request is not null && saved is { } pending && pending.Request.Source == source)
            _manualConfirmation = (request, pending.Confirmation, pending.NoticeHiddenForRetry || noticeVisible);
        return request;
    }

    internal string? AcceptedSource => _acceptedSource;

    internal EditResult Edit(string source, bool valid, SubscriptionInputKind kind, TimeSpan now)
    {
        _latestEditorSource = source;

        // A duplicate typed edit for the latest intent (e.g. a spurious TextChanged) must not
        // supersede an in-flight or queued load (#331). It also drops any queued request for a
        // superseded source, so the editor intent that is on screen is the only one that can
        // start. Explicit Retry/Paste/Import/Restore always proceed.
        // An intervening edit cancels a manual attempt. Returning to that URL must
        // schedule a fresh load, never re-adopt its already cancelled completion.
        var reusable = !IsRefreshing || _inFlight!.Revision == _revision;
        var duplicate = valid && kind == SubscriptionInputKind.Typed &&
            (reusable && string.Equals(_inFlight?.Source, source, StringComparison.Ordinal) ||
             string.Equals(_latestRequest?.Source, source, StringComparison.Ordinal));
        if (duplicate)
        {
            var dropped = false;
            if (_scheduled is { } scheduled && !string.Equals(scheduled.Source, source, StringComparison.Ordinal))
            {
                _scheduled = null;
                _scheduledAt = null;
                dropped = true;
            }
            if (_pending is { } pending && !string.Equals(pending.Source, source, StringComparison.Ordinal))
            {
                _pending = null;
                dropped = true;
            }
            if (_scheduled is null && _pending is null &&
                string.Equals(_inFlight?.Source, source, StringComparison.Ordinal))
                _latestRequest = _inFlight;
            if (_inFlight is null && string.Equals(_acceptedSource, source, StringComparison.Ordinal))
                SourceDirty = false;
            return new EditResult(_revision, true, dropped);
        }

        var superseded = _scheduled is not null || _pending is not null;
        _revision++;
        _manualConfirmation = null;
        SourceDirty = true;
        _scheduled = null;
        _scheduledAt = null;
        _pending = null;

        if (!valid)
        {
            // No request represents the intent while the text is invalid, so a later valid edit
            // for the previous source must queue again instead of being taken as a duplicate.
            _latestRequest = null;
            return new EditResult(_revision, false, superseded);
        }

        var request = new Request(_revision, source, kind);
        _latestRequest = request;
        if (kind == SubscriptionInputKind.Typed)
        {
            _scheduled = request;
            _scheduledAt = now + TimeSpan.FromMilliseconds(DebounceMilliseconds);
        }
        else
        {
            _pending = request;
        }
        return new EditResult(_revision, false, superseded);
    }

    // A native TextChanged notification can arrive after a snapshot observes the editor.
    // Restore only the source this window already accepted, never an unreported edit.
    // Let the service restore its active selection before replaying the
    // window's saved editor value. Explicit edits still use the normal path.
    internal bool CanRestore(string source, string? acceptedSource, bool configured, bool serviceRestorePending) =>
        !configured && !serviceRestorePending && !SourceDirty && !IsLoading && source.Length > 0 &&
        string.Equals(source, acceptedSource, StringComparison.Ordinal);

    internal bool IsCurrent(Request request) => ReferenceEquals(request, _latestRequest);

    internal Request? BeginReady(TimeSpan now)
    {
        if (_inFlight is not null) return null;
        PromoteElapsed(now);
        if (_pending is not { } request) return null;
        if (!string.Equals(request.Source, _latestEditorSource, StringComparison.Ordinal))
        {
            _pending = null;
            return null;
        }
        _pending = null;
        _inFlight = request;
        return request;
    }

    internal void RememberManualConfirmation(Request request, SubscriptionRefresh.Confirmation confirmation)
    {
        if (_inFlight == request && IsCurrent(request) &&
            (confirmation.Verified || _manualConfirmation?.Confirmation.Verified != true))
            _manualConfirmation = (request, confirmation, false);
    }

    internal void DismissManualConfirmationNotice()
    {
        if (_manualConfirmation is { } pending)
            _manualConfirmation = (pending.Request, pending.Confirmation, false);
    }

    internal ReconciledConfirmation? ReconcileManualConfirmation(Snapshot snapshot, string source, bool noticeVisible = false)
    {
        if (_manualConfirmation is not { } pending) return null;
        if (!IsCurrent(pending.Request) || pending.Request.Source != source ||
            !pending.Confirmation.HasOwner(snapshot))
        {
            _manualConfirmation = null;
            return null;
        }
        if (!pending.Confirmation.HasReached(snapshot)) return null;
        _manualConfirmation = null;
        if (!pending.Confirmation.Matches(snapshot)) return null;
        _acceptedSource = source;
        SourceDirty = false;
        var verified = pending.Confirmation.Verified;
        var notify = verified && (noticeVisible || pending.NoticeHiddenForRetry) && SubscriptionRefresh.Disconnected(snapshot);
        return new(verified, notify ? (pending.Confirmation.Unchanged ? "Subscription is up to date" : "Subscription updated") : null);
    }

    /// <summary>Marks only the newest successful request accepted by the backend.</summary>
    internal bool MarkAccepted(Request request)
    {
        if (!AcceptEditor(request)) return false;
        _manualConfirmation = null;
        return true;
    }

    private bool AcceptEditor(Request request)
    {
        if (_inFlight != request || !IsCurrent(request)) return false;
        _acceptedSource = request.Source;
        SourceDirty = false;
        return true;
    }

    internal Request? FinishManual(Request request, bool wasAccepted, TimeSpan now)
    {
        // The accepted URL did not become an edit. Its latest receipt still
        // needs to be matched against the next snapshot.
        if (SourceDirty && wasAccepted)
            AcceptEditor(request);
        return Finish(request, now);
    }

    /// <summary>
    /// Ends the serialized load after the production snapshot refresh and starts the newest
    /// request only when its immediate trigger or debounce deadline is ready.
    /// </summary>
    internal Request? Finish(Request request, TimeSpan now)
    {
        if (_inFlight != request)
            throw new InvalidOperationException("Completed subscription load did not match the in-flight request");

        _inFlight = null;
        PromoteElapsed(now);
        if (_pending is not { } next) return null;
        // Only the latest editor intent may start; a queued request for a superseded source is
        // dropped instead of overwriting the accepted state (#331).
        if (!string.Equals(next.Source, _latestEditorSource, StringComparison.Ordinal))
        {
            _pending = null;
            return null;
        }
        _pending = null;
        _inFlight = next;
        return next;
    }

    internal bool CanAct(
        bool isStopTarget,
        bool stopInFlight,
        bool busy,
        bool hasLoadError,
        bool sequenceCurrent,
        bool configured,
        bool canStartOrSwitch)
    {
        if (isStopTarget) return !stopInFlight;
        return !busy && !stopInFlight && !SourceDirty && !IsLoading && !hasLoadError &&
            sequenceCurrent && configured && canStartOrSwitch;
    }

    private void PromoteElapsed(TimeSpan now)
    {
        if (_scheduled is not { } request || _scheduledAt is not { } due || now < due) return;
        _scheduled = null;
        _scheduledAt = null;
        _pending = request;
    }
}
