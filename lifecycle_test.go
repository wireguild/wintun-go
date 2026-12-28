//go:build windows

package wintun

import (
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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

func TestReceivePacketInvalidSize(t *testing.T) {
	const addr = 0x1234
	for _, size := range []uint32{0, PacketSizeMax + 1, ^uint32(0)} {
		sizeText := strconv.FormatUint(uint64(size), 10)
		t.Run(sizeText, func(t *testing.T) {
			s := Session{&sessionState{handle: 43, adapter: &adapterState{sessions: 1}}}
			var releases, ends int
			stub(t, &procWintunReceivePacket, func(h uintptr, out *uint32) uintptr {
				*out = size
				s.End()
				return addr
			})
			stub(t, &procWintunReleaseReceivePacket, func(h, p uintptr) uintptr {
				if h != s.handle || p != addr || ends != 0 || s.refs.Load() != ended+1 {
					t.Errorf("release handle=%d packet=%x ends=%d refs=%x", h, p, ends, s.refs.Load())
				}
				releases++
				return 0
			})
			stub(t, &procWintunEndSession, func(h uintptr) uintptr {
				ends++
				return 0
			})
			packet, err := s.ReceivePacket()
			var invalid *InvalidPacketSizeError
			if packet != nil || !errors.As(err, &invalid) || invalid.Size != size || invalid.PacketSize() != size {
				t.Fatalf("packet=%v err=%v, want invalid size %d", packet, err, size)
			}
			if !errors.Is(err, windows.ERROR_INVALID_DATA) || !strings.Contains(err.Error(), "size "+sizeText) {
				t.Fatalf("missing error code or size in %v", err)
			}
			if releases != 1 || ends != 1 || s.refs.Load() != ended {
				t.Fatalf("releases=%d ends=%d refs=%x", releases, ends, s.refs.Load())
			}
		})
	}
}

func TestReceiveNativeError(t *testing.T) {
	stub(t, &procWintunReleaseReceivePacket, func(h, p uintptr) uintptr {
		t.Error("released a packet after a failed receive")
		return 0
	})
	s := Session{&sessionState{handle: 43}}
	for _, errno := range []syscall.Errno{windows.ERROR_INVALID_DATA, windows.ERROR_NO_MORE_ITEMS, windows.ERROR_HANDLE_EOF} {
		if !s.acquire() {
			t.Fatal("acquire failed")
		}
		packet, err := s.finishReceive(0, 0, errno)
		if packet != nil || err != errno || s.refs.Load() != 0 {
			t.Fatalf("packet=%v err=%v refs=%d, want native error %v and no refs", packet, err, s.refs.Load(), errno)
		}
	}
}

func TestReceivePacketAfterEmpty(t *testing.T) {
	// Use native memory just like the ring, including under -race/checkptr.
	addr, err := windows.VirtualAlloc(0, PacketSizeMax, windows.MEM_COMMIT|windows.MEM_RESERVE, windows.PAGE_READWRITE)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.VirtualFree(addr, 0, windows.MEM_RELEASE)
	s := Session{&sessionState{handle: 43}}
	var size uint32
	var releases int
	stub(t, &procWintunReceivePacket, func(h uintptr, out *uint32) uintptr {
		*out = size
		return addr
	})
	stub(t, &procWintunReleaseReceivePacket, func(h, p uintptr) uintptr {
		if p != addr {
			t.Errorf("released %x, want %x", p, addr)
		}
		releases++
		return 0
	})
	for i, n := range []uint32{0, 1, 0, PacketSizeMax} {
		size = n
		packet, err := s.ReceivePacket()
		if size == 0 {
			var invalid *InvalidPacketSizeError
			if !errors.As(err, &invalid) || invalid.Size != 0 {
				t.Fatalf("expected empty packet error, got %v", err)
			}
		} else {
			if err != nil || len(packet) != int(size) || s.refs.Load() != 1 || releases != i {
				t.Fatalf("size=%d err=%v refs=%d releases=%d", len(packet), err, s.refs.Load(), releases)
			}
			s.ReleaseReceivePacket(packet)
		}
		if releases != i+1 || s.refs.Load() != 0 {
			t.Fatalf("packet %d: releases=%d refs=%d", i, releases, s.refs.Load())
		}
	}
}
