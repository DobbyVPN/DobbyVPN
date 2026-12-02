package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"core/clientserver/controljson"
	"core/sessionapi"
	"core/sessionapi/mobilebinding"
	"core/sessionapi/wire"
)

func lifecycleClient(t *testing.T, handle func(controljson.Request) string) controljson.Client {
	t.Helper()
	return controljson.Client{Dial: func(context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			line, err := bufio.NewReader(server).ReadBytes('\n')
			if err != nil {
				return
			}
			var request controljson.Request
			if json.Unmarshal(line, &request) != nil {
				return
			}
			_, _ = server.Write(append([]byte(handle(request)), '\n'))
		}()
		return client, nil
	}}
}
func responseJSON(value any) string {
	raw, _ := json.Marshal(wire.Response[any]{OK: true, Result: value})
	return string(raw)
}
func TestConnectionWaitRequiresAcceptedActivation(t *testing.T) {
	for _, replacement := range []bool{false, true} {
		t.Run(map[bool]string{false: "candidate", true: "same-profile replacement"}[replacement], func(t *testing.T) {
			var stops atomic.Int32
			activation := uint64(7)
			if replacement {
				activation++
			}
			snapshot := wire.Snapshot{Profiles: []wire.Profile{}, ProtocolVersion: wire.ProtocolVersion, SessionID: "session", Generation: 2, ActivationID: activation, State: "CONNECTED", ActiveMode: "PROFILE_INDEX", ActiveIndex: 0}
			client := lifecycleClient(t, func(request controljson.Request) string {
				if request.Method == "Stop" {
					stops.Add(1)
				}
				return responseJSON(snapshot)
			})
			result := waitForConnection(context.Background(), client, "session", wire.Generation{Generation: 1, ActivationID: 7})
			expected := exitOK
			if replacement {
				expected = exitConflict
			}
			if result != expected || stops.Load() != 0 {
				t.Fatalf("wait result=%d stops=%d", result, stops.Load())
			}
		})
	}
}

type blockedCandidateRuntime struct {
	starts  atomic.Int32
	entered chan struct{}
}

func (r *blockedCandidateRuntime) Start(ctx context.Context, _ sessionapi.SessionRef, _ sessionapi.RuntimeProfile) (sessionapi.RuntimeLease, error) {
	if r.starts.Add(1) == 1 {
		return nil, errors.New("first candidate unavailable")
	}
	close(r.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}
func TestCanceledCLIStopsBlockedSecondCandidate(t *testing.T) {
	runtime := &blockedCandidateRuntime{entered: make(chan struct{})}
	manager := sessionapi.NewManager(sessionapi.ManagerOptions{Runtime: runtime})
	snapshot, _ := manager.Snapshot(context.Background(), "")
	const config = "[[Outline]]\nServer='vpn.invalid'\nPort=443\nPassword='synthetic'\n\n"
	configured, err := manager.Configure(context.Background(), snapshot.SessionID, snapshot.Sequence, []byte(config+config))
	if err != nil {
		t.Fatal(err)
	}
	started, err := manager.Start(context.Background(), snapshot.SessionID, configured.Sequence, sessionapi.StartTarget{Mode: sessionapi.AutoSelect})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-runtime.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("second candidate did not start")
	}
	binding := mobilebinding.NewForDesktop(manager)
	var stoppedGeneration atomic.Uint64
	client := lifecycleClient(t, func(request controljson.Request) string {
		reply := binding.CallJSON(context.Background(), request.Method, request.Params)
		if request.Method == "Stop" {
			var response wire.Response[wire.Generation]
			_ = json.Unmarshal([]byte(reply), &response)
			if response.OK {
				stoppedGeneration.Store(response.Result.Generation)
			}
		}
		return reply
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := waitForConnection(ctx, client, snapshot.SessionID, wire.Generation{Generation: started.Generation, ActivationID: started.ActivationID}); got == exitOK {
		t.Fatal("canceled wait succeeded")
	}
	after, err := manager.Snapshot(context.Background(), snapshot.SessionID)
	if err != nil || !after.CleanupComplete || after.VPNActive || stoppedGeneration.Load() <= started.Generation {
		t.Fatalf("candidate cleanup=%+v stop generation=%d err=%v", after, stoppedGeneration.Load(), err)
	}
}
func TestCleanupPollsGenerationReturnedByStop(t *testing.T) {
	var polls atomic.Int32
	client := lifecycleClient(t, func(request controljson.Request) string {
		if request.Method == "Stop" {
			var guard struct {
				ActivationID uint64 `json:"activation_id"`
			}
			_ = json.Unmarshal(request.Params, &guard)
			if guard.ActivationID != 7 {
				t.Error("cleanup omitted activation precondition")
			}
			return responseJSON(wire.Generation{Generation: 3})
		}
		count := polls.Add(1)
		return responseJSON(wire.Snapshot{Profiles: []wire.Profile{}, ProtocolVersion: wire.ProtocolVersion, ActivationID: 7, Generation: 3, State: "STOPPING", CleanupComplete: count >= 3})
	})
	if err := cleanupSession(client, "session", 1, 7); err != nil {
		t.Fatal(err)
	}
	if polls.Load() != 3 {
		t.Fatalf("cleanup did not wait for returned generation: polls=%d", polls.Load())
	}
}

func TestExplicitActivationStopFollowsRecoveryAndRejectsReplacement(t *testing.T) {
	options, message := parseStopOptions([]string{"--session-id", "session", "--generation", "3", "--activation-id", "7"})
	if message != "" {
		t.Fatal(message)
	}
	for _, replacement := range []bool{false, true} {
		var stops atomic.Int32
		client := lifecycleClient(t, func(request controljson.Request) string {
			if request.Method == "Stop" {
				var params struct {
					Generation   uint64 `json:"generation"`
					ActivationID uint64 `json:"activation_id"`
				}
				if err := json.Unmarshal(request.Params, &params); err != nil {
					t.Error(err)
				}
				if params.Generation != 4 || params.ActivationID != 7 {
					t.Errorf("wrong Stop guards: %+v", params)
				}
				stops.Add(1)
				return responseJSON(wire.Generation{Generation: 4})
			}
			activation := uint64(7)
			if replacement {
				activation++
			}
			snapshot := wire.Snapshot{Profiles: []wire.Profile{}, ProtocolVersion: wire.ProtocolVersion, SessionID: "session", Generation: 4, ActivationID: activation, State: "CONNECTED", VPNActive: true, PrimaryAction: "STOP"}
			if stops.Load() != 0 {
				snapshot.CleanupComplete = true
				snapshot.VPNActive = false
				snapshot.State = "IDLE"
			}
			return responseJSON(snapshot)
		})
		result := options.stop(context.Background(), client)
		expected := exitOK
		if replacement {
			expected = exitConflict
		}
		if result != expected || stops.Load() != map[bool]int32{false: 1, true: 0}[replacement] {
			t.Fatalf("stop result=%d calls=%d replacement=%v", result, stops.Load(), replacement)
		}
	}
}
