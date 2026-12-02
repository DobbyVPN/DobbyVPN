using System.ComponentModel;
using System.IO;
using System.IO.Pipes;
using System.Runtime.InteropServices;
using System.Security.Principal;
using Microsoft.Win32.SafeHandles;

namespace DobbyVPN.Windows;

internal static class DesktopControlServer
{
    // FILE_GENERIC_READ | FILE_GENERIC_WRITE minus FILE_CREATE_PIPE_INSTANCE.
    // Keep this mask aligned with the Go service DACL and CLI dialer.
    internal const PipeAccessRights ClientAccess = (PipeAccessRights)0x0012019b;
    private const string ServiceName = "DobbyVPN Go backend";

    internal static void Verify(SafePipeHandle pipe)
    {
        using var manager = OpenSCManagerW(null, null, 0x0001 /* SC_MANAGER_CONNECT */);
        if (manager.IsInvalid) throw NativeFailure("open service manager");
        using var service = OpenServiceW(manager, ServiceName, 0x0004 /* SERVICE_QUERY_STATUS */);
        if (service.IsInvalid) throw NativeFailure("open desktop control service");

        uint PipePID()
        {
            if (!GetNamedPipeServerProcessId(pipe, out var pid)) throw NativeFailure("query pipe server PID");
            return pid;
        }
        uint ServicePID()
        {
            if (!QueryServiceStatusEx(service, 0 /* SC_STATUS_PROCESS_INFO */, out var status,
                Marshal.SizeOf<ServiceStatusProcess>(), out _)) throw NativeFailure("query service status");
            if (status.CurrentState != 4 /* SERVICE_RUNNING */ || status.ServiceType != 0x10 /* SERVICE_WIN32_OWN_PROCESS */)
                throw new IOException("Desktop control service is not running in its own process.");
            return status.ProcessId;
        }
        VerifyIdentity(PipePID, ServicePID, OpenSystemProcess);
    }

    // The process handle pins the identity across both rechecks. The delegates
    // allow deterministic tests of unavailable identities and service restarts.
    internal static void VerifyIdentity(Func<uint> pipePID, Func<uint> servicePID, Func<uint, IDisposable> openSystemProcess)
    {
        var pid = pipePID();
        if (pid == 0) throw new IOException("Desktop control pipe server PID is unavailable.");
        var service = servicePID();
        if (service == 0 || service != pid)
            throw new IOException("Desktop control pipe server does not match the running service.");
        using var process = openSystemProcess(pid);
        if (servicePID() != pid) throw new IOException("Desktop control service changed during authentication.");
        if (pipePID() != pid) throw new IOException("Desktop control pipe server changed during authentication.");
    }

    private static IDisposable OpenSystemProcess(uint pid)
    {
        var process = OpenProcess(0x1000 /* PROCESS_QUERY_LIMITED_INFORMATION */, false, pid);
        try
        {
            if (process.IsInvalid) throw NativeFailure("open service process");
            if (!OpenProcessToken(process, 0x0008 /* TOKEN_QUERY */, out var token))
                throw NativeFailure("open service process token");
            using (token)
            using (var identity = new WindowsIdentity(token.DangerousGetHandle()))
            {
                if (identity.User?.IsWellKnown(WellKnownSidType.LocalSystemSid) != true)
                    throw new IOException("Desktop control service process is not LocalSystem.");
            }
            if (!GetExitCodeProcess(process, out var exitCode)) throw NativeFailure("query service process state");
            if (exitCode != 259 /* STILL_ACTIVE */) throw new IOException("Desktop control service process has exited.");
            return process;
        }
        catch
        {
            process.Dispose();
            throw;
        }
    }

    private static IOException NativeFailure(string operation) =>
        new($"Could not authenticate desktop control server: {operation}.", new Win32Exception(Marshal.GetLastWin32Error()));

    [StructLayout(LayoutKind.Sequential)]
    private struct ServiceStatusProcess
    {
        internal uint ServiceType, CurrentState, ControlsAccepted, Win32ExitCode,
            ServiceSpecificExitCode, CheckPoint, WaitHint, ProcessId, ServiceFlags;
    }

    private sealed class ServiceHandle : SafeHandleZeroOrMinusOneIsInvalid
    {
        private ServiceHandle() : base(true) { }
        protected override bool ReleaseHandle() => CloseServiceHandle(handle);
    }

    [DllImport("advapi32.dll", CharSet = CharSet.Unicode, ExactSpelling = true, SetLastError = true)]
    private static extern ServiceHandle OpenSCManagerW(string? machine, string? database, uint access);
    [DllImport("advapi32.dll", CharSet = CharSet.Unicode, ExactSpelling = true, SetLastError = true)]
    private static extern ServiceHandle OpenServiceW(ServiceHandle manager, string name, uint access);
    [DllImport("advapi32.dll", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool CloseServiceHandle(IntPtr handle);
    [DllImport("advapi32.dll", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool QueryServiceStatusEx(ServiceHandle service, int level,
        out ServiceStatusProcess status, int size, out int needed);
    [DllImport("kernel32.dll", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool GetNamedPipeServerProcessId(SafePipeHandle pipe, out uint pid);
    [DllImport("kernel32.dll", ExactSpelling = true, SetLastError = true)]
    private static extern SafeProcessHandle OpenProcess(uint access, [MarshalAs(UnmanagedType.Bool)] bool inherit, uint pid);
    [DllImport("advapi32.dll", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool OpenProcessToken(SafeProcessHandle process, uint access, out SafeAccessTokenHandle token);
    [DllImport("kernel32.dll", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool GetExitCodeProcess(SafeProcessHandle process, out uint exitCode);
}
