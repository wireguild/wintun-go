//go:build windows

/* SPDX-License-Identifier: MIT
 *
 * Copyright (C) 2017-2021 WireGuard LLC. All Rights Reserved.
 */

package wintun

import (
	"fmt"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Session copies refer to the same ring. Call End when finished.
type Session struct{ *sessionState }

type sessionState struct {
	handle  uintptr
	adapter *adapterState
	// The high bit blocks new acquisitions. Each native call holds a reference
	// until it returns, or until its packet is sent or released.
	refs atomic.Uint32
}

const ended uint32 = 1 << 31

const (
	PacketSizeMax   = 0xffff    // Maximum packet size
	RingCapacityMin = 0x20000   // Minimum ring capacity (128 kiB)
	RingCapacityMax = 0x4000000 // Maximum ring capacity (64 MiB)
)

// Packet with data
type Packet struct {
	Next *Packet              // Pointer to next packet in queue
	Size uint32               // Size of packet (max WINTUN_MAX_IP_PACKET_SIZE)
	Data *[PacketSizeMax]byte // Pointer to layer 3 IPv4 or IPv6 packet
}

var (
	procWintunAllocateSendPacket   = modwintun.NewProc("WintunAllocateSendPacket")
	procWintunEndSession           = modwintun.NewProc("WintunEndSession")
	procWintunGetReadWaitEvent     = modwintun.NewProc("WintunGetReadWaitEvent")
	procWintunReceivePacket        = modwintun.NewProc("WintunReceivePacket")
	procWintunReleaseReceivePacket = modwintun.NewProc("WintunReleaseReceivePacket")
	procWintunSendPacket           = modwintun.NewProc("WintunSendPacket")
	procWintunStartSession         = modwintun.NewProc("WintunStartSession")
)

// StartSession requires a power-of-two capacity in [RingCapacityMin, RingCapacityMax].
func (wintun *Adapter) StartSession(capacity uint32) (Session, error) {
	if capacity < RingCapacityMin || capacity > RingCapacityMax || capacity&(capacity-1) != 0 {
		return Session{}, windows.ERROR_INVALID_PARAMETER
	}
	if wintun == nil || wintun.adapterState == nil {
		return Session{}, windows.ERROR_INVALID_HANDLE
	}
	a := wintun.adapterState
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closing {
		return Session{}, windows.ERROR_INVALID_HANDLE
	}
	r0, _, e1 := syscall.Syscall(procWintunStartSession.Addr(), 2, a.handle, uintptr(capacity), 0)
	if r0 == 0 {
		return Session{}, e1
	}
	a.sessions++
	return Session{&sessionState{handle: r0, adapter: a}}, nil
}

func (s Session) acquire() bool {
	if s.sessionState == nil {
		return false
	}
	for {
		n := s.refs.Load()
		if n&ended != 0 {
			return false
		}
		if s.refs.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

func (s Session) release() {
	if s.refs.Add(^uint32(0)) == ended {
		s.finish()
	}
}

// End stops new operations. The ring remains valid until all outstanding
// packets have been sent or released. Repeated calls are safe.
func (s Session) End() {
	if s.sessionState != nil && s.refs.Or(ended) == 0 {
		s.finish()
	}
}

func (s Session) finish() {
	syscall.Syscall(procWintunEndSession.Addr(), 1, s.handle, 0, 0)
	a := s.adapter
	s.adapter = nil
	a.mu.Lock()
	a.sessions--
	a.closeIfIdle()
	a.mu.Unlock()
}

// ReadWaitEvent returns a borrowed handle or zero after End. Stop all waits
// before calling End. Never close the handle yourself.
func (s Session) ReadWaitEvent() windows.Handle {
	if !s.acquire() {
		return 0
	}
	defer s.release()
	r0, _, _ := syscall.Syscall(procWintunGetReadWaitEvent.Addr(), 1, s.handle, 0, 0)
	return windows.Handle(r0)
}

// InvalidPacketSizeError means Wintun returned a packet with an invalid
// length. ReceivePacket has already released it. A native ERROR_INVALID_DATA
// is returned unchanged and does not indicate a consumed packet.
type InvalidPacketSizeError struct {
	Size uint32
}

func (e *InvalidPacketSizeError) Error() string {
	return fmt.Sprintf("wintun: invalid received packet size %d (expected 1..%d)", e.Size, PacketSizeMax)
}

// PacketSize returns the length reported by Wintun.
func (e *InvalidPacketSizeError) PacketSize() uint32 { return e.Size }

func (e *InvalidPacketSizeError) Unwrap() error { return windows.ERROR_INVALID_DATA }

// A native callback may grow the calling goroutine stack. Keep the output
// word off that stack, with a separate slot for each concurrent call.
var receiveSizes = sync.Pool{New: func() any { return new(uint32) }}

// ReceivePacket borrows a packet. Call ReleaseReceivePacket exactly once on success.
// On error, no packet needs releasing. See InvalidPacketSizeError.
func (s Session) ReceivePacket() ([]byte, error) {
	if !s.acquire() {
		return nil, windows.ERROR_INVALID_HANDLE
	}
	out := receiveSizes.Get().(*uint32)
	*out = 0
	addr, _, errno := syscall.Syscall(procWintunReceivePacket.Addr(), 2, s.handle, uintptr(unsafe.Pointer(out)), 0)
	size := *out
	receiveSizes.Put(out)
	return s.finishReceive(addr, size, errno)
}

// finishReceive transfers the call reference to the packet on success.
func (s Session) finishReceive(addr uintptr, size uint32, errno syscall.Errno) ([]byte, error) {
	if addr == 0 {
		s.release()
		return nil, errno
	}
	if size == 0 || size > PacketSizeMax {
		syscall.Syscall(procWintunReleaseReceivePacket.Addr(), 2, s.handle, addr, 0)
		s.release()
		return nil, &InvalidPacketSizeError{Size: size}
	}
	return unsafe.Slice((*byte)(unsafe.Pointer(addr)), size), nil
}

// ReleaseReceivePacket returns an unmodified slice from this session's ReceivePacket.
func (s Session) ReleaseReceivePacket(packet []byte) {
	if len(packet) == 0 || len(packet) > PacketSizeMax || s.sessionState == nil || s.refs.Load()&^ended == 0 {
		return
	}
	syscall.Syscall(procWintunReleaseReceivePacket.Addr(), 2, s.handle, uintptr(unsafe.Pointer(&packet[0])), 0)
	s.release()
}

// AllocateSendPacket borrows a packet. Call SendPacket exactly once on success.
func (s Session) AllocateSendPacket(packetSize int) ([]byte, error) {
	if packetSize <= 0 || packetSize > PacketSizeMax {
		return nil, windows.ERROR_INVALID_PARAMETER
	}
	if !s.acquire() {
		return nil, windows.ERROR_INVALID_HANDLE
	}
	r0, _, e1 := syscall.Syscall(procWintunAllocateSendPacket.Addr(), 2, s.handle, uintptr(packetSize), 0)
	if r0 == 0 {
		s.release()
		return nil, e1
	}
	return unsafe.Slice((*byte)(unsafe.Pointer(r0)), packetSize), nil
}

// SendPacket submits the original slice from this session's AllocateSendPacket.
func (s Session) SendPacket(packet []byte) {
	if len(packet) == 0 || len(packet) > PacketSizeMax || s.sessionState == nil || s.refs.Load()&^ended == 0 {
		return
	}
	syscall.Syscall(procWintunSendPacket.Addr(), 2, s.handle, uintptr(unsafe.Pointer(&packet[0])), 0)
	s.release()
}
