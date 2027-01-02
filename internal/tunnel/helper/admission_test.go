//go:build linux || darwin

package helper

import (
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
)

func TestConnectionAdmissionReservesOneProbeOutsideDataLimit(t *testing.T) {
	s := &Server{cfg: Config{MaxConnections: 2}}
	releaseFirst, ok := s.admitConnection(rpc.OpExec)
	if !ok {
		t.Fatal("first data connection denied")
	}
	releaseSecond, ok := s.admitConnection(rpc.OpTCP)
	if !ok {
		t.Fatal("second data connection denied")
	}
	if _, ok := s.admitConnection(rpc.OpPTY); ok {
		t.Fatal("data connection above MaxConnections admitted")
	}

	// The probe slot remains available at full data capacity and admits only
	// one probe at a time.
	releaseProbe, ok := s.admitConnection(rpc.OpPing)
	if !ok {
		t.Fatal("probe denied at full data capacity")
	}
	if _, ok := s.admitConnection(rpc.OpPing); ok {
		t.Fatal("second concurrent probe admitted")
	}
	releaseProbe()
	releaseProbeAgain, ok := s.admitConnection(rpc.OpPing)
	if !ok {
		t.Fatal("probe slot not released")
	}
	releaseProbeAgain()

	// Shutdown is not a data operation and must remain usable when full.
	if _, ok := s.admitConnection(rpc.OpShutdown); !ok {
		t.Fatal("shutdown denied at full data capacity")
	}

	releaseFirst()
	releaseThird, ok := s.admitConnection(rpc.OpStdio)
	if !ok {
		t.Fatal("data slot not released")
	}
	releaseThird()
	releaseSecond()
}
