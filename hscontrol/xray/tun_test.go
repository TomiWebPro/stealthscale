// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package xray

import (
	"context"
	"encoding/binary"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tailscale/wireguard-go/tun"
	"github.com/tomiwebpro/stealthscale/hscontrol/types"
)

type memTUNDevice struct {
	inbound  chan []byte
	outbound chan []byte
	events   chan tun.Event
	closeMu  sync.Once
	closed   chan struct{}
}

func newMemTUNDevice() *memTUNDevice {
	return &memTUNDevice{
		inbound:  make(chan []byte, 32),
		outbound: make(chan []byte, 32),
		events:   make(chan tun.Event, 4),
		closed:   make(chan struct{}),
	}
}

func (m *memTUNDevice) File() *os.File        { return nil }
func (m *memTUNDevice) MTU() (int, error)     { return 1280, nil }
func (m *memTUNDevice) Name() (string, error) { return "memtun0", nil }
func (m *memTUNDevice) Events() <-chan tun.Event {
	return m.events
}
func (m *memTUNDevice) BatchSize() int { return 1 }
func (m *memTUNDevice) Close() error {
	m.closeMu.Do(func() {
		close(m.closed)
		close(m.events)
	})
	return nil
}
func (m *memTUNDevice) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	select {
	case <-m.closed:
		return 0, net.ErrClosed
	case pkt := <-m.inbound:
		n := copy(bufs[0][offset:], pkt)
		sizes[0] = n
		return 1, nil
	}
}
func (m *memTUNDevice) Write(bufs [][]byte, offset int) (int, error) {
	for _, b := range bufs {
		pkt := make([]byte, len(b)-offset)
		copy(pkt, b[offset:])
		select {
		case <-m.closed:
			return 0, net.ErrClosed
		case m.outbound <- pkt:
		}
	}
	return len(bufs), nil
}

func ipv4Checksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i : i+2]))
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

func buildIPv4UDP(srcIP, dstIP net.IP, srcPort, dstPort uint16, payload []byte) []byte {
	udpLen := 8 + len(payload)
	totalLen := 20 + udpLen
	pkt := make([]byte, totalLen)
	pkt[0] = 0x45 // IPv4, IHL=5
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	pkt[8] = 64
	pkt[9] = 17 // UDP
	copy(pkt[12:16], srcIP.To4())
	copy(pkt[16:20], dstIP.To4())
	binary.BigEndian.PutUint16(pkt[10:12], ipv4Checksum(pkt[:20]))
	binary.BigEndian.PutUint16(pkt[20:22], srcPort)
	binary.BigEndian.PutUint16(pkt[22:24], dstPort)
	binary.BigEndian.PutUint16(pkt[24:26], uint16(udpLen))
	copy(pkt[28:], payload)
	// Leave UDP checksum 0 (valid per RFC 768 for IPv4).
	return pkt
}

func TestTUNBridgeRequiresRealityAndTunnelsDNSOverVision(t *testing.T) {
	dev := newMemTUNDevice()
	defer dev.Close()

	// Must fail closed on non-Reality VLESS config.
	_, err := NewTUNBridge(dev, TUNBridgeConfig{
		VLESS: &VLESSConfig{
			ID:       "00000000-0000-4000-8000-000000000001",
			Address:  "127.0.0.1",
			Port:     443,
			Security: "none",
		},
	})
	assert.ErrorIs(t, err, errRealityRequired)

	// Start mock UDP DNS server on loopback.
	dnsPC, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer dnsPC.Close()
	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, rerr := dnsPC.ReadFrom(buf)
			if rerr != nil {
				return
			}
			resp := make([]byte, n)
			copy(resp, buf[:n])
			if n >= 4 {
				resp[2] = 0x81
				resp[3] = 0x80
			}
			_, _ = dnsPC.WriteTo(resp, addr)
		}
	}()

	// Start a VLESS exit server (allow_insecure test transport over loopback).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	srv, err := NewServer(&types.XRayConfig{
		Enabled:        true,
		ListenAddr:     "127.0.0.1",
		BaseListenPort: port,
		MaxListenPort:  port,
		Security:       "none",
		Timeout:        10 * time.Second,
		ExitNode: types.ExitNodeConfig{
			Enabled:      true,
			AllowPrivate: true,
			AllowDNS:     true,
			DNSUpstream:  dnsPC.LocalAddr().String(),
			DialTimeout:  3 * time.Second,
		},
	}, func(net.Conn) {})
	require.NoError(t, err)
	srvCtx, cancelSrv := context.WithCancel(context.Background())
	defer cancelSrv()
	nodeCfg, err := srv.EnsureNodeListener(srvCtx, types.NodeID(1), nil)
	require.NoError(t, err)
	defer func() { _ = srv.Shutdown(context.Background()) }()

	nodeCfg.Flow = "xtls-rprx-vision"

	bridge, err := NewTUNBridge(dev, TUNBridgeConfig{
		VLESS:                  nodeCfg,
		AllowInsecureTransport: true,
		DialTimeout:            3 * time.Second,
	})
	require.NoError(t, err)

	tunCtx, cancelTUN := context.WithCancel(context.Background())
	defer cancelTUN()
	go func() { _ = bridge.Run(tunCtx) }()

	// 1. Non-DNS UDP packet (port 12345) must be dropped fail-closed.
	dev.inbound <- buildIPv4UDP(net.IPv4(198, 18, 0, 2), net.IPv4(198, 18, 0, 100), 40000, 12345, []byte("drop-me"))
	select {
	case pkt := <-dev.outbound:
		t.Fatalf("expected non-DNS UDP to be dropped fail-closed, got %d bytes", len(pkt))
	case <-time.After(150 * time.Millisecond):
	}

	// 2. Port-53 DNS UDP query must route over VLESS+Vision and return a reply packet.
	dnsQuery := []byte{
		0xde, 0xad, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x07, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 0x03, 'c', 'o', 'm', 0x00,
		0x00, 0x01, 0x00, 0x01,
	}
	dev.inbound <- buildIPv4UDP(net.IPv4(198, 18, 0, 2), net.IPv4(1, 1, 1, 1), 41000, 53, dnsQuery)
	select {
	case respPkt := <-dev.outbound:
		require.GreaterOrEqual(t, len(respPkt), 32)
		dnsPayload := respPkt[28:]
		assert.Equal(t, uint16(0xdead), binary.BigEndian.Uint16(dnsPayload[:2]))
		assert.Equal(t, byte(0x81), dnsPayload[2])
		assert.Equal(t, byte(0x80), dnsPayload[3])
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for DNS reply over TUN -> VLESS+Vision")
	}
}
