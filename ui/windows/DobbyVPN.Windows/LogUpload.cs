using System;
using System.IO;
using System.Net;
using System.Net.Http;
using System.Net.Http.Headers;
using System.Text.Json;
using System.Text.Json.Serialization;
using System.Threading;
using System.Threading.Tasks;

namespace DobbyVPN.Windows;

// The backend supplies the destination, authorization and transfer duration
// from the accepted configuration. Never follow a redirect with those credentials.
internal static class LogUpload
{
    internal static async Task PutAsync(string path, string destination, string authorization, long timeoutSeconds,
        CancellationToken cancellationToken, HttpMessageHandler? handler = null)
    {
        if (timeoutSeconds <= 0)
            throw new InvalidDataException("The upload preparation returned an invalid transfer duration.");
        using var timeout = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
        timeout.CancelAfter(TimeSpan.FromSeconds(timeoutSeconds));
        using var client = handler is null
            ? new HttpClient(new HttpClientHandler { AllowAutoRedirect = false })
            : new HttpClient(handler, false);
        client.Timeout = Timeout.InfiniteTimeSpan;
        await using var input = new FileStream(path, FileMode.Open, FileAccess.Read, FileShare.Read, 65536, true);
        using var request = new HttpRequestMessage(HttpMethod.Put, destination);
        request.Headers.TryAddWithoutValidation("If-None-Match", "*");
        if (!string.IsNullOrEmpty(authorization)) request.Headers.TryAddWithoutValidation("Authorization", authorization);
        request.Content = new StreamContent(input);
        request.Content.Headers.ContentType = new MediaTypeHeaderValue("application/gzip");
        request.Content.Headers.ContentLength = input.Length;
        using var response = await client.SendAsync(request, HttpCompletionOption.ResponseHeadersRead, timeout.Token);
        if (response.StatusCode != HttpStatusCode.Created)
            throw new HttpRequestException($"Diagnostic upload failed with HTTP {(int)response.StatusCode}.");
    }

    internal readonly record struct Receipt(string Reference, string? Warning);

    // Keep the file and JSON compatible with dobby-cli's latest upload display.
    private sealed record LastLogUpload(
        [property: JsonPropertyName("reference"), JsonRequired] string Reference,
        [property: JsonPropertyName("provider"), JsonRequired] string Provider,
        [property: JsonPropertyName("time"), JsonRequired] DateTimeOffset Time);

    internal static async Task<Receipt> SaveReceiptAsync(string metadata, string reference, string provider,
        DateTimeOffset time, Action<Exception> recordFailure, Action<Exception> recordCleanupFailure)
    {
        try
        {
            Directory.CreateDirectory(Path.GetDirectoryName(metadata)!);
            // A unique name per write keeps concurrent uploads independent.
            var staging = metadata + "." + Guid.NewGuid().ToString("N") + ".tmp";
            try
            {
                var latest = new LastLogUpload(reference, provider, time);
                await File.WriteAllTextAsync(staging, JsonSerializer.Serialize(latest));
                File.Move(staging, metadata, true);
            }
            finally
            {
                try { File.Delete(staging); }
                catch (Exception error) { recordCleanupFailure(error); }
            }
            return new Receipt(reference, null);
        }
        catch (Exception error)
        {
            recordFailure(error);
            return new Receipt(reference, "Logs were uploaded, but the latest upload number couldn't be saved.");
        }
    }
}
