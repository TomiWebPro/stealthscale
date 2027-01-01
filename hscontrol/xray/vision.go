// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package xray

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

const (
	// Vision-style frame header: cmd(1) || contentLen(2) || paddingLen(2).
	visionHeaderLen = 5

	visionCmdContinue byte = 0x00 // Padded handshake / TLS-in-TLS protection frame
	visionCmdEnd      byte = 0x01 // Final padded frame before bulk mode / half-close
	visionCmdDirect   byte = 0x02 // Post-handshake bulk frame (small packets still padded)
	visionCmdChaff    byte = 0x03 // Cover/chaff frame dropped silently by receiver

	visionMaxContent       = 16384 // Fits comfortably in uint16 & TLS 1.3 record size
	visionMaxPadding       = 2048
	visionHandshakePackets = 8
	visionPadMinTarget     = 900
	visionPadMaxTarget     = 1400
	visionSmallThreshold   = 512
)

// VisionConn wraps a net.Conn with XTLS-Vision-inspired packet-length padding
// and randomized cover/chaff frames so inner TLS-in-TLS handshakes, DNS queries,
// and small interactive requests do not expose distinctive packet-length
// signatures on the wire.
type VisionConn struct {
	net.Conn

	rmu        sync.Mutex
	readBuf    []byte
	readHeader [visionHeaderLen]byte

	wmu           sync.Mutex
	packetsSent   int
	handshakeDone bool
	writeEnded    bool
	chaffEnabled  bool
	chaffStop     chan struct{}
	chaffOnce     sync.Once
}

// NewVisionConn wraps conn with Vision padding/chaff framing. If enableChaff is
// true, StartChaff may be called (or is started automatically with jittered
// low-rate cover frames during idle gaps).
func NewVisionConn(conn net.Conn, enableChaff bool) *VisionConn {
	vc := &VisionConn{
		Conn:         conn,
		chaffEnabled: enableChaff,
		chaffStop:    make(chan struct{}),
	}
	if enableChaff {
		vc.startChaffLoop()
	}
	return vc
}

func (c *VisionConn) startChaffLoop() {
	go func() {
		for {
			delay := time.Duration(cryptoRandRange(450, 2200)) * time.Millisecond
			t := time.NewTimer(delay)
			select {
			case <-c.chaffStop:
				t.Stop()
				return
			case <-t.C:
			}
			_ = c.WriteChaff()
		}
	}()
}

// StopChaff halts background chaff emission (safe to call multiple times).
func (c *VisionConn) StopChaff() {
	c.chaffOnce.Do(func() {
		close(c.chaffStop)
	})
}

// Close stops background chaff emission and closes the underlying connection.
func (c *VisionConn) Close() error {
	c.StopChaff()
	return c.Conn.Close()
}

// CloseWrite sends a zero-length visionCmdEnd marker and forwards half-close
// to the underlying connection when supported.
func (c *VisionConn) CloseWrite() error {
	c.StopChaff()
	c.wmu.Lock()
	if !c.writeEnded {
		c.writeEnded = true
		_ = c.writeFrameLocked(visionCmdEnd, nil, cryptoRandRange(0, 128))
	}
	c.wmu.Unlock()
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.ErrUnsupported
}

// WriteChaff transmits a randomized pure-padding cover frame that the peer's
// VisionConn silently drops.
func (c *VisionConn) WriteChaff() error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.writeEnded {
		return net.ErrClosed
	}
	return c.writeFrameLocked(visionCmdChaff, nil, cryptoRandRange(32, 320))
}

// Write encodes p into one or more Vision-framed chunks with randomized
// padding hiding handshake and small-message lengths.
func (c *VisionConn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.writeEnded {
		return 0, net.ErrClosed
	}

	total := 0
	for len(p) > 0 {
		chunkLen := len(p)
		if chunkLen > visionMaxContent {
			chunkLen = visionMaxContent
		}
		chunk := p[:chunkLen]
		p = p[chunkLen:]

		cmd, padLen := c.choosePaddingLocked(chunk)
		if err := c.writeFrameLocked(cmd, chunk, padLen); err != nil {
			return total, err
		}
		total += chunkLen
		c.packetsSent++
		if cmd == visionCmdEnd {
			c.handshakeDone = true
		}

		// With ~20% probability during initial/small exchanges, emit a small
		// randomized chaff frame right after the real frame to blur request-
		// response size correlation.
		if c.chaffEnabled && !c.handshakeDone && cryptoRandRange(0, 5) == 0 {
			_ = c.writeFrameLocked(visionCmdChaff, nil, cryptoRandRange(24, 240))
		}
	}
	return total, nil
}

func (c *VisionConn) choosePaddingLocked(chunk []byte) (cmd byte, padLen int) {
	tlsRecord := looksLikeTLSRecord(chunk)
	if !c.handshakeDone && (c.packetsSent < visionHandshakePackets || tlsRecord) {
		if len(chunk) < visionPadMinTarget {
			target := cryptoRandRange(visionPadMinTarget, visionPadMaxTarget)
			padLen = target - len(chunk)
			if padLen > visionMaxPadding {
				padLen = visionMaxPadding
			}
		} else {
			padLen = cryptoRandRange(0, 256)
		}
		if c.packetsSent+1 >= visionHandshakePackets && !tlsRecord {
			return visionCmdEnd, padLen
		}
		return visionCmdContinue, padLen
	}
	if len(chunk) < visionSmallThreshold {
		return visionCmdDirect, cryptoRandRange(48, 448)
	}
	if tlsRecord {
		return visionCmdDirect, cryptoRandRange(64, 384)
	}
	return visionCmdDirect, cryptoRandRange(0, 64)
}

func (c *VisionConn) writeFrameLocked(cmd byte, content []byte, padLen int) error {
	if padLen < 0 {
		padLen = 0
	}
	if padLen > visionMaxPadding {
		padLen = visionMaxPadding
	}
	frame := make([]byte, visionHeaderLen+len(content)+padLen)
	frame[0] = cmd
	binary.BigEndian.PutUint16(frame[1:3], uint16(len(content)))
	binary.BigEndian.PutUint16(frame[3:5], uint16(padLen))
	copy(frame[visionHeaderLen:], content)
	if padLen > 0 {
		if _, err := rand.Read(frame[visionHeaderLen+len(content):]); err != nil {
			return fmt.Errorf("vision padding entropy: %w", err)
		}
	}
	_, err := c.Conn.Write(frame)
	return err
}

// Read decodes Vision frames, discarding padding and chaff frames transparently.
func (c *VisionConn) Read(p []byte) (int, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()

	for {
		if len(c.readBuf) > 0 {
			n := copy(p, c.readBuf)
			c.readBuf = c.readBuf[n:]
			if len(c.readBuf) == 0 {
				c.readBuf = nil
			}
			return n, nil
		}

		if _, err := io.ReadFull(c.Conn, c.readHeader[:]); err != nil {
			return 0, err
		}
		cmd := c.readHeader[0]
		contentLen := int(binary.BigEndian.Uint16(c.readHeader[1:3]))
		padLen := int(binary.BigEndian.Uint16(c.readHeader[3:5]))
		if contentLen > visionMaxContent || padLen > visionMaxPadding {
			return 0, fmt.Errorf("vision: invalid frame dimensions (content=%d, pad=%d)", contentLen, padLen)
		}

		var content []byte
		if contentLen > 0 {
			content = make([]byte, contentLen)
			if _, err := io.ReadFull(c.Conn, content); err != nil {
				return 0, err
			}
		}
		if padLen > 0 {
			if _, err := io.CopyN(io.Discard, c.Conn, int64(padLen)); err != nil {
				return 0, err
			}
		}

		switch cmd {
		case visionCmdChaff:
			continue
		case visionCmdEnd:
			if contentLen == 0 {
				return 0, io.EOF
			}
			c.readBuf = content
		case visionCmdContinue, visionCmdDirect:
			if contentLen == 0 {
				continue
			}
			c.readBuf = content
		default:
			return 0, fmt.Errorf("vision: unknown frame command 0x%02x", cmd)
		}
	}
}

// looksLikeTLSRecord detects inner TLS handshake/CCS/application-data record
// headers so Vision padding breaks TLS-in-TLS record length fingerprinting.
func looksLikeTLSRecord(b []byte) bool {
	if len(b) < 5 {
		return false
	}
	rt := b[0]
	if rt != 0x14 && rt != 0x15 && rt != 0x16 && rt != 0x17 {
		return false
	}
	return b[1] == 0x03 && b[2] >= 0x01 && b[2] <= 0x04
}

// cryptoRandRange returns a cryptographically random int in [min, max).
func cryptoRandRange(minVal, maxVal int) int {
	if maxVal <= minVal {
		return minVal
	}
	span := uint64(maxVal - minVal)
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return minVal
	}
	return minVal + int(binary.BigEndian.Uint64(b[:])%span)
}
