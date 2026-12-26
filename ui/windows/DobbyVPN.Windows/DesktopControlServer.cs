using System.ComponentModel;
using System.IO;
using System.IO.Pipes;
using System.Runtime.InteropServices;
using System.Security.Principal;
using System.Text;
using Microsoft.Win32.SafeHandles;

namespace DobbyVPN.Windows;

internal interface IDesktopControlServerProcess : IDisposable
{
    string Sid { get; }
    bool IsAlive();
}

internal static class DesktopControlServer
{
    // FILE_GENERIC_READ | FILE_GENERIC_WRITE minus FILE_CREATE_PIPE_INSTANCE.
    // Keep this mask aligned with the Go service DACL and CLI dialer.
    internal const PipeAccessRights ClientAccess = (PipeAccessRights)0x0012019b;
    private const string LocalSystemSid = "S-1-5-18";

    internal static void Verify(SafePipeHandle pipe, string clientExecutablePath)
    {
        using var callerIdentity = WindowsIdentity.GetCurrent();
        var callerSid = callerIdentity.User?.Value
            ?? throw new IOException("Could not determine the desktop control caller identity.");
        var expectedBackend = ExpectedBackend(clientExecutablePath);
        VerifyIdentity(
            callerSid,
            () => PipeOwner(pipe),
            () => PipePid(pipe),
            pid => OpenServerProcess(pid, expectedBackend));
    }

    // Delegate seams keep the identity policy testable without changing the
    // production endpoint.
    internal static void VerifyIdentity(
        string callerSid,
        Func<(string Sid, bool Defaulted)> pipeOwner,
        Func<uint> pipePid,
        Func<uint, IDesktopControlServerProcess> openServerProcess)
    {
        var (owner, defaulted) = pipeOwner();
        if (string.IsNullOrWhiteSpace(owner) || defaulted)
            throw new IOException("Desktop control pipe owner is unavailable.");
        var pid = pipePid();
        if (pid == 0) throw new IOException("Desktop control pipe server PID is unavailable.");
        if (openServerProcess is null)
            throw new IOException("Desktop control server process verifier is unavailable.");
        using var process = openServerProcess(pid)
            ?? throw new IOException("Desktop control server process identity is unavailable.");
        if (string.IsNullOrWhiteSpace(process.Sid))
            throw new IOException("Desktop control server process SID is unavailable.");
        if (!string.Equals(owner, process.Sid, StringComparison.OrdinalIgnoreCase))
            throw new IOException("Desktop control pipe owner does not match the server process.");
        if (!string.Equals(process.Sid, LocalSystemSid, StringComparison.OrdinalIgnoreCase) &&
            !string.Equals(process.Sid, callerSid, StringComparison.OrdinalIgnoreCase))
            throw new IOException("Desktop control server process identity is not authorized.");
        if (!process.IsAlive())
            throw new IOException("Desktop control server process is not active.");
        if (pipePid() != pid)
            throw new IOException("Desktop control pipe server changed during authentication.");
        if (!process.IsAlive())
            throw new IOException("Desktop control server process exited during authentication.");
    }

    private static (string Sid, bool Defaulted) PipeOwner(SafePipeHandle pipe)
    {
        var error = GetSecurityInfo(pipe.DangerousGetHandle(), 1 /* SE_FILE_OBJECT */,
            0x00000001 /* OWNER_SECURITY_INFORMATION */, out _, out _, out _, out _, out var descriptor);
        if (error != 0) throw NativeFailure("query pipe owner", (int)error);
        try
        {
            if (!GetSecurityDescriptorOwner(descriptor, out var sid, out var defaulted))
                throw NativeFailure("read pipe owner", Marshal.GetLastWin32Error());
            if (sid == IntPtr.Zero) return (string.Empty, defaulted);
            if (!ConvertSidToStringSidW(sid, out var text))
                throw NativeFailure("convert pipe owner SID", Marshal.GetLastWin32Error());
            try
            {
                return (Marshal.PtrToStringUni(text) ?? string.Empty, defaulted);
            }
            finally { _ = LocalFree(text); }
        }
        finally { _ = LocalFree(descriptor); }
    }

    private static uint PipePid(SafePipeHandle pipe)
    {
        if (!GetNamedPipeServerProcessId(pipe, out var pid)) throw NativeFailure("query pipe server PID");
        return pid;
    }

    private static string ExpectedBackend(string clientExecutablePath)
    {
        if (string.IsNullOrWhiteSpace(clientExecutablePath))
            throw new IOException("Desktop control client image is unavailable.");
        var client = CanonicalPath(clientExecutablePath, "resolve desktop control client image");
        var directory = Path.GetDirectoryName(client);
        if (string.IsNullOrEmpty(directory))
            throw new IOException("Desktop control client image has no directory.");
        return CanonicalPath(Path.Combine(directory, "dobbyvpn-backend.exe"),
            "resolve desktop control backend image");
    }

    private static IDesktopControlServerProcess OpenServerProcess(uint pid, string expectedBackend)
    {
        var process = OpenProcess(0x1000 /* PROCESS_QUERY_LIMITED_INFORMATION */, false, pid);
        try
        {
            if (process.IsInvalid) throw NativeFailure("open desktop control server process");
            EnsureAlive(process);
            var buffer = new StringBuilder(32768);
            var size = (uint)buffer.Capacity;
            if (!QueryFullProcessImageNameW(process, 0, buffer, ref size))
                throw NativeFailure("query desktop control server process image");
            var image = CanonicalServerImage(buffer.ToString());
            if (!string.Equals(image, expectedBackend, StringComparison.OrdinalIgnoreCase))
                throw new IOException("Desktop control server process is not the expected backend executable.");
            if (!OpenProcessToken(process, 0x0008 /* TOKEN_QUERY */, out var token))
                throw NativeFailure("query desktop control server token");
            using (token)
            using (var identity = new WindowsIdentity(token.DangerousGetHandle()))
            {
                var sid = identity.User?.Value;
                if (string.IsNullOrWhiteSpace(sid))
                    throw new IOException("Desktop control server user SID is unavailable.");
                return new ServerProcess(process, sid);
            }
        }
        catch
        {
            process.Dispose();
            throw;
        }
    }

    private static void EnsureAlive(SafeProcessHandle process)
    {
        if (!GetExitCodeProcess(process, out var exitCode))
            throw NativeFailure("query desktop control server process state");
        if (exitCode != 259 /* STILL_ACTIVE */)
            throw new IOException("Desktop control server process has exited.");
    }

    internal static string CanonicalServerImage(string path, Func<string, string>? resolvePath = null)
    {
        if (path.StartsWith(@"\\", StringComparison.Ordinal))
            throw new IOException("Desktop control server process image is not a local path.");
        return resolvePath is null
            ? CanonicalPath(path, "resolve desktop control server process image")
            : resolvePath(path);
    }

    private static string CanonicalPath(string path, string operation)
    {
        try
        {
            using var handle = CreateFileW(path, 0x0080 /* FILE_READ_ATTRIBUTES */,
                FileShare.ReadWrite | FileShare.Delete, IntPtr.Zero, 3 /* OPEN_EXISTING */,
                0x02000000 /* FILE_FLAG_BACKUP_SEMANTICS */, IntPtr.Zero);
            if (handle.IsInvalid) throw NativeFailure(operation);
            var buffer = new StringBuilder(1024);
            while (true)
            {
                var length = GetFinalPathNameByHandleW(handle, buffer, (uint)buffer.Capacity, 0);
                if (length == 0) throw NativeFailure(operation);
                if (length < buffer.Capacity) return buffer.ToString(0, (int)length);
                buffer = new StringBuilder((int)length + 1);
            }
        }
        catch (IOException)
        {
            throw;
        }
        catch (Exception error)
        {
            throw new IOException($"Could not {operation}.", error);
        }
    }

    private static IOException NativeFailure(string operation, int? error = null) =>
        new($"Could not {operation}.", new Win32Exception(error ?? Marshal.GetLastWin32Error()));

    private sealed class ServerProcess : IDesktopControlServerProcess
    {
        private readonly SafeProcessHandle _process;

        internal ServerProcess(SafeProcessHandle process, string sid)
        {
            _process = process;
            Sid = sid;
        }

        public string Sid { get; }

        public bool IsAlive()
        {
            if (!GetExitCodeProcess(_process, out var exitCode))
                throw NativeFailure("query desktop control server process state");
            return exitCode == 259 /* STILL_ACTIVE */;
        }

        public void Dispose() => _process.Dispose();
    }

    [DllImport("advapi32.dll", ExactSpelling = true, SetLastError = true)]
    private static extern uint GetSecurityInfo(IntPtr handle, int objectType, uint securityInfo,
        out IntPtr owner, out IntPtr group, out IntPtr dacl, out IntPtr sacl, out IntPtr securityDescriptor);
    [DllImport("advapi32.dll", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool GetSecurityDescriptorOwner(IntPtr descriptor, out IntPtr owner, out bool defaulted);
    [DllImport("advapi32.dll", CharSet = CharSet.Unicode, ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool ConvertSidToStringSidW(IntPtr sid, out IntPtr text);
    [DllImport("kernel32.dll", ExactSpelling = true, SetLastError = true)]
    private static extern IntPtr LocalFree(IntPtr memory);
    [DllImport("kernel32.dll", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool GetNamedPipeServerProcessId(SafePipeHandle pipe, out uint pid);
    [DllImport("kernel32.dll", ExactSpelling = true, SetLastError = true)]
    private static extern SafeProcessHandle OpenProcess(uint access, [MarshalAs(UnmanagedType.Bool)] bool inherit, uint pid);
    [DllImport("advapi32.dll", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool OpenProcessToken(SafeProcessHandle process, uint access, out SafeAccessTokenHandle token);
    [DllImport("kernel32.dll", CharSet = CharSet.Unicode, ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool QueryFullProcessImageNameW(SafeProcessHandle process, uint flags,
        StringBuilder image, ref uint size);
    [DllImport("kernel32.dll", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool GetExitCodeProcess(SafeProcessHandle process, out uint exitCode);
    [DllImport("kernel32.dll", CharSet = CharSet.Unicode, ExactSpelling = true, SetLastError = true)]
    private static extern SafeFileHandle CreateFileW(string path, uint access, FileShare share,
        IntPtr securityAttributes, uint creationDisposition, uint flagsAndAttributes, IntPtr templateFile);
    [DllImport("kernel32.dll", CharSet = CharSet.Unicode, ExactSpelling = true, SetLastError = true)]
    private static extern uint GetFinalPathNameByHandleW(SafeFileHandle handle, StringBuilder path,
        uint capacity, uint flags);
}
