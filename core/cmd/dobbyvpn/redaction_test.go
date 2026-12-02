package main

import (
	"bufio"
	"context"
	"core/clientserver/controljson"
	"core/sessionapi"
	"core/sessionapi/wire"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
)

const secretSource = "https://user:PASS_CANARY@subscription.invalid/PATH_CANARY?token=TOKEN_CANARY#FRAGMENT_CANARY"

func captureCLI(t *testing.T, run func() int) (int, string, string) {
	t.Helper()
	stdout, stderr := os.Stdout, os.Stderr
	out, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	diagnostic, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer diagnostic.Close()
	os.Stdout, os.Stderr = out, diagnostic
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()
	code := run()
	if _, err := out.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := diagnostic.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	output, _ := io.ReadAll(out)
	errorOutput, _ := io.ReadAll(diagnostic)
	return code, string(output), string(errorOutput)
}

func fakeSnapshotClient(snapshots ...wire.Snapshot) controljson.Client {
	var mu sync.Mutex
	next := 0
	return controljson.Client{Dial: func(context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			var request struct {
				Method string `json:"method"`
			}
			line, _ := bufio.NewReader(server).ReadBytes('\n')
			_ = json.Unmarshal(line, &request)
			mu.Lock()
			snapshot := snapshots[min(next, len(snapshots)-1)]
			if request.Method == "Snapshot" {
				next++
			}
			mu.Unlock()
			var result any = snapshot
			if request.Method == "Stop" || request.Method == "Start" {
				result = wire.Generation{Generation: snapshot.Generation}
			}
			_ = json.NewEncoder(server).Encode(wire.Response[any]{OK: true, Result: result})
		}()
		return client, nil
	}}
}

func assertNoCLISecrets(t *testing.T, output string) {
	t.Helper()
	for _, canary := range []string{secretSource, "PASS_CANARY", "PATH_CANARY", "TOKEN_CANARY", "FRAGMENT_CANARY"} {
		if strings.Contains(output, canary) {
			t.Fatalf("CLI leaked %s", canary)
		}
	}
}

func TestCLISnapshotOutputsRedactSource(t *testing.T) {
	snapshot := wire.Snapshot{ProtocolVersion: wire.ProtocolVersion, SessionID: "session", SourceURL: secretSource, SourceKind: "URL", Digest: "digest", Sequence: 17, Generation: 1, Configured: true, Profiles: []wire.Profile{}, State: string(sessionapi.StateConnected), CleanupComplete: true}
	for _, name := range []string{"snapshot", "connected start", "already stopped", "stop completed"} {
		t.Run(name, func(t *testing.T) {
			copy := snapshot
			if name == "stop completed" {
				copy.CleanupComplete = false
			}
			client := fakeSnapshotClient(copy, snapshot)
			code, out, stderr := captureCLI(t, func() int {
				switch name {
				case "snapshot":
					return snapshotJSON(context.Background(), client)
				case "connected start":
					return (startOptions{mode: string(sessionapi.AutoSelect)}).start(context.Background(), client)
				case "already stopped":
					return (stopOptions{}).stop(context.Background(), client)
				default:
					return (stopOptions{}).stop(context.Background(), client)
				}
			})
			if code != exitOK {
				t.Fatalf("exit = %d: %s", code, stderr)
			}
			assertNoCLISecrets(t, out+stderr)
			var response wire.Response[wire.Snapshot]
			if err := json.Unmarshal([]byte(out), &response); err != nil {
				t.Fatal(err)
			}
			if !response.OK || response.Result.SourceURL != "[redacted]" || response.Result.Digest != "digest" || response.Result.SourceKind != "URL" || response.Result.Sequence != 17 {
				t.Fatalf("lost snapshot metadata: %s", out)
			}
			if snapshot.SourceURL != secretSource {
				t.Fatal("mutated control snapshot")
			}
		})
	}
}

func TestCLIFailuresRedactSource(t *testing.T) {
	for _, failure := range []error{
		errors.New("failed " + secretSource),
		&serviceUnavailableError{cause: errors.New("failed " + secretSource)},
		&controljson.CallError{Code: "INVALID_ARGUMENT", Message: "failed " + secretSource},
	} {
		code, out, stderr := captureCLI(t, func() int { return writeJSONFailure(failure) })
		if code == exitOK {
			t.Fatal("failure succeeded")
		}
		assertNoCLISecrets(t, out+stderr)
	}
	_, _, stderr := captureCLI(t, func() int { reportCLIError("test operation", errors.New(secretSource)); return exitRuntime })
	assertNoCLISecrets(t, stderr)
	original := configureStdin
	defer func() { configureStdin = original }()
	configureStdin = strings.NewReader("https://user:PASS_CANARY@subscription.invalid/%TOKEN_CANARY")
	code, out, stderr := captureCLI(t, func() int { return configureJSON(context.Background(), controljson.Client{}, "-") })
	if code != exitArgs {
		t.Fatalf("malformed stdin exit = %d", code)
	}
	assertNoCLISecrets(t, out+stderr)
}
