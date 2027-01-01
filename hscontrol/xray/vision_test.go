// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package xray

import (
	"bytes"
	"io"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVisionConnPaddingAndChaff(t *testing.T) {
	cRaw, sRaw := net.Pipe()
	defer cRaw.Close()
	defer sRaw.Close()

	// Capture wire byte count from client -> server before VisionConn decodes.
	type capConn struct {
		net.Conn
		written int64
	}
	wire := &capConn{Conn: cRaw}
	var wireWrite func([]byte) (int, error)
	wireWrite = func(p []byte) (int, error) {
		n, err := cRaw.Write(p)
		wire.written += int64(n)
		return n, err
	}
	cWrap := &funcWriteConn{Conn: cRaw, writeFn: wireWrite}

	vcClient := NewVisionConn(cWrap, false)
	vcServer := NewVisionConn(sRaw, false)
	defer vcClient.Close()
	defer vcServer.Close()

	// 1. Short TLS-like ClientHello payload must be padded to [900..1400] bytes on wire.
	tlsLike := append([]byte{0x16, 0x03, 0x01, 0x00, 0x20}, bytes.Repeat([]byte{0xab}, 32)...)
	errCh := make(chan error, 1)
	go func() {
		if err := vcClient.WriteChaff(); err != nil {
			errCh <- err
			return
		}
		_, err := vcClient.Write(tlsLike)
		errCh <- err
	}()

	got := make([]byte, len(tlsLike))
	_, err := io.ReadFull(vcServer, got)
	require.NoError(t, err)
	require.NoError(t, <-errCh)
	assert.Equal(t, tlsLike, got, "VisionConn must strip chaff and padding transparently")
	assert.GreaterOrEqual(t, wire.written, int64(visionPadMinTarget+visionHeaderLen), "wire bytes must hide short TLS-in-TLS payload length")

	// 2. Large (>16 KiB) stream chunks cleanly and CloseWrite produces EOF.
	big := bytes.Repeat([]byte("V"), 40*1024+137)
	go func() {
		_, err := vcClient.Write(big)
		if err == nil {
			_ = vcClient.CloseWrite()
		}
		errCh <- err
	}()

	received, err := io.ReadAll(vcServer)
	require.NoError(t, err)
	require.NoError(t, <-errCh)
	assert.Equal(t, big, received)
}

type funcWriteConn struct {
	net.Conn
	writeFn func([]byte) (int, error)
}

func (f *funcWriteConn) Write(p []byte) (int, error) {
	return f.writeFn(p)
}
