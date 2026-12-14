using System;
using System.Text;
using System.Text.RegularExpressions;
using System.Text.Json;
using System.Text.Json.Nodes;
using System.Collections.Generic;

namespace DobbyVPN.Windows;

// Keep the text rules and their order aligned with Android DiagnosticRedaction
// and core/diagnostics/redact.go. Address validation is syntactic, never a DNS lookup.
internal static class DiagnosticRedaction
{
    private const string Redacted = "[redacted]";
    private const RegexOptions Options = RegexOptions.Compiled | RegexOptions.CultureInvariant | RegexOptions.ECMAScript;
    private static readonly Regex Url = new(@"[A-Za-z][A-Za-z0-9+.\-]*://(?:\\[^\r\n]|[^\s""\\])+", Options);
    private static readonly Regex BracketIpv6 = new(@"\[[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*(?:%[A-Za-z0-9_.\-]+)?\]", Options);
    private static readonly Regex Ipv6Token = new(@"[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*(?:%[A-Za-z0-9_.\-]+)?", Options);
    private static readonly Regex MacAddress = new(@"\b[0-9A-Fa-f]{2}(?::[0-9A-Fa-f]{2}){5}\b", Options);
    private static readonly Regex DottedIpv4 = new(@"\b\d{1,3}(?:\.\d{1,3}){3}\b", Options);
    private static readonly Regex DottedName = new(@"[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+", Options);
    private static readonly Regex TypeConvention = new(@"^(?:[A-Z][A-Za-z]*)?(?:Error|Exception)$", Options);
    private static readonly Regex LettersOnly = new(@"^(?:[A-Za-z]{2,}|[Xx][Nn]--[A-Za-z0-9-]+)$", Options);
    private static readonly Encoding StrictUtf8 = new UTF8Encoding(false, true);

    internal static ReadOnlyMemory<byte> RedactRecord(ReadOnlyMemory<byte> record)
    {
        string text;
        Encoding encoding = StrictUtf8;
        try { text = encoding.GetString(record.Span); }
        catch (DecoderFallbackException)
        {
            encoding = Encoding.Latin1;
            text = encoding.GetString(record.Span);
        }
        if (encoding == StrictUtf8)
        {
            try
            {
                var root = JsonNode.Parse(record.Span);
                var changed = false;
                root = RedactNode(root, true, ref changed);
                return changed ? Encoding.UTF8.GetBytes(root!.ToJsonString()) : record;
            }
            catch (JsonException) { }
        }
        var redacted = Redact(text);
        return redacted == text ? record : encoding.GetBytes(redacted);
    }

    private static JsonNode? RedactNode(JsonNode? node, bool root, ref bool changed)
    {
        if (node is JsonValue value && value.TryGetValue<string>(out var text))
        {
            var redacted = Redact(text);
            if (redacted == text) return node;
            changed = true;
            return JsonValue.Create(redacted);
        }
        if (node is JsonObject obj)
        {
            List<(string Key, JsonNode? Value)>? replacements = null;
            foreach (var property in obj)
            {
                // Producer build versions can look like IPv4 addresses.
                if (root && property.Key is "schema" or "event" or "category" or "build") continue;
                var replacement = RedactNode(property.Value, false, ref changed);
                if (!ReferenceEquals(replacement, property.Value))
                    (replacements ??= new()).Add((property.Key, replacement));
            }
            if (replacements is not null)
                foreach (var replacement in replacements) obj[replacement.Key] = replacement.Value;
        }
        else if (node is JsonArray array)
        {
            for (var index = 0; index < array.Count; index++)
            {
                var replacement = RedactNode(array[index], false, ref changed);
                if (!ReferenceEquals(replacement, array[index])) array[index] = replacement;
            }
        }
        return node;
    }

    internal static string Redact(string text)
    {
        var result = Url.Replace(text, Redacted);
        result = BracketIpv6.Replace(result, Redacted);
        result = ReplaceAddressTokens(result);
        result = MacAddress.Replace(result, Redacted);
        result = DottedIpv4.Replace(result, Redacted);
        return DottedName.Replace(result, static match =>
        {
            var token = match.ValueSpan;
            var label = token[(token.LastIndexOf('.') + 1)..];
            return LettersOnly.IsMatch(label) && !TypeConvention.IsMatch(label) ? Redacted : match.Value;
        });
    }

    private static string ReplaceAddressTokens(string text)
    {
        StringBuilder? output = null;
        var last = 0;
        foreach (Match match in Ipv6Token.Matches(text))
        {
            var start = match.Index;
            var end = start + match.Length;
            if (start > 0 && IsAddressByte(text[start - 1]) || end < text.Length && IsAddressByte(text[end])) continue;
            var token = match.ValueSpan;
            var address = token.TrimEnd('.');
            if (!IsIpv6Address(address)) continue;
            output ??= new StringBuilder(text.Length);
            output.Append(text, last, start - last).Append(Redacted).Append(token[address.Length..]);
            last = end;
        }
        return output is null ? text : output.Append(text, last, text.Length - last).ToString();
    }

    private static bool IsAddressByte(char value) =>
        IsAsciiLetterOrDigit(value) || value is ':' or '.' or '_' or '-';

    private static bool IsAsciiLetterOrDigit(char value) =>
        value is >= '0' and <= '9' or >= 'a' and <= 'z' or >= 'A' and <= 'Z';

    private static bool IsIpv6Address(ReadOnlySpan<char> token)
    {
        var zone = token.IndexOf('%');
        var address = zone < 0 ? token : token[..zone];
        if (zone >= 0 && !IsZone(token[(zone + 1)..])) return false;
        if (!address.Contains(':')) return false;
        var compression = address.IndexOf("::".AsSpan());
        var compressed = compression >= 0;
        if (compressed && address[(compression + 2)..].Contains("::".AsSpan(), StringComparison.Ordinal)) return false;
        var total = 0;
        var empties = 0;
        var start = 0;
        for (var index = 0; index <= address.Length; index++)
        {
            if (index < address.Length && address[index] != ':') continue;
            var group = address[start..index];
            start = index + 1;
            if (group.IsEmpty)
            {
                empties++;
                continue;
            }
            if (group.Contains('.'))
            {
                if (index != address.Length || !IsIpv4Tail(group)) return false;
                total += 2;
            }
            else
            {
                if (group.Length > 4) return false;
                foreach (var value in group)
                    if (value is not (>= '0' and <= '9' or >= 'a' and <= 'f' or >= 'A' and <= 'F')) return false;
                total++;
            }
        }
        if (!compressed) return total == 8 && empties == 0;
        var expectedEmpties = address.StartsWith("::".AsSpan()) || address.EndsWith("::".AsSpan()) ? 2 : 1;
        return empties == expectedEmpties && total < 8;
    }

    private static bool IsZone(ReadOnlySpan<char> zone)
    {
        if (zone.IsEmpty) return false;
        foreach (var value in zone)
            if (!IsAsciiLetterOrDigit(value) && value is not ('_' or '-' or '.')) return false;
        return true;
    }

    private static bool IsIpv4Tail(ReadOnlySpan<char> group)
    {
        var octets = 0;
        var start = 0;
        for (var index = 0; index <= group.Length; index++)
        {
            if (index < group.Length && group[index] != '.') continue;
            var octet = group[start..index];
            start = index + 1;
            if (octet.IsEmpty || octet.Length > 3 || octet.Length > 1 && octet[0] == '0') return false;
            var number = 0;
            foreach (var value in octet)
            {
                if (value is not (>= '0' and <= '9')) return false;
                number = number * 10 + value - '0';
            }
            if (number > 255) return false;
            octets++;
        }
        return octets == 4;
    }
}
