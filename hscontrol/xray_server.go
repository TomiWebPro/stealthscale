// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package hscontrol

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/rs/zerolog/log"
	"github.com/tomiwebpro/stealthscale/hscontrol/types"
	"github.com/tomiwebpro/stealthscale/hscontrol/xray"
	"tailscale.com/control/controlbase"
	"tailscale.com/types/key"
)

// StartXRayServer boots the VLESS transport listeners. When enabled and
// listen_port == max_listen_port, one shared listener binds that port (443 by
// default) at startup and routes nodes by their deterministic VLESS UUID after
// the Reality handshake. With a wider port range each registered node gets a
// deterministic port (colliding ports share a listener). Clients dial the
// VLESS endpoint and speak the Tailscale noise protocol over the authenticated
// stream.
//
// [StealthScale.Serve] calls this internally; it is exported so tests can start
// the transport without going through the full server startup.
func (h *StealthScale) StartXRayServer(ctx context.Context) error {
	if !h.cfg.XRay.Enabled {
		return nil
	}

	s, err := xray.NewServer(&h.cfg.XRay, h.serveVLESSConn)
	if err != nil {
		return fmt.Errorf("creating xray server: %w", err)
	}
	s.SetRedactClientIPs(h.cfg.Log.RedactClientIPs)

	// The open shared endpoint also fronts the control plane behind the same
	// TLS/Reality handshake: HTTP requests (discovery /key, WebUI/API) are
	// dispatched to the regular router after the handshake, while VLESS
	// connections continue to node routing.
	s.SetHTTPHandler(h.HTTPHandler())

	if err := s.EnsureSharedListener(ctx); err != nil {
		return fmt.Errorf("starting shared xray listener: %w", err)
	}
	h.xrayServer = s

	// Runtime per-node VLESS endpoint overrides (Web UI
	// POST /web/api/vless/{id} → state.SetNodeVLESS) must
	// rebind the node's listener: wire the change hook here
	// so the registration lands wherever the transport is
	// started (StealthScale.Serve and the servertest
	// harness alike).
	h.state.OnNodeVLESSChange(func(nodeID types.NodeID) error {
		return h.ensureXRayListenerForNode(nodeID)
	})

	log.Info().
		Str("listen_addr", h.cfg.XRay.ListenAddr).
		Int("listen_port", h.cfg.XRay.BaseListenPort).
		Int("max_listen_port", h.cfg.XRay.MaxListenPort).
		Str("security", h.cfg.XRay.Security).
		Msg("xray VLESS transport enabled")

	nodes := h.state.ListNodes()
	for _, node := range nodes.All() {
		h.ensureXRayListenerForNode(node.ID())
	}

	return nil
}

// serveVLESSConn runs the Tailscale noise handshake over an authenticated
// VLESS stream and serves the machine API over it.
func (h *StealthScale) serveVLESSConn(conn net.Conn) {
	noiseConn, err := controlbase.Server(context.Background(), conn, *h.noisePrivateKey, nil)
	if err != nil {
		log.Error().
			Str("remote_addr", conn.RemoteAddr().String()).
			Err(err).
			Msg("noise handshake over VLESS failed")
		return
	}

	ns := noiseServer{
		stealthscale: h,
		challenge:    key.NewChallenge(),
	}

	h.serveNoise(ns, noiseConn, conn.RemoteAddr().String())
}

// ensureXRayListenerForNode starts the VLESS listener for a
// node if the xray transport is enabled, rebinding it when the
// node's operator-applied endpoint override (state.NodeVLESS)
// changed. The override is passed through to the transport so
// the listener follows the overridden address/port and serves
// the overridden security variant.
func (h *StealthScale) ensureXRayListenerForNode(nodeID types.NodeID) error {
	if h.xrayServer == nil {
		return nil
	}

	override := h.state.NodeVLESS(nodeID)

	if _, err := h.xrayServer.EnsureNodeListener(context.Background(), nodeID, override); err != nil {
		log.Error().
			Uint64("node_id", uint64(nodeID)).
			Err(err).
			Msg("starting xray listener for node")
		return err
	}

	return nil
}

// SetRealityDecoy swaps the active Reality decoy destination at runtime.
func (h *StealthScale) SetRealityDecoy(ctx context.Context, dest string, serverNames []string) error {
	if h.xrayServer == nil {
		return errors.New("XRay transport is not running")
	}
	return h.xrayServer.UpdateRealityDecoy(ctx, dest, serverNames)
}

// ProbeRealityDecoy performs a single TLS probe against the active Reality decoy.
func (h *StealthScale) ProbeRealityDecoy(ctx context.Context) error {
	if h.xrayServer == nil {
		return errors.New("XRay transport is not running")
	}
	return h.xrayServer.ProbeRealityDest(ctx)
}
