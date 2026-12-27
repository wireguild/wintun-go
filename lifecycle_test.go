//go:build windows

package wintun

import (
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/windows"
)

func TestInvalidSizes(t *testing.T) {
	var a Adapter
	for _, size := range []uint32{0, RingCapacityMin / 2, RingCapacityMin + 1, RingCapacityMax * 2} {
		if _, err := a.StartSession(size); err != windows.ERROR_INVALID_PARAMETER {
			t.Errorf("StartSession(%d): %v", size, err)
		}
	}
	for _, size := range []uint32{RingCapacityMin, RingCapacityMax} {
		if _, err := a.StartSession(size); err != windows.ERROR_INVALID_HANDLE {
			t.Errorf("StartSession(%d): %v", size, err)
		}
	}
	var s Session
	for _, size := range []int{-1, 0, PacketSizeMax + 1} {
		if _, err := s.AllocateSendPacket(size); err != windows.ERROR_INVALID_PARAMETER {
			t.Errorf("AllocateSendPacket(%d): %v", size, err)
		}
	}
	for _, size := range []int{1, PacketSizeMax} {
		if _, err := s.AllocateSendPacket(size); err != windows.ERROR_INVALID_HANDLE {
			t.Errorf("AllocateSendPacket(%d): %v", size, err)
		}
	}
	s.End()
	s.SendPacket(nil)
	s.ReleaseReceivePacket(nil)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
}

// Install native callbacks so these tests need neither a DLL nor admin rights.
// Tests that replace procedures must run serially.
func stub(t *testing.T, proc **lazyProc, callback any) {
	old := *proc
	*proc = &lazyProc{addr: windows.NewCallback(callback)}
	t.Cleanup(func() { *proc = old })
}

func TestConcurrentCloseAndEnd(t *testing.T) {
	var ends, closes atomic.Int32
	stub(t, &procWintunCloseAdapter, func(h uintptr) uintptr {
		if h != 42 || ends.Load() != 1 {
			t.Error("adapter closed before session ended or wrong handle")
		}
		closes.Add(1)
		return 0 // VOID, not a failure
	})
	stub(t, &procWintunStartSession, func(h, capacity uintptr) uintptr { return 43 })
	stub(t, &procWintunEndSession, func(h uintptr) uintptr {
		if h != 43 {
			t.Error("wrong session handle")
		}
		ends.Add(1)
		return 0
	})
	a := newAdapter(42)
	s, err := a.StartSession(RingCapacityMin)
	if err != nil {
		t.Fatal(err)
	}
	if !s.acquire() {
		t.Fatal("failed to hold ring")
	}
	var wg sync.WaitGroup
	for range 32 {
		copyA, copyS := *a, s
		wg.Go(func() {
			if err := copyA.Close(); err != nil {
				t.Error(err)
			}
		})
		wg.Go(copyS.End)
	}
	wg.Wait()
	if closes.Load() != 0 || ends.Load() != 0 {
		t.Fatal("closed with a pending operation")
	}
	if a.LUID() != 0 || s.ReadWaitEvent() != 0 {
		t.Fatal("closed handles accessible")
	}
	if _, err := a.StartSession(RingCapacityMin); err != windows.ERROR_INVALID_HANDLE {
		t.Fatalf("StartSession after Close: %v", err)
	}
	if _, err := s.ReceivePacket(); err != windows.ERROR_INVALID_HANDLE {
		t.Fatalf("ReceivePacket after End: %v", err)
	}
	s.release()
	s.End()
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if closes.Load() != 1 || ends.Load() != 1 {
		t.Fatalf("closes=%d ends=%d", closes.Load(), ends.Load())
	}
}
