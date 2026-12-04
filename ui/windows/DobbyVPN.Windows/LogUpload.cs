using System;
using System.IO;
using System.Net;
using System.Net.Http;
using System.Net.Http.Headers;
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
}
