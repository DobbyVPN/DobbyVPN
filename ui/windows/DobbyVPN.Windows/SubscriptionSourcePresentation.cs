using System;

namespace DobbyVPN.Windows;

internal static class SubscriptionSourcePresentation
{
    internal static string Mask(string source)
    {
        if (string.IsNullOrWhiteSpace(source)) return "";
        foreach (var character in source)
            if (char.IsControl(character)) return "…";
        if (!Uri.TryCreate(source, UriKind.Absolute, out var uri) ||
            uri.Scheme != Uri.UriSchemeHttps || uri.Host.Length == 0) return "…";
        var host = uri.Host;
        if (uri.HostNameType == UriHostNameType.IPv6 && !host.StartsWith("[", StringComparison.Ordinal))
            host = "[" + host + "]";
        return host + (uri.IsDefaultPort ? "" : ":" + uri.Port) + "/…";
    }
}
