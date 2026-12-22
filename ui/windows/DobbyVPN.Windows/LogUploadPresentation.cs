namespace DobbyVPN.Windows;

internal readonly record struct LogUploadPresentation(bool Available, bool Uploading)
{
    internal bool Visible => Available || Uploading;
    internal bool CanStart => Available && !Uploading;
    internal int SendColumnSpan => Visible ? 1 : 2;
    internal string Title => Uploading ? "Uploading…" : "Send to the provider";
    internal string AccessibleName => Uploading ? "Uploading logs" : "Send logs to the provider";

    // The backend has no separate reason field. Another CONFLICT keeps its own guidance.
    internal static string RefusalMessage(string code, string message) => (code, message) switch
    {
        ("NOT_CONFIGURED", "The VPN service hasn't loaded the configuration yet, so logs weren't uploaded. Try again later, or export logs to share them.") =>
            "The VPN service hasn't loaded the configuration yet, so logs weren't uploaded. Try again later, or use Share to export them.",
        ("CONFLICT", "Log upload isn't available for this configuration. Export logs to share them.") =>
            "Log upload isn't available for this configuration. Use Share to export them.",
        _ => message,
    };
}
