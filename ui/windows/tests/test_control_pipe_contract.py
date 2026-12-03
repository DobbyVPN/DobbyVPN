"""Host-independent guards for the security boundary shared by Go and C#.

Behavioral identity tests live in Go and in ControlPipeSecurity. These source
checks additionally guard the UI's access mask and authenticate-before-I/O
ordering on hosts that cannot execute the Windows client.
"""

from pathlib import Path
import re
import unittest


ROOT = Path(__file__).resolve().parents[3]
UI = ROOT / "ui/windows/DobbyVPN.Windows"
CONTROL = ROOT / "core/clientserver/controlplane"


class ControlPipeContractTests(unittest.TestCase):
    def test_client_masks_match_and_cannot_create_instances(self):
        go = (CONTROL / "pipe_security.go").read_text()
        cs = (UI / "DesktopControlServer.cs").read_text()
        go_mask = int(re.search(r"desktopControlClientAccess uint32 = (0x[0-9a-f]+)", go)[1], 16)
        cs_mask = int(re.search(r"ClientAccess = \(PipeAccessRights\)(0x[0-9a-f]+)", cs)[1], 16)
        self.assertEqual(go_mask, cs_mask)
        self.assertEqual(cs_mask & 0xF10D0004, 0)
        self.assertEqual(cs_mask & 3, 3)

    def test_ui_authenticates_connected_handle_before_any_application_io(self):
        source = (UI / "DesktopControlClient.cs").read_text()
        connected = source.index("await pipe.ConnectAsync(")
        verified = source.index("DesktopControlServer.Verify(pipe.SafePipeHandle)")
        self.assertLess(connected, verified)
        for operation in ("new StreamWriter(", "new StreamReader(", "operation.Encode()", "writer.WriteLineAsync(", "reader.ReadLineAsync("):
            self.assertLess(verified, source.index(operation), operation)
        self.assertIn("DesktopControlServer.ClientAccess", source)
        self.assertIn("TokenImpersonationLevel.Anonymous", source)

    def test_both_verifiers_pin_system_process_and_recheck_identity(self):
        go = (CONTROL / "windows_pipe.go").read_text()
        cs = (UI / "DesktopControlServer.cs").read_text()
        self.assertIn('desktopControlServiceName = "DobbyVPN Go backend"', go)
        self.assertIn('ServiceName = "DobbyVPN Go backend"', cs)
        for source in (go, cs):
            self.assertIn("GetNamedPipeServerProcessId", source)
            self.assertIn("QueryServiceStatusEx", source)
            self.assertIn("OpenProcessToken", source)
            self.assertIn("GetExitCodeProcess", source)
        self.assertIn("IsWellKnown(windows.WinLocalSystemSid)", go)
        self.assertIn("IsWellKnown(WellKnownSidType.LocalSystemSid)", cs)
        policy = cs[cs.index("internal static void VerifyIdentity("):cs.index("private static IDisposable OpenSystemProcess(")]
        self.assertEqual(policy.count("pipePID()"), 2)
        self.assertEqual(policy.count("servicePID()"), 2)
        self.assertLess(policy.index("using var process = openSystemProcess(pid)"), policy.rindex("servicePID()"))
        self.assertLess(policy.index("using var process = openSystemProcess(pid)"), policy.rindex("pipePID()"))

    def test_service_prepares_query_access_before_listening(self):
        source = (CONTROL / "windows_pipe.go").read_text()
        startup = source[source.index("func ListenDesktopControlPipe()") : source.index("func listenDesktopControlPipe(")]
        self.assertLess(startup.index("allowDesktopControlIdentityQueries(userSID)"), startup.index("return listenDesktopControlPipe("))
        # A failed identity-access preparation must return before publishing.
        self.assertIn('return nil, fmt.Errorf("prepare desktop control server identity access: %w", err)', startup)


if __name__ == "__main__":
    unittest.main()
