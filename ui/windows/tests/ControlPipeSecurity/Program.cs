using System.IO.Pipes;
using System.Text;
using System.Text.Json;
using DobbyVPN.Windows;

// Framework-free regression executable: links the production client and
// verifier without the Windows UI runtime or an installed backend service.
Check((DesktopControlServer.ClientAccess & PipeAccessRights.CreateNewInstance) == 0, "client can create server instances");
Check((DesktopControlServer.ClientAccess & PipeAccessRights.ReadWrite) == PipeAccessRights.ReadWrite, "client cannot exchange data");

foreach (var failure in new[] { "none", "pipe-query", "pipe-zero", "service-query", "service-zero", "mismatch",
    "process-query", "token-query", "ordinary-token", "exited-process", "service-recheck", "restart", "stop", "pipe-recheck", "pipe-changed" })
{
    int pipes = 0, services = 0, opened = 0, released = 0;
    uint PipePID()
    {
        pipes++;
        if (pipes > 1) Check(opened == 1 && released == 0, "process handle was not pinned across pipe recheck");
        if (failure == "pipe-query" || (failure == "pipe-recheck" && pipes == 2)) throw new IOException("query failed");
        if (failure == "pipe-zero") return 0;
        return failure == "pipe-changed" && pipes == 2 ? 42u : 41u;
    }
    uint ServicePID()
    {
        services++;
        if (services > 1) Check(opened == 1 && released == 0, "process handle was not pinned across service recheck");
        if (failure == "service-query" || (failure == "service-recheck" && services == 2)) throw new IOException("query failed");
        if (failure == "service-zero" || (failure == "stop" && services == 2)) return 0;
        return failure == "mismatch" || (failure == "restart" && services == 2) ? 42u : 41u;
    }
    IDisposable OpenProcess(uint pid)
    {
        Check(pid == 41, "opened an unexpected process");
        if (failure is "process-query" or "token-query" or "ordinary-token" or "exited-process") throw new IOException(failure);
        opened++;
        return new Cleanup(() => released++);
    }
    bool rejected = false;
    try { DesktopControlServer.VerifyIdentity(PipePID, ServicePID, OpenProcess); }
    catch (IOException) { rejected = true; }
    Check(rejected == (failure != "none"), $"unexpected authentication outcome: {failure}");
    Check(released == opened, $"leaked process handle: {failure}");
    if (failure == "none") Check(pipes == 2 && services == 2, "identity rechecks were skipped");
}

if (OperatingSystem.IsWindows())
{
    // Call the actual JSON client against a fixture using an injected name.
    // The test process cannot be the SCM backend process, even on a host where
    // the real service is installed. No service state is changed.
    foreach (var method in new[] { "Configure", "Snapshot" })
    {
        using var timeout = new CancellationTokenSource(TimeSpan.FromSeconds(10));
        var pipeName = $"DobbyVPN.Control.Test.{Environment.ProcessId}.{method}";
        await using var server = new NamedPipeServerStream(pipeName, PipeDirection.InOut, 1,
            PipeTransmissionMode.Byte, PipeOptions.Asynchronous);
        var observation = Task.Run(async () =>
        {
            await server.WaitForConnectionAsync(timeout.Token);
            // Offer a plausible snapshot before observing the request. Even
            // plausible server data cannot substitute for server identity.
            try { await server.WriteAsync(Encoding.UTF8.GetBytes("{\"ok\":true,\"result\":{\"state\":\"CONNECTED\"}}\n"), timeout.Token); }
            catch (IOException) { /* The authenticated dialer may have already closed. */ }
            var bytes = new byte[1];
            try { return await server.ReadAsync(bytes, timeout.Token); }
            catch (IOException) { return 0; }
        });
        var client = new DesktopControlClient(new NativeDiagnostics(), pipeName);
        bool rejected = false;
        try { await client.CallAsync<JsonElement>(method, new { url = "secret-configuration" }, timeout.Token); }
        catch (IOException) { rejected = true; }
        Check(rejected, "client accepted a fixture server");
        Check(await observation == 0, "client sent request bytes to an unauthenticated server");
    }
}
Console.WriteLine("Control pipe security checks passed.");

static void Check(bool condition, string message)
{
    if (!condition) throw new InvalidOperationException(message);
}

sealed class Cleanup(Action release) : IDisposable
{
    public void Dispose() => release();
}

namespace DobbyVPN.Windows
{
    // Diagnostics are intentionally inert; the actual request encoder,
    // transport, authentication and JSON response path are linked above.
    internal sealed class NativeDiagnostics
    {
        internal void RecordInfo(string name, string message, object fields) { }
        internal void RecordError(string name, string message, object fields) { }
    }
}
