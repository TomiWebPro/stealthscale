// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package cli

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/pterm/pterm"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/tomiwebpro/stealthscale/hscontrol/types"
	"github.com/tomiwebpro/stealthscale/hscontrol/xray"
)

func init() {
	joinCmd.Flags().String("file", "", "Read the Magic String from a 0600 file or '-' for stdin")
	joinCmd.Flags().String("mode", "", "Connection mode: 'proxy' (default, easiest), 'join' (network only), or 'tun' (whole device, needs admin/root)")
	joinCmd.Flags().String("socks-addr", "127.0.0.1:1080", "Local SOCKS5/HTTP proxy address when using proxy mode")
	joinCmd.Flags().String("dns-addr", "127.0.0.1:5353", "Local DNS forwarder address when using proxy mode")
	joinCmd.Flags().String("tun", "stscale0", "Kernel TUN interface name when using tun mode")
	joinCmd.Flags().Int("tun-mtu", 1280, "MTU for TUN interface")
	joinCmd.Flags().String("address", "", "Optional override for server address")
	joinCmd.Flags().String("hostname", "", "Friendly name for this device (defaults to computer name)")
	joinCmd.Flags().String("state-dir", "", "Directory to store device identity keys")
	joinCmd.Flags().Duration("timeout", 15*time.Second, "Connection timeout")
	joinCmd.Flags().BoolP("yes", "y", false, "Skip interactive prompts and use the selected/default mode")
	joinCmd.Flags().Bool("insecure", false, "Skip TLS verification for self-signed coordinator")
	rootCmd.AddCommand(joinCmd)

	inviteCmd.Flags().String("address", "", "Public IP or domain clients should connect to (recommended if xray.listen_addr is 0.0.0.0)")
	inviteCmd.Flags().String("coordinator", "", "Coordinator URL to embed (defaults to server_url from config)")
	inviteCmd.Flags().String("authkey", "", "Optional pre-auth key to embed (prefer STEALTHSCALE_AUTHKEY or --authkey-file)")
	inviteCmd.Flags().String("authkey-file", "", "Read the pre-auth key from a 0600 file or '-' for stdin")
	inviteCmd.Flags().String("label", "", "Friendly network name shown to the person joining (e.g. 'Family Network')")
	inviteCmd.Flags().Bool("one-line", false, "Print only the Magic String (pipe-friendly)")
	rootCmd.AddCommand(inviteCmd)
}

var joinCmd = &cobra.Command{
	Use:   "join [magic-string]",
	Short: "Guided one-step wizard to join a network using a Magic String",
	Long: `Join another StealthScale network simply by pasting the disguised Magic String
you were given — no ports, keys, or config files to memorize.

Prefer passing the code via interactive prompt, --file, or STEALTHSCALE_MAGIC
on shared computers so it does not appear in process listings.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		fileFlag, _ := cmd.Flags().GetString("file")
		mode, _ := cmd.Flags().GetString("mode")
		socksAddr, _ := cmd.Flags().GetString("socks-addr")
		dnsAddr, _ := cmd.Flags().GetString("dns-addr")
		tunName, _ := cmd.Flags().GetString("tun")
		tunMTU, _ := cmd.Flags().GetInt("tun-mtu")
		addrOverride, _ := cmd.Flags().GetString("address")
		hostname, _ := cmd.Flags().GetString("hostname")
		stateDir, _ := cmd.Flags().GetString("state-dir")
		timeout, _ := cmd.Flags().GetDuration("timeout")
		skipPrompts, _ := cmd.Flags().GetBool("yes")
		insecure, _ := cmd.Flags().GetBool("insecure")

		argVal := ""
		if len(args) == 1 {
			argVal = args[0]
		}
		raw, err := readSecretInput(argVal, fileFlag, "STEALTHSCALE_MAGIC", "magic string")
		if err != nil {
			return err
		}

		interactive := isTerminalInput() && !skipPrompts

		if raw == "" {
			if !interactive {
				return fmt.Errorf("missing Magic String — run 'stscale join' interactively, pipe via '--file -', or set STEALTHSCALE_MAGIC")
			}
			pterm.DefaultBox.WithTitle("Join a StealthScale Network").Println(
				"Paste the Magic String invite you received.\n" +
					"It contains everything needed to connect safely — no setup files required.\n" +
					"The last 4 characters double-check that nothing was cut off.",
			)
			pterm.Println()
			input, ierr := pterm.DefaultInteractiveTextInput.
				WithDefaultText("Paste Magic String").
				WithMask("*").
				Show()
			if ierr != nil {
				return fmt.Errorf("reading invite: %w", ierr)
			}
			raw = strings.TrimSpace(input)
		}

		inv, err := xray.ParseJoinInput(raw)
		if err != nil {
			return err
		}
		if addrOverride != "" {
			inv.Address = addrOverride
		}

		label := inv.Label
		if label == "" {
			label = "(unnamed network)"
		}
		signInDesc := "Approval link after connecting"
		if inv.AuthKey != "" {
			signInDesc = "Automatic (one-step invite key included)"
		}
		decoyName := xray.DecoyDisplayName(inv.Dest)
		tag := xray.MagicTag(raw)
		if tag == "" {
			tag = "legacy"
		}

		pterm.Println()
		_ = pterm.DefaultTable.WithHasHeader(false).WithBoxed(true).WithData(pterm.TableData{
			{"Network", label},
			{"Disguise site", fmt.Sprintf("%s (%s)", decoyName, inv.Dest)},
			{"Server", fmt.Sprintf("%s (port %d)", xray.MaskedAddress(inv.Address), inv.Port)},
			{"Check tag (last 4)", tag},
			{"Sign-in", signInDesc},
		}).Render()

		if strings.Contains(strings.ToLower(inv.Dest), "microsoft") {
			pterm.Warning.Println("This network uses Microsoft as its decoy site. If connecting fails, ask the owner to check the Decoy Strategy tab (Cloudflare is the safest default).")
		}

		mode = strings.ToLower(strings.TrimSpace(mode))
		if mode == "" {
			if interactive {
				const (
					optProxy = "Route apps via local proxy (127.0.0.1:1080 + DNS) — easiest, no admin needed"
					optJoin  = "Just join the private network (no local proxy)"
					optTUN   = "Route whole device with TUN tunnel (requires Administrator / root)"
				)
				choice, serr := pterm.DefaultInteractiveSelect.
					WithDefaultText("How would you like to connect?").
					WithOptions([]string{optProxy, optJoin, optTUN}).
					Show()
				if serr != nil {
					return serr
				}
				switch choice {
				case optJoin:
					mode = "join"
				case optTUN:
					mode = "tun"
				default:
					mode = "proxy"
				}
			} else {
				mode = "proxy"
			}
		}

		opts := upOptions{
			magic:           raw,
			coordinator:     inv.Coordinator,
			authKey:         inv.AuthKey,
			addressOverride: addrOverride,
			hostname:        hostname,
			stateDir:        stateDir,
			insecure:        insecure,
			timeout:         timeout,
		}
		switch mode {
		case "proxy":
			opts.socksAddr = socksAddr
			opts.dnsAddr = dnsAddr
			pterm.Info.Printf("Starting local proxy on %s (DNS on %s). Point your browser/app SOCKS5 proxy there.\n", socksAddr, dnsAddr)
		case "tun":
			opts.tunName = tunName
			opts.tunMTU = tunMTU
			pterm.Info.Printf("Opening full-device tunnel %s (requires Administrator / root privileges).\n", tunName)
		case "join":
			pterm.Info.Println("Joining network without starting a local proxy.")
		default:
			return fmt.Errorf("unknown --mode %q (choose proxy, join, or tun)", mode)
		}

		return runUpFlow(opts)
	},
}

var inviteCmd = &cobra.Command{
	Use:   "invite <node-id>",
	Short: "Generate a disguised one-paste Magic String invite for a machine",
	Long: `Creates a copy-pasteable Magic String containing everything another person
needs to join this StealthScale network using 'stscale join'.

The last 4 characters deterministically encode and checksum the main body so
the string does not look like plain ip:port:password in chat apps and catches
accidental typos or cut-offs.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		nodeID, err := types.ParseNodeID(args[0])
		if err != nil {
			return fmt.Errorf("invalid node ID: %w", err)
		}
		if viper.GetString("database.type") == "postgres" && viper.GetString("xray.secret") == "" {
			return fmt.Errorf("xray.secret is required when database.type is postgres (or set xray.secret_path)")
		}

		secret, publicKey, shortID, dest := types.ResolveXRayIdentity()
		addr := viper.GetString("xray.listen_addr")
		if overridden, _ := cmd.Flags().GetString("address"); overridden != "" {
			addr = overridden
		}
		coordinator, _ := cmd.Flags().GetString("coordinator")
		if coordinator == "" {
			coordinator = viper.GetString("server_url")
		}
		authFlag, _ := cmd.Flags().GetString("authkey")
		authFile, _ := cmd.Flags().GetString("authkey-file")
		authKey, err := readSecretInput(authFlag, authFile, "STEALTHSCALE_AUTHKEY", "--authkey")
		if err != nil {
			return err
		}
		label, _ := cmd.Flags().GetString("label")

		vlessCfg := &xray.VLESSConfig{
			ID:        xray.NodeUUID(nodeID, secret),
			Network:   "tcp",
			Address:   addr,
			Port:      xray.NodePort(nodeID, secret, viper.GetInt("xray.listen_port"), viper.GetInt("xray.max_listen_port")),
			Security:  viper.GetString("xray.security"),
			Timeout:   viper.GetDuration("xray.timeout"),
			Dest:      dest,
			FP:        viper.GetString("xray.utls_fingerprint"),
			PublicKey: publicKey,
			ShortID:   shortID,
		}
		inv := xray.MagicInviteFromVLESS(vlessCfg, coordinator, authKey, label)
		magic, err := xray.EncodeMagicInvite(inv)
		if err != nil {
			return fmt.Errorf("encoding Magic String: %w", err)
		}

		if oneLine, _ := cmd.Flags().GetBool("one-line"); oneLine {
			fmt.Println(magic)
			return nil
		}

		if addr == "0.0.0.0" || addr == "::" || addr == "" {
			pterm.Warning.WithWriter(os.Stderr).Printf("Server address is %q — pass --address <your-public-ip-or-domain> so remote devices can reach you.\n", addr)
		}

		pterm.DefaultBox.WithTitle("Share this Magic String").Println(magic)
		_ = pterm.DefaultTable.WithHasHeader(false).WithData(pterm.TableData{
			{"Disguise site", fmt.Sprintf("%s (%s)", xray.DecoyDisplayName(dest), dest)},
			{"Check tag (last 4)", xray.MagicTag(magic)},
			{"Join command", "stscale join"},
		}).Render()
		pterm.Info.Println("Treat this Magic String like a private password — anyone with the full string can connect.")
		return nil
	},
}

func isTerminalInput() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}
