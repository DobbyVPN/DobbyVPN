package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"core/clientserver/controljson"
	"core/diagnostics"
	"core/log"
	"core/sessionapi"
	"core/sessionapi/wire"
)

const canaryRedactionSecret = "CANARY_SECRET_9f8a"
const canaryRedactionURL = "https://example.com/sub?token=" + canaryRedactionSecret

func TestCanaryRedactionCLISnapshot(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sourceURL string
	}{
		{"source URL", canaryRedactionURL},
		{"empty source", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			execute, message := parseServiceCommand([]string{"snapshot"})
			if execute == nil || message != "" {
				t.Fatalf("parse snapshot command: %s", message)
			}
			fixture := wire.SnapshotFrom(sessionapi.SnapshotResult{
				SessionID: "canary-session", Sequence: 23, Generation: 7,
				NetworkGeneration: 5, State: sessionapi.StateConfigured,
				Configured: true, SourceKind: sessionapi.ConfigSourceURL,
				SourceURL: tc.sourceURL, CleanupComplete: true, PrimaryAction: "START",
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client, peerDone := canaryRedactionSnapshotClient(t, fixture)
			stdout, code := canaryRedactionCaptureStdout(t, func() int { return execute(ctx, client) })
			if err := <-peerDone; err != nil {
				t.Fatalf("snapshot RPC peer: %v", err)
			}
			canaryRedactionAssertAbsent(t, stdout)
			if code != exitOK {
				t.Fatalf("snapshot exit = %d, want %d", code, exitOK)
			}

			decoder := json.NewDecoder(bytes.NewReader(stdout))
			var response wire.Response[map[string]any]
			if err := decoder.Decode(&response); err != nil {
				t.Fatalf("decode snapshot stdout: %v", err)
			}
			if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
				t.Fatalf("snapshot stdout has trailing data: %v", err)
			}
			if !response.OK || response.Error != nil || response.Result == nil {
				t.Fatal("snapshot stdout is not one successful JSON response")
			}
			if _, present := response.Result["source_url"]; present {
				t.Fatal("snapshot stdout contains source_url")
			}
			wantSourceSet := tc.sourceURL != ""
			if got, ok := response.Result["source_url_set"].(bool); !ok || got != wantSourceSet {
				t.Fatalf("source_url_set = %#v, want boolean %t", response.Result["source_url_set"], wantSourceSet)
			}
			encoded, err := json.Marshal(fixture)
			if err != nil {
				t.Fatalf("encode original snapshot: %v", err)
			}
			var want map[string]any
			if err := json.Unmarshal(encoded, &want); err != nil {
				t.Fatalf("decode original snapshot: %v", err)
			}
			delete(want, "source_url")
			want["source_url_set"] = wantSourceSet
			if !reflect.DeepEqual(response.Result, want) {
				t.Fatal("snapshot projection changed fields beyond the source URL")
			}
			if fixture.SourceURL != tc.sourceURL {
				t.Fatal("snapshot projection mutated the original source URL")
			}
		})
	}
}

func canaryRedactionSnapshotClient(t *testing.T, fixture wire.Snapshot) (controljson.Client, <-chan error) {
	t.Helper()
	local, peer := net.Pipe()
	done := make(chan error, 1)
	t.Cleanup(func() {
		_ = local.Close()
		_ = peer.Close()
		if err := <-done; err != nil {
			t.Errorf("snapshot RPC peer cleanup: %v", err)
		}
	})
	go func() {
		defer close(done)
		defer peer.Close()
		done <- func() error {
			if err := peer.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return fmt.Errorf("set peer deadline: %w", err)
			}
			var request controljson.Request
			if err := json.NewDecoder(peer).Decode(&request); err != nil {
				return fmt.Errorf("decode request: %w", err)
			}
			if request.Method != "Snapshot" {
				return fmt.Errorf("method = %q, want Snapshot", request.Method)
			}
			var params map[string]any
			if err := json.Unmarshal(request.Params, &params); err != nil {
				return fmt.Errorf("decode Snapshot parameters: %w", err)
			}
			if sessionID, ok := params["session_id"].(string); !ok || sessionID != "" {
				return errors.New("Snapshot requires an explicitly empty session_id")
			}
			return json.NewEncoder(peer).Encode(wire.Response[wire.Snapshot]{OK: true, Result: fixture})
		}()
	}()
	return controljson.Client{Dial: func(context.Context) (net.Conn, error) { return local, nil }}, done
}

func canaryRedactionCaptureStdout(t *testing.T, invoke func() int) ([]byte, int) {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "canary-stdout-")
	if err != nil {
		t.Fatalf("create stdout capture: %v", err)
	}
	original := os.Stdout
	closed := false
	t.Cleanup(func() {
		os.Stdout = original
		if !closed {
			if closeErr := file.Close(); closeErr != nil {
				t.Errorf("close stdout capture: %v", closeErr)
			}
		}
	})
	defer func() { os.Stdout = original }()
	os.Stdout = file
	code := invoke()
	os.Stdout = original
	err = file.Close()
	closed = true
	if err != nil {
		t.Fatalf("close stdout capture: %v", err)
	}
	stdout, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatalf("read stdout capture: %v", err)
	}
	return stdout, code
}

func canaryRedactionAssertAbsent(t *testing.T, output []byte) {
	t.Helper()
	for _, secret := range []string{canaryRedactionURL, canaryRedactionSecret} {
		if bytes.Contains(output, []byte(secret)) {
			t.Fatal("output disclosed the redaction canary")
		}
	}
}

func TestCanaryRedactionFormattedErrors(t *testing.T) {
	requestErr := &url.Error{Op: "Get", URL: canaryRedactionURL, Err: errors.New("connection refused")}
	for _, tc := range []struct {
		name    string
		text    string
		context string
	}{
		{"URL error", requestErr.Error(), "Get"},
		{"wrapped error", fmt.Errorf("canary fetch failed: %w", requestErr).Error(), "canary fetch failed"},
		{"string format", fmt.Sprintf("canary string error: %s", requestErr), "canary string error"},
		{"quoted format", fmt.Sprintf("canary quoted error: %q", requestErr), "canary quoted error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			redacted := diagnostics.RedactText(tc.text)
			canaryRedactionAssertAbsent(t, []byte(redacted))
			for _, preserved := range []string{"[redacted]", "Get", "connection refused", tc.context} {
				if !strings.Contains(redacted, preserved) {
					t.Fatalf("formatted error lost %q", preserved)
				}
			}
		})
	}
	safe := "connection refused during handshake on port 443"
	if got := diagnostics.RedactText(safe); got != safe {
		t.Fatalf("safe operational text changed: %q", got)
	}
}

func TestCanaryRedactionRetainedFilesAndGzip(t *testing.T) {
	if os.Getenv("DOBBY_CANARY_REDACTION_CHILD") == "1" {
		canaryRedactionRetainedChild(t)
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test executable: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, executable, "-test.run=^TestCanaryRedactionRetainedFilesAndGzip$", "-test.count=1")
	command.Env = append(os.Environ(), "DOBBY_CANARY_REDACTION_CHILD=1", "DOBBY_LOG_LEVEL=INFO")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("retained redaction child failed: %v\n%s", err, output)
	}
}

func canaryRedactionRetainedChild(t *testing.T) {
	t.Helper()
	directory := t.TempDir()
	path := filepath.Join(directory, "canary.log")
	t.Cleanup(func() {
		if err := log.Close(); err != nil {
			t.Errorf("close child logger: %v", err)
		}
	})
	retained := make(map[string][]byte, 2)
	for generation, phase := range []string{"canary-phase-first", "canary-phase-second"} {
		canaryRedactionWriteGeneration(t, path, phase)
		name := path
		if generation == 0 {
			name += diagnostics.PreviousSuffix
			if err := os.Rename(path, name); err != nil {
				t.Fatalf("retain first generation: %v", err)
			}
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read retained generation: %v", err)
		}
		canaryRedactionAssertRecords(t, data, phase)
		retained[name] = data
	}

	snapshot, err := diagnostics.Capture([]string{path})
	if snapshot != nil {
		t.Cleanup(func() {
			if closeErr := snapshot.Close(); closeErr != nil {
				t.Errorf("close diagnostic snapshot: %v", closeErr)
			}
		})
	}
	if err != nil {
		t.Fatalf("capture retained generations: %v", err)
	}
	if snapshot == nil || len(snapshot.Inputs) != 2 {
		t.Fatal("capture must include both retained generations")
	}
	for _, input := range snapshot.Inputs {
		data, present := retained[input.Path]
		if !present || input.Size != int64(len(data)) {
			t.Fatal("capture changed retained paths or sizes")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	destination := filepath.Join(directory, "canary-diagnostics.gz")
	if err := diagnostics.ExportGzipContext(ctx, destination, snapshot.ExportInputs(), "canary diagnostics\n"); err != nil {
		t.Fatalf("export captured diagnostics: %v", err)
	}
	canaryRedactionAssertExport(t, canaryRedactionReadGzip(t, destination), retained)
}

func canaryRedactionWriteGeneration(t *testing.T, path, phase string) {
	t.Helper()
	if err := log.SetPath(path); err != nil {
		t.Fatalf("open child log generation: %v", err)
	}
	requestErr := &url.Error{Op: "Get", URL: canaryRedactionURL, Err: errors.New("connection refused")}
	log.Errorf("CanaryRedaction", "canary request failed: %v", requestErr)
	log.Info("CanaryRedaction", "canary source="+canaryRedactionURL, map[string]any{
		"source": canaryRedactionURL,
		"phase":  phase,
		"port":   443,
		"nested": map[string]any{"source": canaryRedactionURL, "phase": phase, "port": 443},
	})
	if err := log.Flush(); err != nil {
		t.Fatalf("flush child log generation: %v", err)
	}
	if err := log.Close(); err != nil {
		t.Fatalf("close child log generation: %v", err)
	}
}

func canaryRedactionAssertRecords(t *testing.T, data []byte, phase string) {
	t.Helper()
	canaryRedactionAssertAbsent(t, data)
	if len(data) == 0 || !bytes.HasSuffix(data, []byte("\n")) {
		t.Fatal("retained generation must contain nonempty JSONL records")
	}
	foundError, foundPhase := false, false
	for _, line := range bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n")) {
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil || len(record) == 0 {
			t.Fatalf("retained record is not a nonempty JSON object: %v", err)
		}
		message, _ := record["message"].(string)
		if strings.Contains(message, "canary request failed:") {
			foundError = true
			for _, preserved := range []string{"Get", "connection refused", "[redacted]"} {
				if !strings.Contains(message, preserved) {
					t.Fatalf("retained error lost %q", preserved)
				}
			}
		}
		if record["phase"] == phase {
			foundPhase = true
			canaryRedactionAssertStructuredRecord(t, record)
		}
	}
	if !foundError || !foundPhase {
		t.Fatal("retained generation lost the formatted error or phase sentinel")
	}
}

func canaryRedactionAssertStructuredRecord(t *testing.T, record map[string]any) {
	t.Helper()
	if record["source"] != "[redacted]" || record["port"] != float64(443) {
		t.Fatal("retained structured source or numeric port is incorrect")
	}
	nested, ok := record["nested"].(map[string]any)
	if !ok {
		t.Fatal("retained structured record lost its nested object")
	}
	if nested["source"] != "[redacted]" || nested["phase"] != record["phase"] || nested["port"] != float64(443) {
		t.Fatal("retained nested record changed redaction or safe context")
	}
	message, _ := record["message"].(string)
	if !strings.Contains(message, "canary source=") || !strings.Contains(message, "[redacted]") {
		t.Fatal("retained message lost redaction or safe context")
	}
}

func canaryRedactionReadGzip(t *testing.T, path string) []byte {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open diagnostic gzip: %v", err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			t.Errorf("close diagnostic gzip file: %v", closeErr)
		}
	}()
	reader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatalf("open diagnostic gzip reader: %v", err)
	}
	defer func() {
		if closeErr := reader.Close(); closeErr != nil {
			t.Errorf("close diagnostic gzip reader: %v", closeErr)
		}
	}()
	// Reading through EOF validates the gzip trailer and checksum.
	payload, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read diagnostic gzip through EOF: %v", err)
	}
	return payload
}

func canaryRedactionAssertExport(t *testing.T, payload []byte, retained map[string][]byte) {
	t.Helper()
	canaryRedactionAssertAbsent(t, payload)
	if !bytes.HasPrefix(payload, []byte("canary diagnostics\n")) {
		t.Fatal("diagnostic export lost its safe header")
	}
	for _, preserved := range []string{
		"canary-phase-first", "canary-phase-second", "[redacted]", "canary source=",
		"canary request failed:", "Get", "connection refused", `"port":443`,
	} {
		if !bytes.Contains(payload, []byte(preserved)) {
			t.Fatalf("diagnostic export lost %q", preserved)
		}
	}
	for name, before := range retained {
		if !bytes.Contains(payload, []byte(fmt.Sprintf("\n--- %s ---\n", name))) {
			t.Fatal("diagnostic export lost a retained section label")
		}
		after, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read retained source after export: %v", err)
		}
		if !bytes.Equal(after, before) {
			t.Fatal("diagnostic export changed retained source bytes")
		}
	}
}
