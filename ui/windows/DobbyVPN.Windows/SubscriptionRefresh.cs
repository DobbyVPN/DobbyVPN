using System.Text.Json;

namespace DobbyVPN.Windows;

// A manual action belongs to the exact disconnected inventory shown at click time.
// Only the service knows the route and owns persistence. Never retry a rejected refresh as Configure.
internal static class SubscriptionRefresh
{
    internal sealed record Confirmation(Snapshot Owner, long? Sequence, string Source, string? Digest)
    {
        internal bool Verified => Digest is not null;
        internal bool Unchanged => Owner.Configured && Owner.Digest == Digest;
        internal bool HasOwner(Snapshot snapshot) =>
            Verified ? Owner.SessionId == snapshot.SessionId : SameOwner(Owner, snapshot);

        internal bool HasReached(Snapshot snapshot) => Sequence is { } sequence
            ? snapshot.Sequence >= sequence
            : snapshot.Sequence > Owner.Sequence &&
                (snapshot.SourceUrl != Owner.SourceUrl || (!Owner.Configured && snapshot.Configured));

        internal bool Matches(Snapshot snapshot) =>
            snapshot.Configured && snapshot.SourceUrl == Source && snapshot.Digest.Length > 0 &&
            (!Verified || snapshot.Digest == Digest);
    }

    internal sealed record Outcome(Snapshot? Observed, string Message, bool Success,
        Confirmation? Confirmation = null, bool ConfirmedReplacementRejection = false);

    internal static bool Disconnected(Snapshot? s) => s is
    {
        VpnActive: false, CleanupComplete: true, Recovering: false, ServiceRestorePending: false,
        PendingTarget: null, State: "CONFIGURED" or "IDLE" or "FAILED", PrimaryAction: "START"
    };

    internal static bool SameOwner(Snapshot before, Snapshot? now) =>
        now is not null && Disconnected(now) && before.SessionId == now.SessionId &&
        before.Generation == now.Generation && before.NetworkGeneration == now.NetworkGeneration;

    private static bool SameInventory(Snapshot before, Snapshot now) =>
        before.Sequence == now.Sequence && before.Configured == now.Configured &&
        before.Digest == now.Digest && before.SourceUrl == now.SourceUrl;

    internal static async Task<Outcome?> RunAsync(
        Snapshot before, string source,
        Func<CancellationToken, Task<Snapshot>> snapshot,
        Func<string, object, CancellationToken, Task<JsonElement>> command,
        CancellationToken token)
    {
        if (!Disconnected(before) || !Uri.TryCreate(source, UriKind.Absolute, out var url) ||
            url.Scheme != "https" || url.Host.Length == 0) return null;
        var refresh = before.Configured && before.SourceUrl == source;
        if (refresh && (before.SourceKind != "URL" || before.Digest.Length == 0)) return null;

        string? digest = null;
        long sequence = 0;
        string? failure = null;
        var submitted = false;
        try
        {
            token.ThrowIfCancellationRequested();
            var current = await snapshot(token);
            token.ThrowIfCancellationRequested();
            if (!SameOwner(before, current) || !SameInventory(before, current)) return null;

            submitted = true;
            var result = refresh
                ? await command("RefreshSubscription", new
                    { session_id = current.SessionId, expected_sequence = current.Sequence, digest = current.Digest }, token)
                : await command("Configure", new
                    { session_id = current.SessionId, expected_sequence = current.Sequence, source, manual_refresh = true }, token);
            sequence = result.GetProperty("sequence").GetInt64();
            digest = result.GetProperty("digest").GetString();
        }
        catch (BackendCommandException error) when (submitted)
        {
            failure = Explain(error.Code, error.UserMessage);
        }
        catch (Exception) when (!token.IsCancellationRequested)
        {
            // A missing reply does not tell us whether the service committed.
        }

        token.ThrowIfCancellationRequested();
        Snapshot after;
        try { after = await snapshot(token); }
        catch (Exception) when (!token.IsCancellationRequested)
        {
            Confirmation? confirmation = null;
            if (digest is { Length: > 0 } && sequence >= before.Sequence)
                confirmation = new(before, sequence, source, digest);
            else if (submitted && failure is null && !refresh)
                confirmation = new(before, null, source, null);
            return new(null, "Could not check the subscription. Try again.", false, confirmation);
        }
        token.ThrowIfCancellationRequested();
        if (!SameOwner(before, after) || after.Sequence < before.Sequence) return null;

        if (digest is { Length: > 0 } && sequence == after.Sequence && after.Configured &&
            after.Digest == digest && after.SourceUrl == source)
            return new(after, digest == before.Digest ? "Subscription is up to date" : "Subscription updated", true);

        if (!SameInventory(before, after))
        {
            // A new inventory is authoritative, but without an acknowledgement we
            // cannot attribute it to this click or report success for a competing write.
            if (failure is not null || digest is not null || after.SourceUrl != source) return null;
            return new(after, "Could not confirm the update. Check the current profiles.", false);
        }
        var reason = failure ?? "Could not confirm the subscription update. Try again.";
        return new(after, before.Configured ? reason + " Saved profiles are still available." : reason, false,
            ConfirmedReplacementRejection: failure is not null && !refresh && before.Configured);
    }

    private static string Explain(string code, string message) => code switch
    {
        "CONFLICT" => "The subscription or connection changed. Try again.",
        "MALFORMED_CONFIG" => "Invalid subscription.",
        "PLATFORM_FAILED" => "Could not save the subscription.",
        "NO_NETWORK" => "Could not reach the server. Check your internet connection.",
        "CANCELED" => "The server took too long to respond. Try again.",
        _ when message.Contains("size limit", StringComparison.OrdinalIgnoreCase) => "The subscription is too large.",
        _ when message.Contains("non-success", StringComparison.OrdinalIgnoreCase) => "The server rejected the request.",
        _ when message.Contains("fetch", StringComparison.OrdinalIgnoreCase) ||
               message.Contains("network", StringComparison.OrdinalIgnoreCase) =>
            "Could not reach the server. Check your internet connection.",
        "INVALID_ARGUMENT" => "The server returned an invalid response.",
        _ => "Could not load the subscription. Try again."
    };
}
