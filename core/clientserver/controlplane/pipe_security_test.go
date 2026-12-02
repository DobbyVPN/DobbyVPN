package controlplane

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"core/clientserver/controljson"
)

func TestDesktopControlPipeClientPermissions(t *testing.T) {
	const (
		readData       = 0x000001
		writeData      = 0x000002
		createInstance = 0x000004
		synchronize    = 0x100000
		// Generic rights, DELETE, WRITE_DAC, WRITE_OWNER and SACL access must
		// never be granted to a client, even if the basic I/O mask changes.
		administrative = 0xf10d0000
	)
	if desktopControlClientAccess&(createInstance|administrative) != 0 {
		t.Fatalf("client can create a server instance or alter security: %#x", desktopControlClientAccess)
	}
	if desktopControlClientAccess&(readData|writeData|synchronize) != readData|writeData|synchronize {
		t.Fatalf("client lacks duplex I/O permissions: %#x", desktopControlClientAccess)
	}
	const sid = "S-1-5-21-100-200-300-1001"
	sddl := desktopControlPipeSDDL(sid)
	// Assert the whole trustee list: no inherited, administrator, world or
	// creator-owner grant may bypass the installed user's restricted mask.
	want := fmt.Sprintf("O:SYG:SYD:P(A;;GA;;;SY)(A;;0x%08x;;;%s)", desktopControlClientAccess, sid)
	if sddl != want {
		t.Fatalf("unexpected pipe security descriptor: %s", sddl)
	}
}

func TestDesktopControlIdentityGrantsAreQueryOnly(t *testing.T) {
	if desktopControlProcessQueryAccess != 0x1000 {
		t.Fatalf("process grant exceeds limited identity queries: %#x", desktopControlProcessQueryAccess)
	}
	if desktopControlTokenQueryAccess != 0x0008 {
		t.Fatalf("token grant exceeds identity queries: %#x", desktopControlTokenQueryAccess)
	}
}

type pidQuery struct {
	pid uint32
	err error
}

func TestDesktopControlServerAuthenticationBeforeExchange(t *testing.T) {
	queryFailure := errors.New("identity query denied")
	tests := []struct {
		name       string
		pipe       []pidQuery
		service    []pidQuery
		processErr error
		wantError  string
	}{
		{name: "valid service", pipe: []pidQuery{{pid: 41}, {pid: 41}}, service: []pidQuery{{pid: 41}, {pid: 41}}},
		{name: "pipe query failure", pipe: []pidQuery{{err: queryFailure}}, wantError: "query desktop control pipe server"},
		{name: "zero pipe PID", pipe: []pidQuery{{}}, wantError: "PID is unavailable"},
		{name: "missing service", pipe: []pidQuery{{pid: 41}}, service: []pidQuery{{err: queryFailure}}, wantError: "query desktop control service"},
		{name: "stopped service", pipe: []pidQuery{{pid: 41}}, service: []pidQuery{{}}, wantError: "does not match"},
		{name: "squatter PID mismatch", pipe: []pidQuery{{pid: 42}}, service: []pidQuery{{pid: 41}}, wantError: "does not match"},
		{name: "process open failure", pipe: []pidQuery{{pid: 41}}, service: []pidQuery{{pid: 41}}, processErr: queryFailure, wantError: "verify desktop control service process"},
		{name: "token query failure", pipe: []pidQuery{{pid: 41}}, service: []pidQuery{{pid: 41}}, processErr: errors.New("token query denied"), wantError: "token query denied"},
		{name: "ordinary process token", pipe: []pidQuery{{pid: 41}}, service: []pidQuery{{pid: 41}}, processErr: errors.New("not LocalSystem"), wantError: "not LocalSystem"},
		{name: "exited process", pipe: []pidQuery{{pid: 41}}, service: []pidQuery{{pid: 41}}, processErr: errors.New("process has exited"), wantError: "process has exited"},
		{name: "service recheck fails", pipe: []pidQuery{{pid: 41}}, service: []pidQuery{{pid: 41}, {err: queryFailure}}, wantError: "recheck desktop control service"},
		{name: "service restarts", pipe: []pidQuery{{pid: 41}}, service: []pidQuery{{pid: 41}, {pid: 42}}, wantError: "service changed"},
		{name: "service stops", pipe: []pidQuery{{pid: 41}}, service: []pidQuery{{pid: 41}, {}}, wantError: "service changed"},
		{name: "pipe recheck fails", pipe: []pidQuery{{pid: 41}, {err: queryFailure}}, service: []pidQuery{{pid: 41}, {pid: 41}}, wantError: "recheck desktop control pipe"},
		{name: "pipe server changes", pipe: []pidQuery{{pid: 41}, {pid: 42}}, service: []pidQuery{{pid: 41}, {pid: 41}}, wantError: "pipe server changed"},
	}
	for _, tt := range tests {
		for _, method := range []string{"Configure", "Snapshot"} {
			t.Run(tt.name+"/"+method, func(t *testing.T) {
				pipeIndex, serviceIndex, opened, released := 0, 0, 0, 0
				query := func(results []pidQuery, index *int) (uint32, error) {
					t.Helper()
					if *index >= len(results) {
						t.Fatal("unexpected identity query")
					}
					if *index > 0 && (opened != 1 || released != 0) {
						t.Fatal("process handle was not pinned across identity rechecks")
					}
					result := results[*index]
					*index++
					return result.pid, result.err
				}
				probe := desktopControlServerProbe{
					pipePID:    func() (uint32, error) { return query(tt.pipe, &pipeIndex) },
					servicePID: func() (uint32, error) { return query(tt.service, &serviceIndex) },
					openSystemProcess: func(pid uint32) (func(), error) {
						if pid != 41 {
							t.Fatalf("queried unexpected process: %d", pid)
						}
						if tt.processErr != nil {
							return nil, tt.processErr
						}
						opened++
						return func() { released++ }, nil
					},
				}
				// A plausible response is already available. Authentication must
				// reject the endpoint before sending secrets OR reading its state.
				conn := &recordingControlPipe{response: strings.NewReader("{\"ok\":true,\"result\":{\"state\":\"connected\"}}\n")}
				client := controljson.Client{Dial: func(ctx context.Context) (net.Conn, error) {
					return dialAuthenticatedDesktopControl(ctx, func(context.Context) (net.Conn, error) {
						return conn, nil
					}, func(net.Conn) error { return authenticateDesktopControlServer(probe) })
				}}
				var result map[string]any
				err := client.Call(context.Background(), method, map[string]string{"url": "secret-configuration"}, &result)
				assertDesktopControlExchange(t, conn, result, err, tt.wantError)
				if conn.closed != 1 || released != opened {
					t.Fatalf("resource cleanup: pipe closes=%d, process opened=%d released=%d", conn.closed, opened, released)
				}
				if pipeIndex != len(tt.pipe) || serviceIndex != len(tt.service) {
					t.Fatal("did not perform all expected identity queries")
				}
			})
		}
	}
}

func assertDesktopControlExchange(t *testing.T, conn *recordingControlPipe, result map[string]any, err error, wantError string) {
	t.Helper()
	if wantError != "" {
		if err == nil || !strings.Contains(err.Error(), wantError) {
			t.Fatalf("error = %v, want %q", err, wantError)
		}
		if conn.written.Len() != 0 || conn.reads != 0 {
			t.Fatal("exchanged application bytes with an unauthenticated server")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(conn.written.String(), "secret-configuration") || result["state"] != "connected" {
		t.Fatal("authenticated exchange did not complete")
	}
}

func TestDesktopControlDialFailureDoesNotAuthenticate(t *testing.T) {
	failure := errors.New("pipe unavailable")
	conn, err := dialAuthenticatedDesktopControl(context.Background(), func(context.Context) (net.Conn, error) {
		return nil, failure
	}, func(net.Conn) error {
		t.Fatal("authenticated a failed connection")
		return nil
	})
	if conn != nil || !errors.Is(err, failure) {
		t.Fatalf("dial = %v, %v", conn, err)
	}
}

type recordingControlPipe struct {
	net.Conn
	response *strings.Reader
	written  strings.Builder
	reads    int
	closed   int
}

func (c *recordingControlPipe) Read(p []byte) (int, error) {
	c.reads++
	return c.response.Read(p)
}
func (c *recordingControlPipe) Write(p []byte) (int, error) { return c.written.Write(p) }
func (c *recordingControlPipe) Close() error                { c.closed++; return nil }
func (c *recordingControlPipe) SetDeadline(time.Time) error { return nil }
