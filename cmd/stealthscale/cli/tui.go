// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/atotto/clipboard"
	"github.com/pterm/pterm"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	clientv1 "github.com/tomiwebpro/stealthscale/gen/client/v1"
	"github.com/tomiwebpro/stealthscale/hscontrol/types"
	"github.com/tomiwebpro/stealthscale/hscontrol/util"
	"github.com/tomiwebpro/stealthscale/hscontrol/xray"
)

const (
	tuiQuickProbeTimeout = 700 * time.Millisecond

	tuiActionJoin   = "Join a network (paste a Magic String)"
	tuiActionPeers  = "View devices & how to connect"
	tuiActionInvite = "Invite someone (create a Magic String)"
	tuiActionHealth = "Check connection health"
	tuiActionGuide  = "How StealthScale works (quick guide)"
	tuiActionServe  = "Start coordinator server on this device"
	tuiActionHelp   = "Show command-line help"
	tuiActionQuit   = "Quit"
)

func init() {
	rootCmd.AddCommand(tuiCmd)
	rootCmd.AddCommand(peersCmd)
}

var tuiCmd = &cobra.Command{
	Use:     "tui",
	Short:   "Open the friendly interactive dashboard",
	Aliases: []string{"dashboard", "menu", "home"},
	Long: `Opens an easy-to-follow interactive menu showing your network status,
connected devices, step-by-step peer connection instructions, and guided
wizards for joining or inviting someone with a Magic String.`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if !isInteractiveTTY() {
			return fmt.Errorf("interactive dashboard requires a terminal; try 'stscale status' or 'stscale --help'")
		}
		return runHomeTUI(cmd)
	},
}

var peersCmd = &cobra.Command{
	Use:     "peers",
	Short:   "Show devices on your network and how to connect with them",
	Aliases: []string{"status", "devices"},
	Long: `Displays a simple, plain-English overview of whether your network server is
online, which devices are currently reachable, and how to connect to them.`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		format, _ := cmd.Flags().GetString("output")
		snap := probeNetworkSnapshot()

		if format != "" {
			return printOutput(cmd, snap, "")
		}

		renderHomeHeader()
		renderSnapshotCard(snap)

		if snap.CoordinatorOnline {
			pterm.Println()
			renderFriendlyPeers(snap.Nodes, time.Now())
			pterm.Println()
			renderHowToConnectToPeersBox()
		} else {
			pterm.Println()
			renderNoLocalServerBox(snap.Err)
		}
		return nil
	},
}

// networkSnapshot captures a fast, non-blocking summary of local device state
// and coordinator reachability for the friendly TUI views.
type networkSnapshot struct {
	LocalHostname     string          `json:"localHostname"`
	HasSavedIdentity  bool            `json:"hasSavedIdentity"`
	IdentityDir       string          `json:"identityDir"`
	CoordinatorURL    string          `json:"coordinatorUrl,omitempty"`
	CoordinatorOnline bool            `json:"coordinatorOnline"`
	CoordinatorMode   string          `json:"coordinatorMode"` // "local", "remote", or "none"
	Healthy           bool            `json:"healthy"`
	Nodes             []clientv1.Node `json:"nodes,omitempty"`
	OnlineCount       int             `json:"onlineCount"`
	TotalCount        int             `json:"totalCount"`
	DecoyDest         string          `json:"decoyDest,omitempty"`
	ListenAddr        string          `json:"listenAddr,omitempty"`
	Err               string          `json:"error,omitempty"`
}

func isInteractiveTTY() bool {
	inFI, err := os.Stdin.Stat()
	if err != nil || inFI.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	outFI, err := os.Stdout.Stat()
	if err != nil || outFI.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	return true
}

func friendlyHostname() string {
	hn, err := os.Hostname()
	if err != nil || strings.TrimSpace(hn) == "" {
		return "this-device"
	}
	return strings.Split(strings.TrimSpace(hn), ".")[0]
}

func hasSavedDeviceIdentity(stateDir string) bool {
	dir := resolveStateDir(stateDir)
	_, err := os.Stat(filepath.Join(dir, "node.key"))
	return err == nil
}

// quickProbeClient attempts a fast API client setup without blocking on long
// socket backoff when no local coordinator is running.
func quickProbeClient(timeout time.Duration) (context.Context, *clientv1.ClientWithResponses, context.CancelFunc, string, error) {
	cfg, err := types.LoadCLIConfig()
	if err != nil {
		return nil, nil, nil, "none", err
	}
	if timeout <= 0 {
		timeout = tuiQuickProbeTimeout
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	if cfg.CLI.Address != "" {
		if cfg.CLI.APIKey == "" {
			cancel()
			return nil, nil, nil, "remote", errAPIKeyNotSet
		}
		client, err := newRemoteClient(cfg.CLI.Address, cfg.CLI.APIKey, cfg.CLI.Insecure)
		if err != nil {
			cancel()
			return nil, nil, nil, "remote", err
		}
		return ctx, client, cancel, "remote", nil
	}

	// On Unix sockets, fail immediately if the socket file doesn't even exist.
	if !util.IsNamedPipe(cfg.UnixSocket) {
		if _, err := os.Stat(cfg.UnixSocket); err != nil {
			cancel()
			return nil, nil, nil, "local", err
		}
	}

	client, err := newSocketClient(cfg.UnixSocket)
	if err != nil {
		cancel()
		return nil, nil, nil, "local", err
	}
	return ctx, client, cancel, "local", nil
}

func probeNetworkSnapshot() networkSnapshot {
	stateDir := resolveStateDir("")
	snap := networkSnapshot{
		LocalHostname:    friendlyHostname(),
		HasSavedIdentity: hasSavedDeviceIdentity(""),
		IdentityDir:      stateDir,
		CoordinatorURL:   strings.TrimSpace(viper.GetString("server_url")),
		DecoyDest:        strings.TrimSpace(viper.GetString("xray.reality.dest")),
		ListenAddr:       strings.TrimSpace(viper.GetString("xray.listen_addr")),
		CoordinatorMode:  "none",
	}

	ctx, client, cancel, mode, err := quickProbeClient(tuiQuickProbeTimeout)
	snap.CoordinatorMode = mode
	if err != nil {
		snap.Err = err.Error()
		return snap
	}
	defer cancel()

	healthResp, herr := client.HealthWithResponse(ctx)
	if herr != nil {
		snap.Err = herr.Error()
		return snap
	}
	if healthResp.StatusCode() == http.StatusOK {
		snap.CoordinatorOnline = true
		snap.Healthy = true
	} else {
		snap.CoordinatorOnline = true
		snap.Healthy = false
		snap.Err = fmt.Sprintf("HTTP %d", healthResp.StatusCode())
	}

	nodesResp, nerr := client.ListNodesWithResponse(ctx, &clientv1.ListNodesParams{})
	if nerr == nil && nodesResp.StatusCode() == http.StatusOK && nodesResp.JSON200 != nil {
		snap.Nodes = nodesResp.JSON200.Nodes
		snap.TotalCount = len(snap.Nodes)
		for _, n := range snap.Nodes {
			if n.Online {
				snap.OnlineCount++
			}
		}
	}

	return snap
}

func runHomeTUI(root *cobra.Command) error {
	for {
		snap := probeNetworkSnapshot()
		pterm.Println()
		renderHomeHeader()
		renderSnapshotCard(snap)
		pterm.Println()

		options := []string{
			tuiActionJoin,
			tuiActionPeers,
			tuiActionInvite,
			tuiActionHealth,
			tuiActionGuide,
			tuiActionServe,
			tuiActionHelp,
			tuiActionQuit,
		}

		choice, err := pterm.DefaultInteractiveSelect.
			WithDefaultText("What would you like to do? (arrow keys + Enter)").
			WithOptions(options).
			Show()
		if err != nil {
			// Ctrl+C or terminal close exits cleanly.
			pterm.Println()
			return nil
		}

		pterm.Println()
		switch choice {
		case tuiActionJoin:
			if err := runInteractiveJoinWizard(joinOptions{
				socksAddr: "127.0.0.1:1080",
				dnsAddr:   "127.0.0.1:5353",
				tunName:   "stscale0",
				tunMTU:    1280,
				timeout:   15 * time.Second,
			}); err != nil {
				renderFriendlyErrorBox(err)
			}
			waitForEnter()
		case tuiActionPeers:
			if snap.CoordinatorOnline {
				renderFriendlyPeers(snap.Nodes, time.Now())
				pterm.Println()
				renderHowToConnectToPeersBox()
			} else {
				renderNoLocalServerBox(snap.Err)
			}
			waitForEnter()
		case tuiActionInvite:
			if err := runInteractiveInviteWizard(snap); err != nil {
				renderFriendlyErrorBox(err)
			}
			waitForEnter()
		case tuiActionHealth:
			runFriendlyHealthCheck()
			waitForEnter()
		case tuiActionGuide:
			renderQuickGuide()
			waitForEnter()
		case tuiActionServe:
			pterm.Info.Println("Starting your StealthScale coordinator on this device (press Ctrl+C to stop)...")
			if err := serveCmd.RunE(serveCmd, nil); err != nil {
				renderFriendlyErrorBox(err)
				waitForEnter()
			}
		case tuiActionHelp:
			_ = root.Help()
			waitForEnter()
		case tuiActionQuit:
			pterm.Info.Println("Bye! Run 'stscale' anytime to return to this menu.")
			return nil
		}
	}
}

func waitForEnter() {
	if !isInteractiveTTY() {
		return
	}
	pterm.Println()
	_, _ = pterm.DefaultInteractiveTextInput.
		WithDefaultText("Press Enter to return to the menu").
		Show()
}

func renderHomeHeader() {
	pterm.DefaultBox.
		WithTitle("StealthScale").
		WithTitleTopCenter().
		WithBoxStyle(pterm.NewStyle(pterm.FgLightCyan)).
		Println(
			"Your private, disguised network — connect devices without exposing VPN traffic.\n" +
				"No technical setup needed: paste a Magic String to join, or create one to invite a friend.",
		)
}

func renderSnapshotCard(snap networkSnapshot) {
	serverStatus := pterm.LightYellow("○ Not running on this device")
	serverNote := "Normal if you only join someone else's network"
	if snap.CoordinatorOnline {
		if snap.Healthy {
			serverStatus = pterm.LightGreen("● Online & healthy")
		} else {
			serverStatus = pterm.LightYellow("● Online (needs attention)")
		}
		if snap.TotalCount == 0 {
			serverNote = "No devices joined yet — invite someone to get started"
		} else {
			serverNote = fmt.Sprintf("%d of %d device(s) online right now", snap.OnlineCount, snap.TotalCount)
		}
	}

	deviceStatus := "Ready to join a network"
	if snap.HasSavedIdentity {
		deviceStatus = "Device identity saved (" + snap.LocalHostname + ")"
	} else {
		deviceStatus = snap.LocalHostname + " (not joined yet)"
	}

	rows := pterm.TableData{
		{"Network server", serverStatus + " — " + serverNote},
		{"This computer", deviceStatus},
	}

	if snap.CoordinatorOnline && snap.DecoyDest != "" {
		decoyLabel := xray.DecoyDisplayName(snap.DecoyDest)
		if strings.Contains(strings.ToLower(snap.DecoyDest), "microsoft") {
			decoyLabel += " (tip: Cloudflare is safer if handshakes fail)"
		}
		rows = append(rows, []string{"Traffic disguise", decoyLabel + " (" + snap.DecoyDest + ")"})
	}

	if snap.CoordinatorOnline && isWildcardAddress(snap.ListenAddr) {
		rows = append(rows, []string{"Invite warning", pterm.LightYellow("Server address is " + valueOrDefault(snap.ListenAddr, "unset") + " — set your public IP/domain before inviting remote friends")})
	}

	_ = pterm.DefaultTable.WithHasHeader(false).WithBoxed(true).WithData(rows).Render()
}

func renderFriendlyPeers(nodes []clientv1.Node, now time.Time) {
	pterm.DefaultSection.Println("Devices on your network")

	if len(nodes) == 0 {
		pterm.DefaultBox.WithTitle("No devices yet").Println(
			"Your network is ready, but no devices have connected yet.\n\n" +
				"To add your first device:\n" +
				"  1. Choose 'Invite someone (create a Magic String)' from the menu\n" +
				"  2. Send that Magic String privately to the other device\n" +
				"  3. On that device, run 'stscale' and pick 'Join a network'",
		)
		return
	}

	rows := pterm.TableData{
		{"Status", "Device", "Owner", "Private Address", "Last Seen"},
	}

	for _, n := range nodes {
		status := pterm.Gray("○ Offline")
		if n.Online {
			status = pterm.LightGreen("● Online")
		}

		name := n.GivenName
		if name == "" {
			name = n.Name
		}
		if name == "" {
			name = "Device #" + n.Id
		}

		owner := n.User.Name
		if owner == "" {
			owner = "—"
		}

		addr := "—"
		if len(n.IpAddresses) > 0 {
			addr = n.IpAddresses[0]
		}

		lastSeen := "Never"
		if n.Online {
			lastSeen = "Now"
		} else if n.LastSeen != nil && !n.LastSeen.IsZero() {
			lastSeen = humanRelativeTime(*n.LastSeen, now)
		}

		rows = append(rows, []string{status, name, owner, addr, lastSeen})
	}

	_ = pterm.DefaultTable.WithHasHeader().WithBoxed(true).WithData(rows).Render()
}

func renderHowToConnectToPeersBox() {
	pterm.DefaultBox.WithTitle("How to connect with a peer").Println(
		"1. Make sure the peer shows  ● Online  above.\n" +
			"2. To invite a new person/device: pick 'Invite someone' (or run 'stscale invite <id>').\n" +
			"3. To connect from another computer: open StealthScale there, choose 'Join a network',\n" +
			"   and paste the Magic String.\n" +
			"4. To browse or send app traffic through the network: pick 'Browser & apps proxy' when\n" +
			"   joining, then set your browser/app SOCKS5 proxy to 127.0.0.1:1080.\n" +
			"5. To use a peer's services directly (SSH, web app, files), use its Private Address above.\n\n" +
			"Tip: Want full device details (keys, tags, expiry)? Run 'stscale nodes list'.",
	)
}

func renderNoLocalServerBox(reason string) {
	msg := "This computer isn't running a StealthScale network server right now — and that's totally fine!\n\n" +
		"Pick the situation that matches you:\n\n" +
		"  • I want to JOIN a friend's or team's network:\n" +
		"    Ask them for a Magic String, then run 'stscale join' (or choose option 1 in 'stscale').\n\n" +
		"  • I want to CHECK devices on my own server:\n" +
		"    Run 'stscale serve' on your server computer, or set cli.address + cli.api_key in your config.\n\n" +
		"  • I want to HOST a brand-new network on this computer:\n" +
		"    Choose 'Start coordinator server on this device' (or run 'stscale serve')."

	if reason != "" {
		msg += "\n\n(Technical note: " + reason + ")"
	}
	pterm.DefaultBox.WithTitle("Not connected to a network server yet").Println(msg)
}

func renderQuickGuide() {
	pterm.DefaultSection.Println("How StealthScale works (in 60 seconds)")

	pterm.DefaultBox.WithTitle("The 3 simple ideas").Println(
		"1. Your private network\n" +
			"   StealthScale links your computers together privately while disguising the traffic\n" +
			"   so it looks like a normal visit to an everyday website (like Cloudflare).\n\n" +
			"2. Magic String (your invite code)\n" +
			"   One copy-pasteable code holds everything needed to connect — no IP addresses, ports,\n" +
			"   or config files to type. Treat it like a password and only share it privately.\n" +
			"   Its last 4 characters double-check that nothing was accidentally cut off.\n\n" +
			"3. Two ways to connect your traffic\n" +
			"   • Browser & apps proxy (Recommended): easy & safe, no admin password needed.\n" +
			"     Point Firefox/Chrome/apps at SOCKS5 proxy 127.0.0.1:1080.\n" +
			"   • Whole computer tunnel (TUN): routes all apps automatically, needs admin/root.\n" +
			"   • Join only: registers your device without routing regular internet traffic.",
	)

	pterm.Println()
	pterm.DefaultBox.WithTitle("Connect two computers in 3 steps").Println(
		"Step 1 (Owner):   Run 'stscale serve' on the always-on server, then run 'stscale'\n" +
			"                  and choose 'Invite someone' to copy a Magic String.\n" +
			"Step 2 (Friend):  Install StealthScale on their device, run 'stscale', choose\n" +
			"                  'Join a network', and paste the Magic String.\n" +
			"Step 3 (Verify):  Back on the owner's device, choose 'View devices' to confirm\n" +
			"                  both computers show  ● Online.",
	)
}

func runFriendlyHealthCheck() {
	pterm.DefaultSection.Println("Connection health check")

	spinner, _ := pterm.DefaultSpinner.Start("Checking your StealthScale setup...")
	snap := probeNetworkSnapshot()
	spinner.Stop()

	serverState := pterm.LightYellow("Not running locally")
	if snap.CoordinatorOnline {
		if snap.Healthy {
			serverState = pterm.LightGreen("Healthy & reachable")
		} else {
			serverState = pterm.LightRed("Reachable, but reported an issue (" + snap.Err + ")")
		}
	}

	identityState := pterm.LightYellow("Not created yet (created automatically on first join)")
	if snap.HasSavedIdentity {
		identityState = pterm.LightGreen("Saved on this computer")
	}

	devicesState := "Unavailable (no server reachable)"
	if snap.CoordinatorOnline {
		devicesState = fmt.Sprintf("%d online / %d total", snap.OnlineCount, snap.TotalCount)
	}

	disguiseState := "Configured by the network you join"
	if snap.DecoyDest != "" {
		disguiseState = fmt.Sprintf("%s (%s)", xray.DecoyDisplayName(snap.DecoyDest), snap.DecoyDest)
	}

	_ = pterm.DefaultTable.WithHasHeader(false).WithBoxed(true).WithData(pterm.TableData{
		{"Network server", serverState},
		{"This device ID", identityState},
		{"Devices", devicesState},
		{"Disguise site", disguiseState},
	}).Render()

	pterm.Println()
	if !snap.CoordinatorOnline {
		pterm.Info.Println("Next step: To join someone's network, run 'stscale join'. To start your own, run 'stscale serve'.")
	} else if !snap.Healthy {
		pterm.Warning.Println("Your server responded with an error. Check server logs for details.")
	} else if isWildcardAddress(snap.ListenAddr) {
		pterm.Warning.Printf("Before inviting remote devices, set your server's public IP or domain (currently %q).\n", snap.ListenAddr)
	} else {
		pterm.Success.Println("Everything looks good!")
	}
}

func runInteractiveInviteWizard(snap networkSnapshot) error {
	pterm.DefaultSection.Println("Invite someone to your network")

	var nodeID types.NodeID
	if len(snap.Nodes) > 0 {
		opts := make([]string, 0, len(snap.Nodes)+1)
		nodeMap := make(map[string]types.NodeID, len(snap.Nodes))
		for _, n := range snap.Nodes {
			name := n.GivenName
			if name == "" {
				name = n.Name
			}
			status := "offline"
			if n.Online {
				status = "online"
			}
			label := fmt.Sprintf("Device #%s — %s (%s, %s)", n.Id, name, valueOrDefault(n.User.Name, "no owner"), status)
			opts = append(opts, label)
			if parsed, err := types.ParseNodeID(n.Id); err == nil {
				nodeMap[label] = parsed
			}
		}
		const manualOpt = "Enter a device ID number manually"
		opts = append(opts, manualOpt)

		picked, err := pterm.DefaultInteractiveSelect.
			WithDefaultText("Which device slot is this invite for?").
			WithOptions(opts).
			Show()
		if err != nil {
			return err
		}
		if picked == manualOpt {
			id, err := promptForNodeID()
			if err != nil {
				return err
			}
			nodeID = id
		} else {
			nodeID = nodeMap[picked]
		}
	} else {
		pterm.Info.Println("No device list loaded from a running server. You can still generate an invite by device ID number (e.g. 1).")
		id, err := promptForNodeID()
		if err != nil {
			return err
		}
		nodeID = id
	}

	label, err := pterm.DefaultInteractiveTextInput.
		WithDefaultText("Friendly network name (optional, e.g. 'Home Network')").
		Show()
	if err != nil {
		return err
	}

	addrOverride := ""
	currentAddr := strings.TrimSpace(viper.GetString("xray.listen_addr"))
	if isWildcardAddress(currentAddr) {
		pterm.Warning.Printf("Your server address is currently %q, which other computers can't reach over the internet.\n", valueOrDefault(currentAddr, "empty"))
		addrOverride, err = pterm.DefaultInteractiveTextInput.
			WithDefaultText("Public IP or domain friends should connect to (leave blank to keep default)").
			Show()
		if err != nil {
			return err
		}
	}

	return generateAndDisplayInvite(nodeID, strings.TrimSpace(addrOverride), "", "", strings.TrimSpace(label), false)
}

func promptForNodeID() (types.NodeID, error) {
	raw, err := pterm.DefaultInteractiveTextInput.
		WithDefaultText("Device ID number (e.g. 1)").
		WithDefaultValue("1").
		Show()
	if err != nil {
		return 0, err
	}
	id, err := types.ParseNodeID(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("please enter a valid positive device ID number (got %q): %w", raw, err)
	}
	return id, nil
}

// friendlyConnectionGuide displays a clear, jargon-free box telling the user
// that they are connected and exactly how to route their browser/apps or stop.
func friendlyConnectionGuide(mode, socksAddr, dnsAddr, tunName string) {
	pterm.Println()
	switch mode {
	case "proxy":
		lines := []string{
			"Your private StealthScale tunnel is active!",
			"",
			"To send a browser or app through it (your other apps stay untouched):",
			"  • SOCKS5 / HTTP proxy address:  " + socksAddr,
		}
		if dnsAddr != "" {
			lines = append(lines, "  • Private DNS address:          "+dnsAddr)
		}
		lines = append(lines,
			"",
			"Quick Firefox setup: Settings → Network Settings → Manual proxy configuration",
			"  → SOCKS Host: host from above, Port: port from above, check 'Proxy DNS when using SOCKS v5'.",
			"",
			"Keep this window open while connected. Press Ctrl+C anytime to disconnect.",
		)
		pterm.DefaultBox.
			WithTitle("● Connected — App Proxy Ready").
			WithBoxStyle(pterm.NewStyle(pterm.FgLightGreen)).
			Println(strings.Join(lines, "\n"))
	case "tun":
		pterm.DefaultBox.
			WithTitle("● Connected — Whole Device Tunnel Active").
			WithBoxStyle(pterm.NewStyle(pterm.FgLightGreen)).
			Println(
				"Your device traffic is now routed privately through StealthScale (" + tunName + ").\n" +
					"Non-DNS UDP traffic is blocked automatically so nothing leaks outside the tunnel.\n\n" +
					"Keep this window open while connected. Press Ctrl+C anytime to disconnect.",
			)
	default:
		pterm.DefaultBox.
			WithTitle("● Joined Network Successfully").
			WithBoxStyle(pterm.NewStyle(pterm.FgLightGreen)).
			Println(
				"This device is now registered on your StealthScale network!\n\n" +
					"Next steps:\n" +
					"  • To browse/route apps privately, run 'stscale join' and pick 'Browser & apps proxy'.\n" +
					"  • To see who else is on the network, run 'stscale peers' (or open 'stscale').",
			)
	}
}

// friendlyErrorAdvice translates common technical failures into calm,
// plain-English guidance explaining what happened and what to try next.
func friendlyErrorAdvice(err error) (string, string) {
	if err == nil {
		return "", ""
	}
	msg := strings.ToLower(err.Error())

	switch {
	case strings.Contains(msg, "did not verify") || strings.Contains(msg, "cut off") || strings.Contains(msg, "unexpected characters") || strings.Contains(msg, "invite code"):
		return "The Magic String couldn't be read.",
			"Double-check you copied the ENTIRE Magic String (including the last 4 characters) with no missing letters, or ask the network owner for a fresh one."
	case strings.Contains(msg, "0.0.0.0"):
		return "The invite points to a placeholder address (0.0.0.0).",
			"Ask the network owner to re-create the Magic String with their real public IP or domain name (using --address <ip-or-domain>)."
	case strings.Contains(msg, "http 401") || strings.Contains(msg, "api key"):
		return "This server requires an API key to look up your device.",
			"Ask the network owner for a Magic String (easiest — no API key needed), or pass --api-key / STEALTHSCALE_CLI_API_KEY."
	case strings.Contains(msg, "connection refused"):
		return "Nothing answered at that server address.",
			"Check that the StealthScale server is running, the port is open in the firewall, and your internet connection works."
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded"):
		return "The connection took too long and timed out.",
			"Your network or firewall may be blocking it, or the disguise site may be slow in your region. Try again, or ask the owner to check the decoy site (Cloudflare is safest)."
	case strings.Contains(msg, "vless dial failed") || strings.Contains(msg, "reality"):
		return "Couldn't establish a disguised connection to the server.",
			"The invite may be outdated (for example, if the server owner switched decoy sites). Ask the owner for a fresh Magic String, and make sure the server is reachable on its port."
	case strings.Contains(msg, "permission denied") || strings.Contains(msg, "operation not permitted"):
		return "This step needs administrator/root permissions.",
			"Either re-run with sudo / Administrator, OR choose 'Browser & apps proxy' mode instead (no admin password needed)."
	case strings.Contains(msg, "no such file or directory") && strings.Contains(msg, "sock"):
		return "No StealthScale server is running on this computer.",
			"If you're joining someone else's network, run 'stscale join'. If you're hosting, start the server with 'stscale serve'."
	case strings.Contains(msg, "node key expired"):
		return "This device's login key has expired.",
			"Ask the network owner for a fresh Magic String or pre-auth key to reconnect."
	case errors.Is(err, errInteractiveRegistrationTimedOut):
		return "Waiting for approval timed out before the owner approved this device.",
			"Run 'stscale join' again and ask the network owner to approve the new link while this window stays open."
	default:
		return "Something interrupted that step.",
			"Check the technical detail below and try again. If it keeps happening, share that message with the network owner."
	}
}

func renderFriendlyErrorBox(err error) {
	if err == nil {
		return
	}
	title, advice := friendlyErrorAdvice(err)
	pterm.DefaultBox.
		WithTitle("Could not complete — " + title).
		WithBoxStyle(pterm.NewStyle(pterm.FgLightRed)).
		Println(advice + "\n\nTechnical detail: " + err.Error())
}

func renderFriendlyStep(step, total int, message string) {
	pterm.Info.Printf("[%d/%d] %s\n", step, total, message)
}

func humanRelativeTime(t, now time.Time) string {
	if t.IsZero() {
		return "Never"
	}
	d := now.Sub(t)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		mins := int(d / time.Minute)
		if mins == 1 {
			return "1 min ago"
		}
		return fmt.Sprintf("%d min ago", mins)
	case d < 24*time.Hour:
		hours := int(d / time.Hour)
		if hours == 1 {
			return "1 hour ago"
		}
		return fmt.Sprintf("%d hours ago", hours)
	case d < 48*time.Hour:
		return "yesterday"
	default:
		days := int(d / (24 * time.Hour))
		return fmt.Sprintf("%d days ago", days)
	}
}

func isWildcardAddress(addr string) bool {
	a := strings.TrimSpace(addr)
	return a == "" || a == "0.0.0.0" || a == "::" || a == "[::]"
}

func valueOrDefault(val, fallback string) string {
	if strings.TrimSpace(val) == "" {
		return fallback
	}
	return val
}

func tryCopyToClipboard(text string) bool {
	if clipboard.Unsupported {
		return false
	}
	return clipboard.WriteAll(text) == nil
}
