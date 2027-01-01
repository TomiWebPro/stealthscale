// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package xray

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/tailscale/wireguard-go/tun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

const (
	defaultTUNMTU       = 1280
	defaultTUNNICID     = tcpip.NICID(1)
	defaultTUNMaxTCP    = 512
	defaultTUNDNSPort   = uint16(53)
	tunPacketOffset     = 16 // wireguard-go recommends offset space for OS headers
	tunChannelQueueSize = 512
)

// TUNBridgeConfig configures a kernel TUN interface bridged through gVisor
// netstack directly into VLESS+Reality (with Vision padding/chaff). Every TCP
// flow tunnels through DialVLESSTCP, DNS UDP queries tunnel through
// QueryDNSOverVLESS, and all other UDP traffic is dropped fail-closed.
type TUNBridgeConfig struct {
	VLESS                  *VLESSConfig
	InterfaceName          string // e.g. "stscale0" (Linux), "utun" (macOS), "StealthScale" (Windows)
	MTU                    int    // Default: 1280
	DNSPort                uint16 // Default: 53
	AllowInsecureTransport bool
	DialTimeout            time.Duration
}

// TUNBridge pumps IP packets between a tun.Device and a user-space gVisor
// TCP/IP stack that forwards flows exclusively over VLESS+Reality.
type TUNBridge struct {
	dev     tun.Device
	cfg     TUNBridgeConfig
	ipStack *stack.Stack
	linkEP  *channel.Endpoint
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// OpenTUN creates a real OS kernel TUN interface (Linux /dev/net/tun, macOS
// utun, Windows Wintun, FreeBSD tun) and wraps it in a TUNBridge. Requires
// appropriate OS privileges (CAP_NET_ADMIN/root on Unix, Administrator +
// wintun.dll on Windows).
func OpenTUN(cfg TUNBridgeConfig) (*TUNBridge, error) {
	if cfg.MTU <= 0 {
		cfg.MTU = defaultTUNMTU
	}
	name := cfg.InterfaceName
	if name == "" {
		name = "stscale0"
	}
	dev, err := tun.CreateTUN(name, cfg.MTU)
	if err != nil {
		return nil, fmt.Errorf("creating TUN interface %q (requires root/CAP_NET_ADMIN on Unix or Administrator+wintun.dll on Windows): %w", name, err)
	}
	bridge, err := NewTUNBridge(dev, cfg)
	if err != nil {
		_ = dev.Close()
		return nil, err
	}
	return bridge, nil
}

// NewTUNBridge attaches a gVisor netstack to an existing tun.Device (allowing
// both OS TUN devices and in-memory test devices). Fails closed unless
// security=reality_xtls with a valid pbk is provided (or AllowInsecureTransport
// is explicitly set for testing).
func NewTUNBridge(dev tun.Device, cfg TUNBridgeConfig) (*TUNBridge, error) {
	if dev == nil {
		return nil, fmt.Errorf("nil TUN device")
	}
	if cfg.VLESS == nil {
		return nil, fmt.Errorf("nil VLESS config")
	}
	if err := cfg.VLESS.Validate(); err != nil {
		return nil, err
	}
	sec := normalizeListenerSecurity(cfg.VLESS.Security)
	if !cfg.AllowInsecureTransport && (sec != "reality_xtls" || cfg.VLESS.PublicKey == "") {
		return nil, errRealityRequired
	}
	if cfg.MTU <= 0 {
		if m, err := dev.MTU(); err == nil && m > 0 {
			cfg.MTU = m
		} else {
			cfg.MTU = defaultTUNMTU
		}
	}
	if cfg.DNSPort == 0 {
		cfg.DNSPort = defaultTUNDNSPort
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultExitDialTO
	}

	s := stack.New(stack.Options{
		NetworkProtocols: []stack.NetworkProtocolFactory{
			ipv4.NewProtocol,
			ipv6.NewProtocol,
		},
		TransportProtocols: []stack.TransportProtocolFactory{
			tcp.NewProtocol,
			udp.NewProtocol,
		},
	})
	linkEP := channel.New(tunChannelQueueSize, uint32(cfg.MTU), "")
	if tcpipErr := s.CreateNIC(defaultTUNNICID, linkEP); tcpipErr != nil {
		s.Close()
		return nil, fmt.Errorf("gvisor CreateNIC: %s", tcpipErr)
	}
	// Accept packets addressed to any destination IP routed into the TUN.
	if tcpipErr := s.SetPromiscuousMode(defaultTUNNICID, true); tcpipErr != nil {
		s.Close()
		return nil, fmt.Errorf("gvisor SetPromiscuousMode: %s", tcpipErr)
	}
	if tcpipErr := s.SetSpoofing(defaultTUNNICID, true); tcpipErr != nil {
		s.Close()
		return nil, fmt.Errorf("gvisor SetSpoofing: %s", tcpipErr)
	}
	s.SetRouteTable([]tcpip.Route{
		{Destination: header.IPv4EmptySubnet, NIC: defaultTUNNICID},
		{Destination: header.IPv6EmptySubnet, NIC: defaultTUNNICID},
	})

	b := &TUNBridge{
		dev:     dev,
		cfg:     cfg,
		ipStack: s,
		linkEP:  linkEP,
	}

	tcpFwd := tcp.NewForwarder(s, 0, defaultTUNMaxTCP, b.handleTCPForward)
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, tcpFwd.HandlePacket)

	udpFwd := udp.NewForwarder(s, b.handleUDPForward)
	s.SetTransportProtocolHandler(udp.ProtocolNumber, udpFwd.HandlePacket)

	return b, nil
}

// Name returns the underlying TUN interface name.
func (b *TUNBridge) Name() (string, error) {
	return b.dev.Name()
}

// Run pumps packets between the TUN device and the VLESS+Reality tunnel until
// ctx is cancelled or the device closes.
func (b *TUNBridge) Run(ctx context.Context) error {
	b.ctx, b.cancel = context.WithCancel(ctx)
	defer b.Close()

	// Outbound loop: gVisor stack -> TUN device.
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.pumpStackToTUN()
	}()

	// Inbound loop: TUN device -> gVisor stack.
	batchSize := b.dev.BatchSize()
	if batchSize <= 0 {
		batchSize = 1
	}
	bufs := make([][]byte, batchSize)
	sizes := make([]int, batchSize)
	for i := range bufs {
		bufs[i] = make([]byte, b.cfg.MTU+tunPacketOffset+64)
	}

	for {
		select {
		case <-b.ctx.Done():
			b.wg.Wait()
			return nil
		default:
		}
		n, err := b.dev.Read(bufs, sizes, tunPacketOffset)
		if err != nil {
			if b.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				b.wg.Wait()
				return nil
			}
			return fmt.Errorf("reading TUN device: %w", err)
		}
		for i := range n {
			pkt := bufs[i][tunPacketOffset : tunPacketOffset+sizes[i]]
			if len(pkt) == 0 {
				continue
			}
			var proto tcpip.NetworkProtocolNumber
			switch header.IPVersion(pkt) {
			case header.IPv4Version:
				proto = ipv4.ProtocolNumber
			case header.IPv6Version:
				proto = ipv6.ProtocolNumber
			default:
				continue
			}
			pb := stack.NewPacketBuffer(stack.PacketBufferOptions{
				Payload: buffer.MakeWithData(pkt),
			})
			b.linkEP.InjectInbound(proto, pb)
			pb.DecRef()
		}
	}
}

func (b *TUNBridge) pumpStackToTUN() {
	for {
		pkt := b.linkEP.ReadContext(b.ctx)
		if pkt == nil {
			return
		}
		view := pkt.ToView()
		raw := view.AsSlice()
		out := make([]byte, tunPacketOffset+len(raw))
		copy(out[tunPacketOffset:], raw)
		view.Release()
		pkt.DecRef()
		_, _ = b.dev.Write([][]byte{out}, tunPacketOffset)
	}
}

// Close shuts down the gVisor stack and TUN device.
func (b *TUNBridge) Close() {
	if b.cancel != nil {
		b.cancel()
	}
	b.linkEP.Close()
	_ = b.dev.Close()
	b.ipStack.Close()
}

func (b *TUNBridge) handleTCPForward(r *tcp.ForwarderRequest) {
	id := r.ID()
	targetAddr, ok := tcpipAddrPort(id.LocalAddress, id.LocalPort)
	if !ok {
		r.Complete(true)
		return
	}

	var wq waiter.Queue
	ep, err := r.CreateEndpoint(&wq)
	if err != nil {
		r.Complete(true)
		return
	}
	r.Complete(false)

	go func() {
		localConn := gonet.NewTCPConn(&wq, ep)
		defer localConn.Close()

		dialCtx, cancel := context.WithTimeout(b.ctx, b.cfg.DialTimeout)
		defer cancel()
		upstream, derr := DialVLESSTCPWithOptions(dialCtx, b.cfg.VLESS, targetAddr, b.cfg.AllowInsecureTransport)
		if derr != nil {
			log.Debug().Msg("xray tun: VLESS TCP dial failed (fail-closed, no direct fallback)")
			return
		}
		defer upstream.Close()
		relayBidirectional(localConn, upstream)
	}()
}

func (b *TUNBridge) handleUDPForward(r *udp.ForwarderRequest) bool {
	id := r.ID()
	if id.LocalPort != b.cfg.DNSPort {
		// Fail-closed: drop non-DNS UDP instead of leaking directly off the host.
		return true
	}

	var wq waiter.Queue
	ep, err := r.CreateEndpoint(&wq)
	if err != nil {
		return true
	}
	go func() {
		conn := gonet.NewUDPConn(&wq, ep)
		defer conn.Close()

		buf := make([]byte, maxDNSQuerySize)
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, err := conn.Read(buf)
		if err != nil || n == 0 {
			return
		}
		query := buf[:n]

		qCtx, cancel := context.WithTimeout(b.ctx, b.cfg.DialTimeout)
		defer cancel()
		resp, qerr := queryDNSWithOptions(qCtx, b.cfg.VLESS, query, b.cfg.AllowInsecureTransport)
		if qerr != nil {
			resp = dnsServFail(query)
		}
		if len(resp) > 0 {
			_, _ = conn.Write(resp)
		}
	}()
	return true
}

func tcpipAddrPort(addr tcpip.Address, port uint16) (string, bool) {
	if port == 0 {
		return "", false
	}
	ip, ok := netip.AddrFromSlice(addr.AsSlice())
	if !ok {
		return "", false
	}
	return net.JoinHostPort(ip.Unmap().String(), strconv.Itoa(int(port))), true
}

// Helper for verifying raw IPv4 checksums/framing in unit tests is intentionally
// kept out of production; binary import below ensures encoding/binary is clean.
var _ = binary.BigEndian
