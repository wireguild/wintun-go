//go:build windows && wintun_integration

package wintun

import (
	"fmt"
	"os"
	"runtime"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWintunLifecycle(t *testing.T) {
	name := fmt.Sprintf("WintunTest-%d", os.Getpid())
	a, err := CreateAdapter(name, "Wintun", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	other, err := OpenAdapter(name)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if luid := a.LUID(); luid == 0 || luid != other.LUID() {
		t.Fatal("adapter LUID mismatch")
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := a.StartSession(RingCapacityMin)
	if err != nil {
		t.Fatal(err)
	}
	defer s.End()
	runtime.GC()
	if s.ReadWaitEvent() == 0 {
		t.Fatal("no read event")
	}
	if p, err := s.ReceivePacket(); err == nil {
		s.ReleaseReceivePacket(p)
	} else if err != windows.ERROR_NO_MORE_ITEMS {
		t.Fatal(err)
	}
	packet, err := s.AllocateSendPacket(40)
	if err != nil {
		t.Fatal(err)
	}
	// Empty IPv6 datagram with no next header.
	clear(packet)
	packet[0], packet[6], packet[7] = 0x60, 59, 1
	err = a.Close()
	copyS := s
	copyS.End()
	s.SendPacket(packet)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AllocateSendPacket(40); err != windows.ERROR_INVALID_HANDLE {
		t.Fatalf("send after End: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
}

// An unsent reservation keeps the consumer from advancing the ring.
// Two maximum-sized packets plus Wintun headers cannot fit in 128 KiB.
func TestWintunFullRing(t *testing.T) {
	a, err := CreateAdapter(fmt.Sprintf("WGRing%d", os.Getpid()), "Wintun", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	s, err := a.StartSession(RingCapacityMin)
	if err != nil {
		t.Fatal(err)
	}
	defer s.End()
	packet, err := s.AllocateSendPacket(PacketSizeMax)
	if err != nil {
		t.Fatal(err)
	}
	clear(packet)
	packet[0], packet[6], packet[7] = 0x60, 59, 1
	extra, err := s.AllocateSendPacket(PacketSizeMax)
	s.SendPacket(packet)
	if err == nil {
		clear(extra)
		s.SendPacket(extra)
	}
	if err != windows.ERROR_BUFFER_OVERFLOW {
		t.Fatalf("expected full ring, got %v", err)
	}
}
