//go:build linux || darwin

package runtime

import (
	"testing"
	"time"
)

func TestOwnerTelemetryCountsOperationPayloadAndOpenLatency(t *testing.T) {
	js := newFakeJS(t)
	_, client, _, ctx := startAuthTestOwner(t, js, nil)

	op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=hello"})
	if err != nil {
		t.Fatalf("open exec: %v", err)
	}
	out, _, _, err := collectOp(t, op)
	if err != nil || out != "hello" {
		t.Fatalf("exec = %q, %v", out, err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		status, err := client.Status(ctx)
		if err != nil {
			t.Fatalf("status: %v", err)
		}
		if status.Telemetry == nil {
			t.Fatal("status omitted telemetry")
		}
		if status.Telemetry.Traffic.InBytesTotal >= uint64(len("hello")) &&
			status.Telemetry.Latency != nil && status.Telemetry.Latency.Open != nil {
			if status.Telemetry.Traffic.OutBytesTotal != 0 {
				t.Fatalf("exec without stdin reported outbound payload: %+v", status.Telemetry.Traffic)
			}
			if status.Telemetry.Load.PeakActive < 1 ||
				status.Telemetry.Load.PeakByKind[string(OpExec)] < 1 {
				t.Fatalf("exec peak load = %+v", status.Telemetry.Load)
			}
			if active := status.ActiveByKind[string(OpExec)]; active != 0 {
				t.Fatalf("finished exec still active: %+v", status.ActiveByKind)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("operation telemetry = %+v", status.Telemetry)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
