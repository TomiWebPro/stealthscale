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

type joinOptions struct {
	raw          string
	mode         string
	socksAddr    string
	dnsAddr      string
	tunName      string
	tunMTU       int
	addrOverride string
	hostname     string
	stateDir     string
	timeout      time.Duration
	skipPrompts  bool
	insecure     bool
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

		return runInteractiveJoinWizard(joinOptions{
			raw:          raw,
			mode:         mode,
			socksAddr:    socksAddr,
			dnsAddr:      dnsAddr,
			tunName:      tunName,
			tunMTU:       tunMTU,
			addrOverride: addrOverride,
			hostname:     hostname,
			stateDir:     stateDir,
			timeout:      timeout,
			skipPrompts:  skipPrompts,
			insecure:     insecure,
		})
	},
}

func runInteractiveJoinWizard(jopts joinOptions) error {
	interactive := isTerminalInput() && !jopts.skipPrompts
	raw := strings.TrimSpace(jopts.raw)

	var (
		inv *xray.MagicInvite
		err error
	)

	if raw == "" {
		if !interactive {
			return fmt.Errorf("missing Magic String — run 'stscale join' interactively, pipe via '--file -', or set STEALTHSCALE_MAGIC")
		}
		pterm.DefaultBox.WithTitle("Join a StealthScale Network").Println(
			"Paste the Magic String invite you received from the network owner.\n" +
				"It holds everything needed to connect safely — no ports, keys, or config files.\n\n" +
				"Tip: Use Ctrl+Shift+V (or right-click) to paste. Characters appear as * for privacy.\n" +
				"     The last 4 characters automatically verify nothing was cut off.",
		)

		const maxAttempts = 3
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			pterm.Println()
			input, ierr := pterm.DefaultInteractiveTextInput.
				WithDefaultText("Paste Magic String").
				WithMask("*").
				Show()
			if ierr != nil {
				return fmt.Errorf("reading invite: %w", ierr)
			}
			raw = strings.TrimSpace(input)
			inv, err = xray.ParseJoinInput(raw)
			if err == nil {
				break
			}
			if attempt < maxAttempts {
				renderFriendlyErrorBox(err)
				pterm.Info.Printf("Let's try again (%d/%d).\n", attempt, maxAttempts)
			}
		}
		if err != nil {
			return err
		}
	} else {
		inv, err = xray.ParseJoinInput(raw)
		if err != nil {
			return err
		}
	}

	if jopts.addrOverride != "" {
		inv.Address = jopts.addrOverride
	}

	label := inv.Label
	if label == "" {
		label = "(unnamed network)"
	}
	signInDesc := "Approval link (the owner approves you once after connecting)"
	if inv.AuthKey != "" {
		signInDesc = "Automatic (one-step invite key included — no extra click)"
	}
	decoyName := xray.DecoyDisplayName(inv.Dest)
	tag := xray.MagicTag(raw)
	if tag == "" {
		tag = "legacy"
	}

	pterm.Println()
	pterm.Success.Println("Invite code verified! Here is what you're joining:")
	_ = pterm.DefaultTable.WithHasHeader(false).WithBoxed(true).WithData(pterm.TableData{
		{"Network", label},
		{"Traffic disguise", fmt.Sprintf("Looks like %s (%s)", decoyName, inv.Dest)},
		{"Server", fmt.Sprintf("%s (port %d)", xray.MaskedAddress(inv.Address), inv.Port)},
		{"Check tag (last 4)", tag},
		{"Sign-in", signInDesc},
	}).Render()

	if isWildcardAddress(inv.Address) {
		pterm.Warning.Println("This invite points to a placeholder address (0.0.0.0). Ask the network owner to re-create it with their real public IP or domain name.")
	}
	if strings.Contains(strings.ToLower(inv.Dest), "microsoft") {
		pterm.Warning.Println("This network uses Microsoft as its decoy site. If connecting fails, ask the owner to check the Decoy Strategy tab (Cloudflare is the safest default).")
	}

	mode := strings.ToLower(strings.TrimSpace(jopts.mode))
	if mode == "" {
		if interactive {
			const (
				optProxy = "Browser & apps proxy (Recommended — easiest, no admin password needed)"
				optTUN   = "Whole computer tunnel (Routes all apps; asks for admin/root password)"
				optJoin  = "Join only (Register this device without routing internet traffic yet)"
			)
			choice, serr := pterm.DefaultInteractiveSelect.
				WithDefaultText("How would you like to connect?").
				WithOptions([]string{optProxy, optTUN, optJoin}).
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
		addressOverride: jopts.addrOverride,
		hostname:        jopts.hostname,
		stateDir:        jopts.stateDir,
		insecure:        jopts.insecure,
		timeout:         jopts.timeout,
	}
	pterm.Println()
	switch mode {
	case "proxy":
		opts.socksAddr = jopts.socksAddr
		opts.dnsAddr = jopts.dnsAddr
		pterm.Info.Printf("Mode: Browser & apps proxy (%s, DNS %s). Your other apps stay untouched.\n", jopts.socksAddr, jopts.dnsAddr)
	case "tun":
		opts.tunName = jopts.tunName
		opts.tunMTU = jopts.tunMTU
		pterm.Info.Printf("Mode: Whole computer tunnel (%s). Needs Administrator / root privileges.\n", jopts.tunName)
	case "join":
		pterm.Info.Println("Mode: Join only (no local proxy started).")
	default:
		return fmt.Errorf("unknown --mode %q (choose proxy, join, or tun)", mode)
	}

	if err := runUpFlow(opts); err != nil {
		return err
	}
	return nil
}

var inviteCmd = &cobra.Command{
	Use:   "invite [node-id]",
	Short: "Generate a disguised one-paste Magic String invite for a machine",
	Long: `Creates a copy-pasteable Magic String containing everything another person
needs to join this StealthScale network using 'stscale join'.

Run without a node-id in a terminal to pick a device interactively.
The last 4 characters deterministically encode and checksum the main body so
the string does not look like plain ip:port:password in chat apps and catches
accidental typos or cut-offs.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		oneLine, _ := cmd.Flags().GetBool("one-line")
		addrOverride, _ := cmd.Flags().GetString("address")
		coordinator, _ := cmd.Flags().GetString("coordinator")
		authFlag, _ := cmd.Flags().GetString("authkey")
		authFile, _ := cmd.Flags().GetString("authkey-file")
		authKey, err := readSecretInput(authFlag, authFile, "STEALTHSCALE_AUTHKEY", "--authkey")
		if err != nil {
			return err
		}
		label, _ := cmd.Flags().GetString("label")

		if len(args) == 0 {
			if oneLine || !isInteractiveTTY() {
				return fmt.Errorf("missing node ID (usage: stscale invite <node-id>)")
			}
			snap := probeNetworkSnapshot()
			return runInteractiveInviteWizard(snap)
		}

		nodeID, err := types.ParseNodeID(args[0])
		if err != nil {
			return fmt.Errorf("invalid node ID: %w", err)
		}
		return generateAndDisplayInvite(nodeID, addrOverride, coordinator, authKey, label, oneLine)
	},
}

func buildMagicInviteForNode(nodeID types.NodeID, addrOverride, coordinator, authKey, label string) (string, *xray.MagicInvite, string, error) {
	if viper.GetString("database.type") == "postgres" && viper.GetString("xray.secret") == "" {
		return "", nil, "", fmt.Errorf("xray.secret is required when database.type is postgres (or set xray.secret_path)")
	}

	secret, publicKey, shortID, dest := types.ResolveXRayIdentity()
	addr := viper.GetString("xray.listen_addr")
	if addrOverride != "" {
		addr = addrOverride
	}
	if coordinator == "" {
		coordinator = viper.GetString("server_url")
	}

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
		return "", nil, "", fmt.Errorf("encoding Magic String: %w", err)
	}
	return magic, inv, dest, nil
}

func generateAndDisplayInvite(nodeID types.NodeID, addrOverride, coordinator, authKey, label string, oneLine bool) error {
	magic, inv, dest, err := buildMagicInviteForNode(nodeID, addrOverride, coordinator, authKey, label)
	if err != nil {
		return err
	}

	if oneLine {
		fmt.Println(magic)
		return nil
	}

	if isWildcardAddress(inv.Address) {
		pterm.Warning.WithWriter(os.Stderr).Printf("Server address is %q — pass --address <your-public-ip-or-domain> so remote devices can reach you.\n", inv.Address)
	}

	pterm.DefaultBox.
		WithTitle("Share this Magic String").
		WithBoxStyle(pterm.NewStyle(pterm.FgLightCyan)).
		Println(magic)

	if isInteractiveTTY() && tryCopyToClipboard(magic) {
		pterm.Success.Println("Copied to your clipboard automatically!")
	}

	displayLabel := inv.Label
	if displayLabel == "" {
		displayLabel = "(unnamed network)"
	}
	_ = pterm.DefaultTable.WithHasHeader(false).WithBoxed(true).WithData(pterm.TableData{
		{"Network", displayLabel},
		{"Traffic disguise", fmt.Sprintf("%s (%s)", xray.DecoyDisplayName(dest), dest)},
		{"Server", fmt.Sprintf("%s (port %d)", xray.MaskedAddress(inv.Address), inv.Port)},
		{"Check tag (last 4)", xray.MagicTag(magic)},
	}).Render()

	pterm.Println()
	pterm.DefaultBox.WithTitle("How your friend connects (3 steps)").Println(
		"1. Send this Magic String privately (treat it like a password — anyone with it can join).\n" +
			"2. On their computer, they run 'stscale' (or 'stscale join') and pick 'Join a network'.\n" +
			"3. They paste the string and pick 'Browser & apps proxy' (no admin password needed).",
	)
	return nil
}

func isTerminalInput() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}
