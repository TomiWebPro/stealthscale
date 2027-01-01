// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/pterm/pterm"
	"github.com/spf13/cobra"
	"github.com/tomiwebpro/stealthscale/hscontrol/xray"
)

func init() {
	proxyCmd.Flags().String("magic", "", "All-in-one disguised Magic String invite (prefer STEALTHSCALE_MAGIC or --magic-file)")
	proxyCmd.Flags().String("magic-file", "", "Read the Magic String invite from a 0600 file or '-' for stdin")
	proxyCmd.Flags().String("vless-uri", "", "Stealth endpoint URI (discouraged on multi-user hosts; prefer STEALTHSCALE_VLESS_URI or --vless-uri-file)")
	proxyCmd.Flags().String("vless-uri-file", "", "Read VLESS endpoint URI from a 0600 file or '-' for stdin")
	proxyCmd.Flags().String("address", "", "Override the address in the VLESS endpoint (e.g. when the server URI carries 0.0.0.0)")
	proxyCmd.Flags().String("listen", "127.0.0.1:1080", "Local SOCKS5 + HTTP CONNECT listen address (set empty with --tun to disable)")
	proxyCmd.Flags().String("dns-listen", "", "Optional local UDP/TCP DNS forwarder address routed over VLESS+Reality (e.g. 127.0.0.1:5353)")
	proxyCmd.Flags().String("tun", "", "Optional kernel TUN interface name (e.g. stscale0) routing TCP and port-53 DNS over VLESS+Reality; non-DNS UDP dropped fail-closed")
	proxyCmd.Flags().Int("tun-mtu", 1280, "MTU for --tun interface")
	proxyCmd.Flags().Bool("allow-remote-bind", false, "Allow binding --listen/--dns-listen to a non-loopback address")
	proxyCmd.Flags().Bool("allow-insecure-transport", false, "Opt-in: allow non-Reality VLESS transports (testing only)")
	proxyCmd.Flags().Duration("timeout", 15*time.Second, "Per-connection tunnel dial timeout")
	rootCmd.AddCommand(proxyCmd)
}

var proxyCmd = &cobra.Command{
	Use:   "proxy",
	Short: "Route local network activity (SOCKS5, HTTP CONNECT, DNS, or kernel TUN) through StealthScale",
	Long: `Runs a local fail-closed SOCKS5 and HTTP CONNECT proxy, optional UDP/TCP DNS
forwarder, and/or kernel TUN interface (--tun) that tunnels TCP and DNS traffic
through an authenticated VLESS+Reality stream (with Vision padding/chaff) to a
StealthScale exit node (xray.exit_node.enabled: true).

No connection ever falls back to direct TCP or local DNS.`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		magicFlag, _ := cmd.Flags().GetString("magic")
		magicFile, _ := cmd.Flags().GetString("magic-file")
		magicStr, err := readSecretInput(magicFlag, magicFile, "STEALTHSCALE_MAGIC", "--magic")
		if err != nil {
			return err
		}
		uriFlag, _ := cmd.Flags().GetString("vless-uri")
		uriFile, _ := cmd.Flags().GetString("vless-uri-file")
		vlessURI, err := readSecretInput(uriFlag, uriFile, "STEALTHSCALE_VLESS_URI", "--vless-uri")
		if err != nil {
			return err
		}
		var cfg *xray.VLESSConfig
		if magicStr != "" {
			inv, merr := xray.ParseJoinInput(magicStr)
			if merr != nil {
				return fmt.Errorf("invalid Magic String: %w", merr)
			}
			cfg = inv.ToVLESSConfig()
		} else {
			if vlessURI == "" {
				return fmt.Errorf("missing Magic String or VLESS URI (set STEALTHSCALE_MAGIC, --magic-file, STEALTHSCALE_VLESS_URI, or --vless-uri-file)")
			}
			cfg, err = xray.ParseVLESSURI(vlessURI)
			if err != nil {
				return fmt.Errorf("invalid VLESS URI: %w", err)
			}
		}
		if addrOverride, _ := cmd.Flags().GetString("address"); addrOverride != "" {
			cfg.Address = addrOverride
		}

		listenAddr, _ := cmd.Flags().GetString("listen")
		dnsListen, _ := cmd.Flags().GetString("dns-listen")
		tunName, _ := cmd.Flags().GetString("tun")
		tunMTU, _ := cmd.Flags().GetInt("tun-mtu")
		allowRemote, _ := cmd.Flags().GetBool("allow-remote-bind")
		allowInsecure, _ := cmd.Flags().GetBool("allow-insecure-transport")
		timeout, _ := cmd.Flags().GetDuration("timeout")
		if allowInsecure {
			cfg.AllowInsecureTLS = true
		}

		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		if tunName != "" {
			bridge, err := xray.OpenTUN(xray.TUNBridgeConfig{
				VLESS:                  cfg,
				InterfaceName:          tunName,
				MTU:                    tunMTU,
				AllowInsecureTransport: allowInsecure,
				DialTimeout:            timeout,
			})
			if err != nil {
				return err
			}
			if actualName, nerr := bridge.Name(); nerr == nil {
				pterm.Success.Printf("TUN interface %s active (VLESS+Reality+Vision fail-closed; non-DNS UDP dropped)\n", actualName)
			}
			if listenAddr == "" && dnsListen == "" {
				return bridge.Run(ctx)
			}
			go func() {
				if rerr := bridge.Run(ctx); rerr != nil {
					pterm.Error.Printf("TUN bridge exited: %v\n", rerr)
					stop()
				}
			}()
		}

		proxy, err := xray.NewLocalProxy(xray.LocalProxyConfig{
			VLESS:                  cfg,
			ListenAddr:             listenAddr,
			DNSListenAddr:          dnsListen,
			AllowRemoteBind:        allowRemote,
			AllowInsecureTransport: allowInsecure,
			DialTimeout:            timeout,
		})
		if err != nil {
			return err
		}

		if err := proxy.Start(ctx); err != nil {
			return err
		}
		pterm.Success.Printf("SOCKS5/HTTP-CONNECT proxy listening on %s (VLESS+Reality+Vision fail-closed)\n", proxy.Addr())
		if da := proxy.DNSAddr(); da != "" {
			pterm.Success.Printf("DNS forwarder listening on %s (remote DNS over VLESS+Reality+Vision)\n", da)
		}
		return proxy.Run(ctx)
	},
}
