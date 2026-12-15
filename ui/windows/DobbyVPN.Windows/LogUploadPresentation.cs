namespace DobbyVPN.Windows;

internal readonly record struct LogUploadPresentation(bool Available, bool Uploading)
{
    internal bool Visible => Available || Uploading;
    internal bool CanStart => Available && !Uploading;
    internal int SendColumnSpan => Visible ? 1 : 2;
    internal string Title => Uploading ? "Uploading…" : "Upload";
    internal string AccessibleName => Uploading ? "Uploading logs" : "Upload logs";

    // The backend has no separate reason field. Another CONFLICT keeps its own guidance.
    internal static string RefusalMessage(string code, string message) => (code, message) switch
    {
        ("NOT_CONFIGURED", "The VPN service hasn't loaded the configuration yet, so logs weren't uploaded. Try again later, or export logs to share them.") =>
            "The VPN service hasn't loaded the configuration yet, so logs weren't uploaded. Try again later, or use Send over… to share them.",
        ("CONFLICT", "Log upload isn't available for this configuration. Export logs to share them.") =>
            "Log upload isn't available for this configuration. Use Send over… to share them.",
        _ => message,
    };
}
