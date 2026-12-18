using System;
using System.Collections.Generic;
using System.Linq;

namespace DobbyVPN.Windows;

internal enum LogHighlight
{
    Neutral,
    Connected,
    Warning,
    Error,
}

// Presentation-only classification of already parsed records. No message
// substring or UI state participates in deciding the highlight.
internal static class LogRowPresentation
{
    private static readonly HashSet<string> RecognizedStates = new(StringComparer.Ordinal)
    {
        "IDLE", "CONFIGURED", "PROBING", "PREPARING", "CONNECTED", "STOPPING", "FAILED",
    };

    internal static LogHighlight Classify(string level, string? eventName, string? category,
        string message, string? state, bool? recovering, string? failureCode)
    {
        var normalizedLevel = level.ToUpperInvariant();
        if (normalizedLevel is "RAW" or "DEBUG" or "TRACE" || eventName == "stderr.capture") return LogHighlight.Neutral;
        var sessionTransition = eventName == "log.message" && category == "SESSION" &&
            message == "[SESSION] session state changed";
        if (sessionTransition)
        {
            if (state == "FAILED") return LogHighlight.Error;
            if (recovering == true && state is not null && RecognizedStates.Contains(state)) return LogHighlight.Warning;
        }
        if (normalizedLevel is "ERROR" or "FATAL" or "PANIC") return LogHighlight.Error;
        if (normalizedLevel is "WARN" or "WARNING") return LogHighlight.Warning;
        if (normalizedLevel == "INFO" && eventName == "log.message" && category == "SESSION" &&
            message is "[SESSION] automatic retry scheduled" or "[SESSION] automatic retry started")
            return LogHighlight.Warning;
        if (normalizedLevel == "INFO" && sessionTransition && state == "CONNECTED" &&
            recovering == false && string.IsNullOrEmpty(failureCode))
            return LogHighlight.Connected;
        return LogHighlight.Neutral;
    }

    internal static LogHighlight ForLevel(string level) => level.ToUpperInvariant() switch
    {
        "ERROR" or "FATAL" or "PANIC" => LogHighlight.Error,
        "WARN" or "WARNING" => LogHighlight.Warning,
        _ => LogHighlight.Neutral,
    };
}

// UI-independent state shared by the log viewport and its presentation tests.
internal sealed class LogPresentationState
{
    private List<NativeDiagnostics.Entry> _latestEntries = [];
    private IReadOnlyList<NativeDiagnostics.Entry>? _frozenEntries;
    // This set mirrors the current bounded diagnostics preview; it is not a
    // history of every backend record the app has ever read.
    private HashSet<string> _latestBackendEntryIds = new(StringComparer.Ordinal);
    private bool _hasSeededBackendEntryIds;
    private (long Generation, double Height)? _settledTailAlignment;
    private (double Offset, double FurthestOffset, double Range)? _scrollGesture;
    private bool _gestureReachedTail;

    internal readonly record struct BackendEntryAcknowledgement(string EntryId, bool FollowsTail);

    public IReadOnlyList<NativeDiagnostics.Entry> LatestEntries => _latestEntries;
    public IReadOnlyList<NativeDiagnostics.Entry> VisibleEntries => _frozenEntries ?? _latestEntries;
    public bool FollowsTail => _frozenEntries is null;

    public IReadOnlyList<BackendEntryAcknowledgement> ReplaceEntries(IEnumerable<NativeDiagnostics.Entry> entries)
    {
        var latestEntries = entries.ToList();
        var latestBackendEntryIds = latestEntries
            .Where(IsBackendEntry)
            .Select(entry => entry.Id)
            .ToHashSet(StringComparer.Ordinal);
        var acknowledgements = _hasSeededBackendEntryIds
            ? latestEntries
                .Where(entry => IsBackendEntry(entry) && !_latestBackendEntryIds.Contains(entry.Id))
                .Select(entry => new BackendEntryAcknowledgement(entry.Id, FollowsTail))
                .ToArray()
            : Array.Empty<BackendEntryAcknowledgement>();

        _latestEntries = latestEntries;
        _latestBackendEntryIds = latestBackendEntryIds;
        _hasSeededBackendEntryIds = true;
        return acknowledgements;
    }

    public void Freeze()
    {
        _frozenEntries ??= _latestEntries;
        _settledTailAlignment = null;
        _gestureReachedTail = false;
    }

    public bool TryRequestSettledTailAlignment(bool isIntermediate, double verticalOffset,
        double scrollableHeight, long renderGeneration)
    {
        if (isIntermediate || !FollowsTail || verticalOffset == scrollableHeight) return false;
        if (_settledTailAlignment is { } previous && previous.Generation == renderGeneration &&
            previous.Height == scrollableHeight) return false;
        // One correction per layout target prevents an unrepresentable offset
        // from repeatedly scheduling another callback. A new reading gesture,
        // render, or viewport height permits a new correction.
        _settledTailAlignment = (renderGeneration, scrollableHeight);
        return true;
    }

    public void FollowTail() => _frozenEntries = null;

    // A small drag away from the last line is reading. Only allow for rounding
    // of the final scroll offset when deciding whether to show held entries.
    internal static bool AtTail(double offset, double range) => range - offset <= 0.5;

    internal void ObserveUserScroll(double offset, double range, double delta) =>
        ObserveUserScroll(AtTail(offset, range), delta < 0);

    public void ObserveUserScroll(bool isAtBottom, bool movedTowardEarlierEntries)
    {
        // A resume renders the held rows and grows ScrollableHeight while the
        // vertical offset stays put, so "not at the bottom" alone is not an
        // upward reading movement. Only a real move toward older entries may
        // stop following.
        if (isAtBottom) FollowTail();
        else if (movedTowardEarlierEntries) Freeze();
    }

    public void BeginScrollGesture(double offset, double range)
    {
        _scrollGesture = (offset, offset, range);
        _gestureReachedTail = false;
    }

    public void ObserveScrollGesture(double offset, double range, bool layoutChanged = false)
    {
        if (_scrollGesture is not { } previous) return;
        var atTail = AtTail(offset, range);
        if (!atTail) _gestureReachedTail = false;

        // A render can move or clamp the viewport. Start measuring movement
        // from the new layout without treating that change as user input.
        if (layoutChanged || range != previous.Range)
        {
            _scrollGesture = (offset, offset, range);
            return;
        }

        _scrollGesture = (offset, Math.Max(offset, previous.FurthestOffset), range);
        if (atTail)
        {
            if (offset > previous.Offset) _gestureReachedTail = true;
        }
        else if (offset < previous.Offset && previous.FurthestOffset - offset > 0.5)
            ObserveUserScroll(offset, range, offset - previous.Offset);
    }

    public void CompleteScrollGesture()
    {
        if (_gestureReachedTail) FollowTail();
        CancelScrollGesture();
    }

    public void CancelScrollGesture()
    {
        _scrollGesture = null;
        _gestureReachedTail = false;
    }

    public void ObserveDirectedDownScroll(bool isAtBottom)
    {
        // Resuming can append rows before the downward animation finishes.
        // Its later positions must not freeze following against the larger layout.
        if (!FollowsTail && isAtBottom) FollowTail();
    }

    public void ClearAfterBoundary()
    {
        _settledTailAlignment = null;
        _gestureReachedTail = false;
        _latestEntries = [];
        _latestBackendEntryIds.Clear();
        FollowTail();
    }

    private static bool IsBackendEntry(NativeDiagnostics.Entry entry) =>
        entry.Source == "Backend" || entry.Source == "Backend stderr" ||
        entry.Source.StartsWith("Backend · ", StringComparison.Ordinal) ||
        entry.Source.StartsWith("Backend stderr · ", StringComparison.Ordinal);
}
