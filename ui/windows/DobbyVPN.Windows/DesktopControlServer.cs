using System.ComponentModel;
using System.IO;
using System.IO.Pipes;
using System.Runtime.InteropServices;
using System.Security.Principal;
using System.Text;
using Microsoft.Win32.SafeHandles;

namespace DobbyVPN.Windows;

internal static class DesktopControlServer
{
    // FILE_GENERIC_READ | FILE_GENERIC_WRITE minus FILE_CREATE_PIPE_INSTANCE.
    // Keep this mask aligned with the Go service DACL and CLI dialer.
    internal const PipeAccessRights ClientAccess = (PipeAccessRights)0x0012019b;
    private const string ServiceName = "DobbyVPN Go backend";
    private const string LocalSystemSid = "S-1-5-18";

    internal static void Verify(SafePipeHandle pipe, string clientExecutablePath)
    {
        var callerSid = WindowsIdentity.GetCurrent().User?.Value
            ?? throw new IOException("Could not determine the desktop control caller identity.");
        var expectedBackend = ExpectedBackend(clientExecutablePath);
        VerifyIdentity(
            callerSid,
            () => PipeOwner(pipe),
            () => PipePid(pipe),
            ServicePid,
            pid => OpenDirectProcess(pid, expectedBackend));
    }

    // Delegate seams keep the identity decision testable without changing the
    // production endpoint. Only a missing SCM registration returns null.
    internal static void VerifyIdentity(
        string callerSid,
        Func<(string Sid, bool Defaulted)> pipeOwner,
        Func<uint> pipePid,
        Func<uint?> servicePid,
        Func<uint, IDisposable> openDirectProcess)
    {
        var (owner, defaulted) = pipeOwner();
        if (string.IsNullOrWhiteSpace(owner) || defaulted)
            throw new IOException("Desktop control pipe owner is unavailable.");
        var pid = pipePid();
        if (pid == 0) throw new IOException("Desktop control pipe server PID is unavailable.");

        var service = servicePid();
        if (service is uint registeredPid)
        {
            if (registeredPid == 0)
                throw new IOException("Desktop control service is not running in its own process.");
            if (!string.Equals(owner, LocalSystemSid, StringComparison.OrdinalIgnoreCase))
                throw new IOException("Desktop control service pipe is not owned by LocalSystem.");
            if (registeredPid != pid)
                throw new IOException("Desktop control pipe server does not match the running service.");
            if (servicePid() != pid)
                throw new IOException("Desktop control service changed during authentication.");
            if (pipePid() != pid)
                throw new IOException("Desktop control pipe server changed during authentication.");
            return;
        }

        if (!string.Equals(owner, LocalSystemSid, StringComparison.OrdinalIgnoreCase) &&
            !string.Equals(owner, callerSid, StringComparison.OrdinalIgnoreCase))
            throw new IOException("Desktop control direct pipe owner is not authorized.");
        if (openDirectProcess is null)
            throw new IOException("Desktop control direct process verifier is unavailable.");
        using var process = openDirectProcess(pid)
            ?? throw new IOException("Desktop control direct process verifier returned no handle.");
        if (servicePid() is not null)
            throw new IOException("Desktop control service appeared during authentication.");
        if (pipePid() != pid)
            throw new IOException("Desktop control direct pipe server changed during authentication.");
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

    private static uint? ServicePid()
    {
        var manager = OpenSCManagerW(null, null, 0x0001 /* SC_MANAGER_CONNECT */);
        if (manager == IntPtr.Zero) throw NativeFailure("open service manager");
        try
        {
            var service = OpenServiceW(manager, ServiceName, 0x0004 /* SERVICE_QUERY_STATUS */);
            if (service == IntPtr.Zero)
            {
                var error = Marshal.GetLastWin32Error();
                if (error == 1060 /* ERROR_SERVICE_DOES_NOT_EXIST */) return null;
                throw NativeFailure("open desktop control service", error);
            }
            try
            {
                if (!QueryServiceStatusEx(service, 0 /* SC_STATUS_PROCESS_INFO */, out var status,
                        Marshal.SizeOf<ServiceStatusProcess>(), out _))
                    throw NativeFailure("query desktop control service status");
                if (status.CurrentState != 4 /* SERVICE_RUNNING */ ||
                    status.ServiceType != 0x10 /* SERVICE_WIN32_OWN_PROCESS */ ||
                    status.ProcessId == 0)
                    throw new IOException("Desktop control service is not running in its own process.");
                return status.ProcessId;
            }
            finally { _ = CloseServiceHandle(service); }
        }
        finally { _ = CloseServiceHandle(manager); }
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

    private static IDisposable OpenDirectProcess(uint pid, string expectedBackend)
    {
        var process = OpenProcess(0x1000 /* PROCESS_QUERY_LIMITED_INFORMATION */, false, pid);
        try
        {
            if (process.IsInvalid) throw NativeFailure("open direct desktop control process");
            if (!GetExitCodeProcess(process, out var exitCode))
                throw NativeFailure("query direct desktop control process state");
            if (exitCode != 259 /* STILL_ACTIVE */)
                throw new IOException("Direct desktop control server process has exited.");
            var buffer = new StringBuilder(32768);
            var size = (uint)buffer.Capacity;
            if (!QueryFullProcessImageNameW(process, 0, buffer, ref size))
                throw NativeFailure("query direct desktop control process image");
            var image = CanonicalPath(buffer.ToString(), "resolve direct desktop control process image");
            if (!string.Equals(image, expectedBackend, StringComparison.OrdinalIgnoreCase))
                throw new IOException("Direct desktop control process is not the expected backend executable.");
            return process;
        }
        catch
        {
            process.Dispose();
            throw;
        }
    }

    private static string CanonicalPath(string path, string operation)
    {
        try
        {
            using var handle = File.OpenHandle(path, FileMode.Open, FileAccess.Read,
                FileShare.ReadWrite | FileShare.Delete, FileOptions.None);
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

    [StructLayout(LayoutKind.Sequential)]
    private struct ServiceStatusProcess
    {
        internal uint ServiceType, CurrentState, ControlsAccepted, Win32ExitCode,
            ServiceSpecificExitCode, CheckPoint, WaitHint, ProcessId, ServiceFlags;
    }

    [DllImport("advapi32.dll", CharSet = CharSet.Unicode, ExactSpelling = true, SetLastError = true)]
    private static extern IntPtr OpenSCManagerW(string? machine, string? database, uint access);
    [DllImport("advapi32.dll", CharSet = CharSet.Unicode, ExactSpelling = true, SetLastError = true)]
    private static extern IntPtr OpenServiceW(IntPtr manager, string name, uint access);
    [DllImport("advapi32.dll", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool CloseServiceHandle(IntPtr handle);
    [DllImport("advapi32.dll", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool QueryServiceStatusEx(IntPtr service, int level,
        out ServiceStatusProcess status, int size, out int needed);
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
    [DllImport("kernel32.dll", CharSet = CharSet.Unicode, ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool QueryFullProcessImageNameW(SafeProcessHandle process, uint flags,
        StringBuilder image, ref uint size);
    [DllImport("kernel32.dll", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool GetExitCodeProcess(SafeProcessHandle process, out uint exitCode);
    [DllImport("kernel32.dll", CharSet = CharSet.Unicode, ExactSpelling = true, SetLastError = true)]
    private static extern uint GetFinalPathNameByHandleW(SafeFileHandle handle, StringBuilder path,
        uint capacity, uint flags);
}
