The control pipe grants LocalSystem full control and the installed user explicit
duplex client rights. The client mask excludes `FILE_CREATE_PIPE_INSTANCE`, which
shares its bit with `FILE_APPEND_DATA`. Generic write access would grant it again.
See [Microsoft's named pipe access documentation](https://learn.microsoft.com/en-us/windows/win32/ipc/named-pipe-security-and-access-rights).

Both clients query the connected pipe handle and require its server PID to match
the running `DobbyVPN Go backend` service in SCM. They query the process token for
the LocalSystem SID, reject exited processes, and retain the process handle while
rechecking the service and pipe PIDs. Any unavailable identity or restart rejects
the connection before application I/O. Before listening, the service preserves
its process and token DACLs and adds query-only grants for the installed user, so
standard clients can perform those checks without elevation. These grants allow
neither process modification nor token duplication or impersonation.
The service uses go-winio's exclusive
first pipe creation and retained first handle, so a preexisting endpoint fails
startup rather than becoming part of the service's listener.

From `core`, run `go test ./clientserver/controlplane ./clientserver/controljson`
for deterministic policy and exchange tests on any host. Windows also exercises
a real fixture pipe and process token checks. The host-independent UI contract
guards run from the repository root with
`python3 -m unittest discover -s ui/windows/tests -p 'test_*.py'`.

On a Windows host with .NET 10, run
`dotnet run --project ui/windows/tests/ControlPipeSecurity` from the repository
root. This framework-free executable links the production verifier and JSON
client. It covers matching identities, mismatches, failed queries, zero PIDs,
non-System tokens, process exit, service restarts, and handle cleanup. It also
uses injected pipe names to assert that the actual client closes a fixture
connection without sending Configure or Snapshot request bytes. It never changes
the installed service or uses its pipe name.

The Windows Go source build CI job runs both the Go and .NET fixture tests.
On Linux, `dotnet run --project ui/windows/tests/ControlPipeSecurity
-p:EnableWindowsTargeting=true` compiles the production C# client and executes
the portable identity tests; the native pipe fixture runs only on Windows.

The portable tests inject identity results; they do not establish native SCM or
token access behavior. Native tests and successful requests from a standard
installed user to the LocalSystem service remain part of Windows qualification.
