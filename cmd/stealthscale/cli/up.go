package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pterm/pterm"
	"github.com/spf13/cobra"
	"github.com/tomiwebpro/stealthscale/hscontrol/types"
	"github.com/tomiwebpro/stealthscale/hscontrol/xray"
	"golang.org/x/net/http2"
	"tailscale.com/control/controlbase"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

func init() {
	upCmd.Flags().String("magic", "", "All-in-one disguised Magic String invite (discouraged on multi-user hosts; prefer STEALTHSCALE_MAGIC or --magic-file)")
	upCmd.Flags().String("magic-file", "", "Read the Magic String invite from a 0600 file or '-' for stdin")
	upCmd.Flags().String("coordinator", "", "Coordinator URL (e.g. https://ctl.example.com)")
	upCmd.Flags().String("authkey", "", "Pre-auth key for registration (discouraged on multi-user hosts; prefer STEALTHSCALE_AUTHKEY or --authkey-file)")
	upCmd.Flags().String("authkey-file", "", "Read the pre-auth key from a 0600 file or '-' for stdin")
	upCmd.Flags().String("vless-uri", "", "Stealth endpoint URI (discouraged on multi-user hosts; prefer STEALTHSCALE_VLESS_URI or --vless-uri-file)")
	upCmd.Flags().String("vless-uri-file", "", "Read the VLESS endpoint URI from a 0600 file or '-' for stdin")
	upCmd.Flags().String("node-id", "", "Node ID on the coordinator — fetch the stealth endpoint from its Web UI API (GET /web/api/vless/{id}) instead of copy/pasting --vless-uri")
	upCmd.Flags().String("api-key", "", "Coordinator API key sent as Bearer for the --node-id endpoint fetch (prefer STEALTHSCALE_CLI_API_KEY or --api-key-file)")
	upCmd.Flags().String("api-key-file", "", "Read the coordinator API key from a 0600 file or '-' for stdin")
	upCmd.Flags().String("address", "", "Override the address in the VLESS endpoint (e.g. when the coordinator's xray.listen_addr is 0.0.0.0)")
	upCmd.Flags().String("pbk", "", "Reality public key (hex) for reaching the coordinator's shared TLS front during --node-id discovery (defaults to STEALTHSCALE_PBK)")
	upCmd.Flags().String("sid", "", "Reality short id (hex) for reaching the coordinator's shared TLS front during --node-id discovery (defaults to STEALTHSCALE_SID)")
	upCmd.Flags().String("dest", "", "Reality decoy destination for the coordinator's shared TLS front (default www.cloudflare.com:443)")
	upCmd.Flags().String("fp", "", "uTLS fingerprint for the coordinator's shared TLS front (default chrome)")
	upCmd.Flags().String("socks-addr", "", "Start a local SOCKS5/HTTP-CONNECT proxy tunneling all TCP traffic over VLESS+Reality+Vision (e.g. 127.0.0.1:1080)")
	upCmd.Flags().String("dns-addr", "", "With --socks-addr, start a local UDP/TCP DNS forwarder tunneling queries over VLESS+Reality+Vision (e.g. 127.0.0.1:5353)")
	upCmd.Flags().String("tun", "", "Optional kernel TUN interface name (e.g. stscale0) routing TCP and port-53 DNS over VLESS+Reality+Vision; non-DNS UDP dropped fail-closed")
	upCmd.Flags().Int("tun-mtu", 1280, "MTU for --tun interface")
	upCmd.Flags().Bool("allow-remote-proxy", false, "Allow --socks-addr/--dns-addr to bind non-loopback addresses")
	upCmd.Flags().Bool("allow-plaintext-discovery", false, "Opt-in: allow plain http:// coordinator discovery for non-loopback hosts")
	upCmd.Flags().Bool("allow-non-reality-discovery", false, "Opt-in: allow --node-id HTTPS discovery without Reality --pbk on non-loopback hosts")
	upCmd.Flags().Bool("allow-insecure-transport", false, "Opt-in: allow non-Reality VLESS transports (none/tls/xtls) instead of failing closed")
	// Alias --endpoint for --vless-uri so --vless doesn't sound lame; VLESS is the
	// default transport anyway (xray.enabled=true, security=reality_xtls), no
	// --vless boolean needed. Holepunching via DERP/STUN is exempt.
	upCmd.Flags().String("endpoint", "", "Alias for --vless-uri")
	_ = upCmd.Flags().MarkHidden("endpoint")
	upCmd.Flags().String("hostname", "", "Hostname to register as (defaults to OS hostname)")
	upCmd.Flags().String("state-dir", "", "Directory to persist machine key (defaults to %ProgramData%\\stealthscale on Windows, ~/.stealthscale or /var/lib/stealthscale elsewhere)")
	upCmd.Flags().Bool("insecure", false, "Skip TLS verification for coordinator (useful for self-signed)")
	upCmd.Flags().Duration("timeout", 15*time.Second, "Dial timeout")
	rootCmd.AddCommand(upCmd)
}

var upCmd = &cobra.Command{
	Use:   "up",
	Short: "Join a StealthScale network as a node (unified client)",
	Long: `Join a StealthScale network as a node using the stealth transport.

Every device runs the same binary; 'up' is the client side of the unified
node. It dials the node's stealth endpoint (from --vless-uri / --endpoint,
or fetched from the coordinator with --node-id),
performs the VLESS handshake and establishes the stealth transport. VLESS
+ Reality + uTLS is the default transport (no --vless flag needed;
xray.enabled=true, security=reality_xtls); holepunching via DERP/STUN is
exempt. Once two peers have identified each other, all further transport
is stealth per docs/stealthscale/overview.md#bootstrap-discovery-and-steady-state-transport.

Discovery vs stealth:
  Plain HTTPS GET /key is discovery (allowed non-stealth per overview.md#bootstrap);
  VLESS+Noise registration is stealth. DERP fail-closed is gated on stealth — when
  stealth_satisfied is false, DERP/STUN are suppressed (check via 'stscale health'
  or curl /web/api/derp). See docs/stealthscale/overview.md#bootstrap.

Examples:
  # One-command join — fetch the endpoint from the coordinator (no copy/paste)
  stscale up --coordinator https://ctl.example.com --authkey <key> --node-id 1

  # Same, when the coordinator enforces stealth control (API key required)
  stscale up --coordinator https://ctl.example.com --authkey <key> --api-key <api-key> --node-id 1

  # Coordinator listens on 0.0.0.0: override the non-dialable address
  stscale up --coordinator https://ctl.example.com --authkey <key> --node-id 1 --address 10.0.0.5

  # Fetch VLESS URI from coordinator, then paste into up
  stscale nodes vless 1           # on coordinator, prints table with URI column
  stscale up --coordinator https://ctl.example.com --authkey <key> --vless-uri 'vless://...'

  # One-command join (bash/zsh): fetch URI via subshell
  stscale up --coordinator https://ctl.example.com --authkey <key> \
    --vless-uri "$(stscale nodes vless 1 --one-line)"

  # Alias endpoint
  stscale up --coordinator https://ctl.example.com --authkey <key> --endpoint 'vless://...'

  # Interactive join without a pre-auth key: up prints a
  # registration URL, you approve it, and up polls until
  # the join completes:
  stscale up --coordinator https://ctl.example.com --node-id 1

  # Check stealth/DERP status
  stscale health
  curl -s http://127.0.0.1:8080/web/api/derp | jq .stealth_satisfied
`,
	RunE: func(cmd *cobra.Command, args []string) error {
		magicFlag, _ := cmd.Flags().GetString("magic")
		magicFile, _ := cmd.Flags().GetString("magic-file")
		magicStr, secretErr := readSecretInput(magicFlag, magicFile, "STEALTHSCALE_MAGIC", "--magic")
		if secretErr != nil {
			return secretErr
		}
		coordinator, _ := cmd.Flags().GetString("coordinator")
		authKeyFlag, _ := cmd.Flags().GetString("authkey")
		authKeyFile, _ := cmd.Flags().GetString("authkey-file")
		authKey, secretErr := readSecretInput(authKeyFlag, authKeyFile, "STEALTHSCALE_AUTHKEY", "--authkey")
		if secretErr != nil {
			return secretErr
		}
		vlessURIFlag, _ := cmd.Flags().GetString("vless-uri")
		if vlessURIFlag == "" {
			vlessURIFlag, _ = cmd.Flags().GetString("endpoint")
		}
		vlessURIFile, _ := cmd.Flags().GetString("vless-uri-file")
		vlessURI, secretErr := readSecretInput(vlessURIFlag, vlessURIFile, "STEALTHSCALE_VLESS_URI", "--vless-uri")
		if secretErr != nil {
			return secretErr
		}

		nodeIDStr, _ := cmd.Flags().GetString("node-id")
		apiKeyFlag, _ := cmd.Flags().GetString("api-key")
		apiKeyFile, _ := cmd.Flags().GetString("api-key-file")
		apiKey, secretErr := readSecretInput(apiKeyFlag, apiKeyFile, "STEALTHSCALE_CLI_API_KEY", "--api-key")
		if secretErr != nil {
			return secretErr
		}
		addressOverride, _ := cmd.Flags().GetString("address")
		pbk, _ := cmd.Flags().GetString("pbk")
		if pbk == "" {
			pbk = os.Getenv("STEALTHSCALE_PBK")
		}
		sid, _ := cmd.Flags().GetString("sid")
		if sid == "" {
			sid = os.Getenv("STEALTHSCALE_SID")
		}
		realityDest, _ := cmd.Flags().GetString("dest")
		realityFP, _ := cmd.Flags().GetString("fp")
		hostname, _ := cmd.Flags().GetString("hostname")
		stateDir, _ := cmd.Flags().GetString("state-dir")
		insecure, _ := cmd.Flags().GetBool("insecure")
		timeout, _ := cmd.Flags().GetDuration("timeout")
		socksAddr, _ := cmd.Flags().GetString("socks-addr")
		dnsAddr, _ := cmd.Flags().GetString("dns-addr")
		tunName, _ := cmd.Flags().GetString("tun")
		tunMTU, _ := cmd.Flags().GetInt("tun-mtu")
		allowRemoteProxy, _ := cmd.Flags().GetBool("allow-remote-proxy")
		allowPlaintextDiscovery, _ := cmd.Flags().GetBool("allow-plaintext-discovery")
		allowNonRealityDiscovery, _ := cmd.Flags().GetBool("allow-non-reality-discovery")
		allowInsecureTransport, _ := cmd.Flags().GetBool("allow-insecure-transport")

		return runUpFlow(upOptions{
			magic:                    magicStr,
			coordinator:              coordinator,
			authKey:                  authKey,
			vlessURI:                 vlessURI,
			nodeIDStr:                nodeIDStr,
			apiKey:                   apiKey,
			addressOverride:          addressOverride,
			pbk:                      pbk,
			sid:                      sid,
			realityDest:              realityDest,
			realityFP:                realityFP,
			hostname:                 hostname,
			stateDir:                 stateDir,
			insecure:                 insecure,
			timeout:                  timeout,
			socksAddr:                socksAddr,
			dnsAddr:                  dnsAddr,
			tunName:                  tunName,
			tunMTU:                   tunMTU,
			allowRemoteProxy:         allowRemoteProxy,
			allowPlaintextDiscovery:  allowPlaintextDiscovery,
			allowNonRealityDiscovery: allowNonRealityDiscovery,
			allowInsecureTransport:   allowInsecureTransport,
		})
	},
}

type upOptions struct {
	magic                    string
	coordinator              string
	authKey                  string
	vlessURI                 string
	nodeIDStr                string
	apiKey                   string
	addressOverride          string
	pbk                      string
	sid                      string
	realityDest              string
	realityFP                string
	hostname                 string
	stateDir                 string
	insecure                 bool
	timeout                  time.Duration
	socksAddr                string
	dnsAddr                  string
	tunName                  string
	tunMTU                   int
	allowRemoteProxy         bool
	allowPlaintextDiscovery  bool
	allowNonRealityDiscovery bool
	allowInsecureTransport   bool
}

func runUpFlow(opts upOptions) error {
	coordinator := opts.coordinator
	authKey := opts.authKey
	vlessURI := opts.vlessURI
	nodeIDStr := opts.nodeIDStr
	apiKey := opts.apiKey
	addressOverride := opts.addressOverride
	pbk := opts.pbk
	sid := opts.sid
	realityDest := opts.realityDest
	realityFP := opts.realityFP
	hostname := opts.hostname
	stateDir := opts.stateDir
	insecure := opts.insecure
	timeout := opts.timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	socksAddr := opts.socksAddr
	dnsAddr := opts.dnsAddr
	tunName := opts.tunName
	tunMTU := opts.tunMTU
	allowRemoteProxy := opts.allowRemoteProxy
	allowPlaintextDiscovery := opts.allowPlaintextDiscovery
	allowNonRealityDiscovery := opts.allowNonRealityDiscovery
	allowInsecureTransport := opts.allowInsecureTransport

	var cfg *xray.VLESSConfig
	if opts.magic != "" {
		inv, err := xray.ParseJoinInput(opts.magic)
		if err != nil {
			return fmt.Errorf("invalid Magic String: %w", err)
		}
		cfg = inv.ToVLESSConfig()
		if coordinator == "" {
			coordinator = inv.Coordinator
		}
		if authKey == "" {
			authKey = inv.AuthKey
		}
		if vlessURI == "" {
			vlessURI = cfg.URI()
		}
	}

	// Enforce VLESS as transport: all traffic except holepunching must be stealth.
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// One-command join: fetch the endpoint from the coordinator's
	// Web UI API instead of copy/pasting a ~250-char URI between
	// machines. An explicit --vless-uri/--endpoint still wins.
	if vlessURI == "" && nodeIDStr != "" {
		if coordinator == "" {
			return errNodeIDRequiresCoordinator
		}

		nodeID, err := types.ParseNodeID(nodeIDStr)
		if err != nil {
			return fmt.Errorf("invalid --node-id %q: %w", nodeIDStr, err)
		}

		if apiKey == "" {
			apiKey = os.Getenv("STEALTHSCALE_CLI_API_KEY")
		}

		frontCfg, frontErr := coordinatorFrontConfig(coordinator, pbk, sid, realityDest, realityFP)
		if frontErr != nil {
			return frontErr
		}
		if !allowPlaintextDiscovery || !allowNonRealityDiscovery {
			if u, perr := parseCoordinatorURL(coordinator); perr == nil {
				if !isLoopbackHost(u.Hostname()) {
					if u.Scheme == "http" && !allowPlaintextDiscovery {
						return errPlaintextDiscoveryRefused
					}
					if frontCfg == nil && !allowNonRealityDiscovery {
						return errNonRealityDiscoveryRefused
					}
				}
			}
		}

		pterm.Info.Printf("fetching VLESS endpoint for node %s from %s...\n", nodeIDStr, coordinator)

		vlessURI, err = fetchVLESSURI(ctx, coordinator, nodeID, apiKey, insecure, frontCfg)
		if err != nil {
			if frontCfg == nil {
				return fmt.Errorf("%w\n\nIf the coordinator's control plane is only served on its shared Reality front (https://<host>:443, the default), pass --pbk and --sid (from any node's VLESS URI / `stscale nodes vless <id>`; --dest/--fp if non-default), or use --vless-uri", err)
			}

			return err
		}

		pterm.Success.Println("fetched VLESS endpoint from coordinator")
	}
	if vlessURI == "" {
		return fmt.Errorf(
			"a Magic String (--magic / 'stscale join'), --vless-uri, or --node-id is required\n\n" +
				"Easiest join (guided wizard):\n" +
				"  stscale join\n\n" +
				"One-command join (no copy/paste):\n" +
				"  stscale up --coordinator https://ctl.example.com --authkey <key> --node-id 1\n\n" +
				"Or get a Magic String on the coordinator:\n" +
				"  stscale invite <node-id>",
		)
	}
	if cfg == nil {
		var err error
		cfg, err = xray.ParseVLESSURI(vlessURI)
		if err != nil {
			return fmt.Errorf("invalid --vless-uri: %w", err)
		}
	}
	if allowInsecureTransport {
		cfg.AllowInsecureTLS = true
	} else if cfg.Security != "reality_xtls" && cfg.Security != "reality" && cfg.Security != "" {
		return fmt.Errorf("%w (got security=%q; pass --allow-insecure-transport only for local testing)", errNonRealityTransportRefused, cfg.Security)
	}
	// The fetched (or pasted) URI carries the coordinator's
	// xray.listen_addr, which is often 0.0.0.0 and not dialable
	// from a client — override before dialing.
	if addressOverride != "" {
		cfg.Address = addressOverride
	}
	if coordinator != "" {
		u, err := parseCoordinatorURL(coordinator)
		if err != nil {
			return fmt.Errorf("invalid --coordinator URL %q: %w", coordinator, err)
		}
		if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) && !allowPlaintextDiscovery {
			return errPlaintextDiscoveryRefused
		}
	}
	if authKey == "" {
		pterm.Warning.Println("no --authkey provided; attempting interactive registration (approve the printed registration URL to join)")
	}
	if hostname == "" {
		if hn, err := os.Hostname(); err == nil {
			hostname = hn
			hostname = strings.Split(hostname, ".")[0]
		} else {
			hostname = "stealth-node"
		}
	}
	pterm.Info.Printf("registering as hostname %q\n", hostname)

	pterm.Info.Printf("dialling VLESS %s@%s:%d (security=%s, dest=%s, fp=%s)...\n", cfg.ID[:8]+"...", cfg.Address, cfg.Port, cfg.Security, cfg.Dest, cfg.FP)
	conn, err := xray.DialVLESS(ctx, cfg)
	if err != nil {
		return fmt.Errorf("VLESS dial failed (stealth transport not satisfied): %w\n\nHints:\n- endpoint must be reachable (firewall: shared tcp/443, or xray.listen_port..max_listen_port when a range is configured)\n- UUID/port derived from xray.secret — ensure coordinator's secret is stable\n- pbk/sid mismatch: verify 'stscale nodes vless <id>' output (PBK/SID/Dest/FP columns) matches the client's URI\n- if the URI contains 0.0.0.0 (coordinator's xray.listen_addr), pass --address <public-IP-or-FQDN> or set xray.listen_addr on the coordinator\n- check 'curl http://<coordinator>/web/api/derp | jq .stealth_satisfied' and 'stscale health'", err)
	}
	defer conn.Close()
	pterm.Success.Printf("VLESS handshake succeeded to %s:%d (security=%s, utls=%s)\n", cfg.Address, cfg.Port, cfg.Security, cfg.FP)

	if coordinator == "" {
		pterm.Success.Println("stealth verification complete. Provide --coordinator to register.")
		return nil
	}

	pterm.Info.Println("stealth transport verified; fetching coordinator noise key and performing noise handshake over VLESS...")

	machineKey, err := loadOrCreateMachineKey(stateDir)
	if err != nil {
		return fmt.Errorf("machine key: %w", err)
	}

	nodeKey, err := loadOrCreateNodeKey(stateDir)
	if err != nil {
		return fmt.Errorf("node key: %w", err)
	}

	serverPub, err := fetchServerNoiseKey(ctx, coordinator, insecure, cfg)
	if err != nil {
		return fmt.Errorf("fetching coordinator noise key from %s/key: %w", coordinator, err)
	}
	pterm.Info.Printf("coordinator noise key: %s...\n", serverPub.ShortString())

	noiseConn, err := controlbase.Client(ctx, conn, machineKey, serverPub, uint16(tailcfg.CurrentCapabilityVersion))
	if err != nil {
		return fmt.Errorf("noise handshake over VLESS failed: %w", err)
	}
	defer noiseConn.Close()
	pterm.Success.Println("noise handshake over VLESS succeeded")

	tr := &http2.Transport{
		AllowHTTP: true,
		DialTLSContext: func(context.Context, string, string, *tls.Config) (net.Conn, error) {
			return noiseConn, nil
		},
	}
	defer tr.CloseIdleConnections()

	regReq := tailcfg.RegisterRequest{
		Version:  tailcfg.CurrentCapabilityVersion,
		NodeKey:  nodeKey.Public(),
		Hostinfo: &tailcfg.Hostinfo{Hostname: hostname},
	}

	if authKey != "" {
		//nolint:exhaustruct_v5 // only the auth key is set on the registration
		regReq.Auth = &tailcfg.RegisterResponseAuth{AuthKey: authKey}
	}

	pterm.Info.Println("sending RegisterRequest over VLESS+noise (HTTP/2)...")

	regResp, err := registerOnce(ctx, tr, regReq)
	if err != nil {
		return err
	}

	if regResp.NodeKeyExpired {
		return errRegisterNodeKeyExpired
	}

	if !regResp.MachineAuthorized {
		regResp, err = completeInteractiveRegistration(ctx, tr, regReq, regResp.AuthURL, interactiveRegistrationTimeout)
		if err != nil {
			return err
		}
	}
	pterm.Success.Printf("registered as %s (authorized=%v, nodeKey=%s)\n", hostname, regResp.MachineAuthorized, nodeKey.Public().ShortString())

	if tunName != "" {
		bridge, err := xray.OpenTUN(xray.TUNBridgeConfig{
			VLESS:                  cfg,
			InterfaceName:          tunName,
			MTU:                    tunMTU,
			AllowInsecureTransport: allowInsecureTransport,
			DialTimeout:            timeout,
		})
		if err != nil {
			return fmt.Errorf("configuring TUN interface: %w", err)
		}
		proxyCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if actualName, nerr := bridge.Name(); nerr == nil {
			pterm.Success.Printf("TUN interface %s active (VLESS+Reality+Vision fail-closed; non-DNS UDP dropped)\n", actualName)
		}
		if socksAddr == "" && dnsAddr == "" {
			return bridge.Run(proxyCtx)
		}
		go func() {
			if rerr := bridge.Run(proxyCtx); rerr != nil {
				pterm.Error.Printf("TUN bridge exited: %v\n", rerr)
				stop()
			}
		}()
	}

	if socksAddr != "" {
		proxy, err := xray.NewLocalProxy(xray.LocalProxyConfig{
			VLESS:                  cfg,
			ListenAddr:             socksAddr,
			DNSListenAddr:          dnsAddr,
			AllowRemoteBind:        allowRemoteProxy,
			AllowInsecureTransport: allowInsecureTransport,
			DialTimeout:            timeout,
		})
		if err != nil {
			return fmt.Errorf("configuring local stealth proxy: %w", err)
		}
		proxyCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := proxy.Start(proxyCtx); err != nil {
			return err
		}
		pterm.Success.Printf("routing network activity via VLESS+Reality proxy on %s", proxy.Addr())
		if da := proxy.DNSAddr(); da != "" {
			pterm.Success.Printf("routing DNS queries via VLESS+Reality on %s", da)
		}
		return proxy.Run(proxyCtx)
	}

	pterm.Success.Println("node is ready to serve as coordinator+client (unified). Pass --socks-addr 127.0.0.1:1080 or run 'stscale proxy' to route traffic through StealthScale.")
	return nil
}

// interactiveRegistrationTimeout bounds how long `stscale up`
// waits for an interactive registration to be approved: the
// coordinator holds each followup poll open until the
// operator's verdict arrives, so this is an upper bound for
// a slow approval, not a busy loop.
const interactiveRegistrationTimeout = 10 * time.Minute

// interactivePollRetryDelay backs off between followup polls
// when the coordinator answers immediately (its own wait
// window expired, or it restarted the session) instead of
// holding the poll open.
const interactivePollRetryDelay = 500 * time.Millisecond

// registerOnce sends one RegisterRequest over the
// noise-backed HTTP/2 transport and decodes the
// coordinator's answer. It is the single request unit of
// both the pre-auth-key join and the interactive
// registration followup polls.
func registerOnce(
	ctx context.Context,
	tr http.RoundTripper,
	req tailcfg.RegisterRequest,
) (*tailcfg.RegisterResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshaling register request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://control/machine/register", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("creating register request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := tr.RoundTrip(httpReq)
	if err != nil {
		return nil, fmt.Errorf("register RoundTrip over VLESS+noise: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var errBody bytes.Buffer

		_, _ = errBody.ReadFrom(resp.Body)

		return nil, fmt.Errorf("%w: HTTP %d: %s", errRegisterFailed, resp.StatusCode, errBody.String())
	}

	var regResp tailcfg.RegisterResponse

	err = json.NewDecoder(resp.Body).Decode(&regResp)
	if err != nil {
		return nil, fmt.Errorf("decoding register response: %w", err)
	}

	if regResp.Error != "" {
		return nil, fmt.Errorf("%w: %s", errRegisterError, regResp.Error)
	}

	return &regResp, nil
}

// completeInteractiveRegistration performs the pending half
// of an interactive (no pre-auth key) registration: it
// prints the registration URL the operator must complete,
// then polls the coordinator's followup endpoint
// (RegisterRequest.Followup) until the operator's verdict
// turns the join into an authorized node. The coordinator
// restarts the session by answering a poll with a fresh
// AuthURL (rejection or expiry); the new URL is surfaced
// and polled in turn.
func completeInteractiveRegistration(
	ctx context.Context,
	tr http.RoundTripper,
	req tailcfg.RegisterRequest,
	authURL string,
	timeout time.Duration,
) (*tailcfg.RegisterResponse, error) {
	if authURL == "" {
		return nil, errRegisterNotAuthorized
	}

	pterm.Warning.Println(pendingRegistrationMessage(authURL))
	pterm.Info.Printf("waiting for the operator to approve the registration (up to %s)...\n", timeout)

	// The dial-timeout context is far too short for an
	// operator to approve the join in a browser; poll under
	// a fresh budget instead.
	pollCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()

	// The followup poll is a plain RegisterRequest carrying
	// the session's followup URL and no auth key: the
	// coordinator identifies the pending session by the auth
	// ID in the URL and the Noise session by the machine
	// key, so the node identity must stay on every poll.
	req.Followup = authURL
	req.Auth = nil

	var lastErr error

	for {
		resp, err := registerOnce(pollCtx, tr, req)
		if err != nil {
			// The coordinator's wait window expired (or the
			// connection dropped) before the verdict arrived:
			// expected while the operator has not completed
			// the registration URL yet. Retry within budget.
			lastErr = err
		} else if resp.NodeKeyExpired {
			return nil, errRegisterNodeKeyExpired
		} else if resp.MachineAuthorized {
			return resp, nil
		} else if resp.AuthURL == "" {
			return nil, errRegisterNotAuthorized
		} else if resp.AuthURL != authURL {
			// The coordinator restarted the session (the
			// registration was rejected or expired): keep
			// polling the fresh URL and surface it — the
			// operator must act on the new URL.
			authURL = resp.AuthURL

			req.Followup = authURL

			pterm.Warning.Println(pendingRegistrationMessage(authURL))
		}

		select {
		case <-pollCtx.Done():
			if lastErr != nil {
				return nil, fmt.Errorf("%w within %s: %w", errInteractiveRegistrationTimedOut, timeout, lastErr)
			}

			return nil, fmt.Errorf("%w within %s", errInteractiveRegistrationTimedOut, timeout)
		case <-time.After(interactivePollRetryDelay):
		}
	}
}

// pendingRegistrationMessage renders the warning shown when the
// coordinator has not authorized the registration yet. The
// response's AuthURL is the node's registration URL — it embeds
// the auth ID and is the only handle the operator has on the
// pending session (opening it renders the exact
// `stealthscale auth register --auth-id <id> --user <user>`
// command for the web provider, or the OIDC confirmation
// interstitial; the approve/reject endpoints deliberately refuse
// registration sessions), so it must be surfaced verbatim
// instead of a generic hint that sends the operator hunting for
// the auth ID.
func pendingRegistrationMessage(authURL string) string {
	if authURL == "" {
		return "register response: machine not yet authorized (check authkey or approve via coordinator)"
	}

	return "register response: machine not yet authorized. Complete the registration at: " +
		authURL
}

// resolveStateDir returns the directory holding the node's
// persistent identity keys: the --state-dir flag when given,
// ~/.stealthscale otherwise (%TEMP%\stealthscale on Windows
// when the home directory cannot be resolved).
func resolveStateDir(stateDir string) string {
	if stateDir != "" {
		return stateDir
	}

	home, err := os.UserHomeDir()
	if err == nil {
		return filepath.Join(home, ".stealthscale")
	}

	// os.TempDir handles Windows (%TEMP%), Linux (/tmp) and darwin correctly.
	return filepath.Join(os.TempDir(), "stealthscale")
}

func loadOrCreateMachineKey(stateDir string) (key.MachinePrivate, error) {
	var zero key.MachinePrivate

	stateDir = resolveStateDir(stateDir)

	mkdirErr := os.MkdirAll(stateDir, 0o700)
	if mkdirErr != nil {
		return zero, mkdirErr
	}
	keyPath := filepath.Join(stateDir, "machine.key")
	if data, err := os.ReadFile(keyPath); err == nil {
		var k key.MachinePrivate
		if err := k.UnmarshalText(bytes.TrimSpace(data)); err == nil {
			return k, nil
		}
	}
	k := key.NewMachine()
	text, err := k.MarshalText()
	if err != nil {
		return zero, err
	}

	writeErr := os.WriteFile(keyPath, text, 0o600)
	if writeErr != nil {
		return zero, writeErr
	}
	return k, nil
}

// loadOrCreateNodeKey persists the node's NodePrivate key in
// stateDir/node.key, generating it on first run. Reusing the key
// across runs is what lets the coordinator's restart fast-path
// (HandleNodeFromPreAuthKey: an existing node re-registering with
// the same node key skips pre-auth-key validation) re-register a
// restarted node without a fresh valid key — a fresh key on every
// run would force the rotation path, which requires a valid
// (unspent) pre-auth key. Mirrors loadOrCreateMachineKey; both keys
// share the state dir so one --state-dir backs the whole identity.
func loadOrCreateNodeKey(stateDir string) (key.NodePrivate, error) {
	var zero key.NodePrivate

	stateDir = resolveStateDir(stateDir)

	mkdirErr := os.MkdirAll(stateDir, 0o700)
	if mkdirErr != nil {
		return zero, mkdirErr
	}

	keyPath := filepath.Join(stateDir, "node.key")

	data, readErr := os.ReadFile(keyPath)
	if readErr == nil {
		var k key.NodePrivate

		unmarshalErr := k.UnmarshalText(bytes.TrimSpace(data))
		if unmarshalErr == nil {
			return k, nil
		}
	}

	k := key.NewNode()

	text, err := k.MarshalText()
	if err != nil {
		return zero, err
	}

	writeErr := os.WriteFile(keyPath, text, 0o600)
	if writeErr != nil {
		return zero, writeErr
	}

	return k, nil
}

// parseCoordinatorURL parses a coordinator URL, defaulting a scheme-less
// value to https:// so discovery carries API keys over TLS.
func parseCoordinatorURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("empty coordinator URL")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}

	return url.Parse(raw)
}

// coordinatorFrontConfig builds the transport-only VLESS config used to
// authenticate the coordinator's shared Reality front during --node-id
// discovery. A node not yet registered has no endpoint UUID to authenticate
// with, so the operator supplies the coordinator-wide Reality public key and
// short id (present in any node's VLESS URI). Returns nil when no public key
// is given, which keeps plain/local coordinator URLs working unchanged.
func coordinatorFrontConfig(
	coordinator, pbk, sid, dest, fp string,
) (*xray.VLESSConfig, error) {
	pbk = strings.TrimSpace(pbk)
	if pbk == "" {
		return nil, nil //nolint:nilnil // absence of front params selects plain discovery
	}

	u, err := parseCoordinatorURL(coordinator)
	if err != nil {
		return nil, fmt.Errorf("invalid --coordinator URL %q: %w", coordinator, err)
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("invalid --coordinator URL %q: missing host", coordinator)
	}
	port := 443
	if u.Port() != "" {
		port, err = strconv.Atoi(u.Port())
		if err != nil || port <= 0 || port > 65535 {
			return nil, fmt.Errorf("invalid --coordinator URL %q: bad port", coordinator)
		}
	} else if u.Scheme == "http" {
		port = 80
	}
	if strings.TrimSpace(dest) == "" {
		dest = "www.cloudflare.com:443"
	}
	if strings.TrimSpace(fp) == "" {
		fp = "chrome"
	}

	return &xray.VLESSConfig{
		Network:   "tcp",
		Address:   host,
		Port:      port,
		Security:  "reality_xtls",
		Timeout:   15 * time.Second,
		Dest:      strings.TrimSpace(dest),
		FP:        strings.TrimSpace(fp),
		PublicKey: pbk,
		ShortID:   strings.TrimSpace(sid),
		SpiderX:   "/",
	}, nil //nolint:exhaustruct_v5 // front-only transport config has no node UUID
}

func fetchServerNoiseKey(
	ctx context.Context,
	coordinator string,
	insecure bool,
	endpoint *xray.VLESSConfig,
) (key.MachinePublic, error) {
	var zero key.MachinePublic

	u, err := parseCoordinatorURL(coordinator)
	if err != nil {
		return zero, err
	}
	// Ensure we hit /key with capability version query
	keyURL := strings.TrimSuffix(coordinator, "/") + fmt.Sprintf("/key?v=%d", tailcfg.CurrentCapabilityVersion)
	if u.Scheme == "" {
		if endpointUsesReality(endpoint) {
			keyURL = "https://" + keyURL
		} else {
			keyURL = "http://" + keyURL
		}
	}
	httpClient, cleanup := newCoordinatorHTTPClient(keyURL, insecure, endpoint)
	defer cleanup()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, keyURL, nil)
	if err != nil {
		return zero, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return zero, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return zero, fmt.Errorf("GET %s: HTTP %d", keyURL, resp.StatusCode)
	}
	var k tailcfg.OverTLSPublicKeyResponse
	if err := json.NewDecoder(resp.Body).Decode(&k); err != nil {
		return zero, fmt.Errorf("decoding /key response: %w", err)
	}
	if k.PublicKey.IsZero() {
		return zero, fmt.Errorf("server returned zero Noise public key")
	}
	return k.PublicKey, nil
}

// endpointUsesReality reports whether the endpoint carries usable Reality
// parameters that can authenticate a TLS front for control-plane requests.
func endpointUsesReality(cfg *xray.VLESSConfig) bool {
	if cfg == nil || cfg.PublicKey == "" {
		return false
	}
	switch cfg.Security {
	case "", "reality", "reality_xtls":
		return true
	default:
		return false
	}
}

// newCoordinatorHTTPClient builds the HTTP client for a coordinator request.
// When the coordinator URL is HTTPS and endpoint is a Reality VLESS config,
// requests are carried inside a Reality-authenticated TLS stream to the
// endpoint's address/port (the shared TLS front) instead of a plain HTTPS
// control port. Plain HTTP URLs (local/loopback discovery) and non-Reality
// deployments use the URL as given. The returned cleanup closes idle
// connections.
func newCoordinatorHTTPClient(
	rawURL string,
	insecure bool,
	endpoint *xray.VLESSConfig,
) (*http.Client, func()) {
	u, _ := parseCoordinatorURL(rawURL)

	if u != nil && u.Scheme == "https" && endpointUsesReality(endpoint) {
		//nolint:exhaustruct_v5 // partial Transport literal is deliberate
		base := &http.Transport{
			DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return xray.DialRealityTLS(ctx, endpoint)
			},
			DisableKeepAlives: false,
		}
		tr := &uaRoundTripper{rt: base, ua: realityUserAgent(endpoint.FP)}

		return &http.Client{Timeout: 10 * time.Second, Transport: tr}, base.CloseIdleConnections
	}

	//nolint:exhaustruct_v5 // partial literal is deliberate
	httpClient := &http.Client{Timeout: 10 * time.Second}
	if insecure || (u != nil && u.Scheme == "http") {
		//nolint:exhaustruct_v5 // partial literal is deliberate
		tr := &http.Transport{
			//nolint:gosec // intentionally insecure for self-signed coordinators
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:exhaustruct_v5
		}
		httpClient.Transport = tr
	}

	return httpClient, httpClient.CloseIdleConnections
}

// vlessEndpointResponse is the JSON body served by the
// coordinator's GET /web/api/vless/{id}
// (hscontrol/webui/webui.go handleVLESS).
type vlessEndpointResponse struct {
	NodeID  string            `json:"nodeID"`
	UUID    string            `json:"uuid"`
	Port    int               `json:"port"`
	URI     string            `json:"uri"`
	Address string            `json:"address"`
	Config  *xray.VLESSConfig `json:"config"`
}

// Static errors for the --node-id endpoint fetch. The
// dynamic parts (URL, status code, actionable hint) are
// added by the caller via %w formatting (err113).
var (
	errNodeIDRequiresCoordinator = errors.New(
		"--node-id requires --coordinator: the VLESS endpoint is fetched from the coordinator's Web UI API",
	)
	errPlaintextDiscoveryRefused = errors.New(
		"refusing plaintext http:// coordinator discovery for non-loopback host (use https:// with --pbk, or pass --allow-plaintext-discovery for testing)",
	)
	errNonRealityDiscoveryRefused = errors.New(
		"refusing non-Reality --node-id discovery on non-loopback host (pass --pbk/--sid to ride the shared Reality front, or --allow-non-reality-discovery)",
	)
	errNonRealityTransportRefused = errors.New(
		"refusing non-Reality VLESS transport: security=reality_xtls is required",
	)
	errFetchVLESSStatus = errors.New("fetching VLESS endpoint")
	errNoVLESSURI       = errors.New("coordinator returned no VLESS URI")
)

type uaRoundTripper struct {
	rt http.RoundTripper
	ua string
}

func (u *uaRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if clone.Header.Get("User-Agent") == "" {
		clone.Header.Set("User-Agent", u.ua)
	}
	return u.rt.RoundTrip(clone)
}

func realityUserAgent(fp string) string {
	switch strings.ToLower(fp) {
	case "firefox":
		return "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:135.0) Gecko/20100101 Firefox/135.0"
	case "safari":
		return "Mozilla/5.0 (Macintosh; Intel Mac OS X 14_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.2 Safari/605.1.15"
	case "ios", "ios_auto":
		return "Mozilla/5.0 (iPhone; CPU iPhone OS 18_2 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.2 Mobile/15E148 Safari/604.1"
	default:
		return "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36"
	}
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSpace(strings.ToLower(host))
	if h == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(h)
	return err == nil && addr.Unmap().IsLoopback()
}

// Static errors for the machine-API register flow, same
// pattern: the dynamic parts (status code, response body,
// budget) are added by the caller via %w formatting.
var (
	errRegisterFailed                  = errors.New("register failed")
	errRegisterError                   = errors.New("register error")
	errRegisterNodeKeyExpired          = errors.New("register response: node key expired")
	errRegisterNotAuthorized           = errors.New("register response: machine not authorized and no registration URL provided")
	errInteractiveRegistrationTimedOut = errors.New("interactive registration not completed")
)

// fetchVLESSURI fetches a node's VLESS endpoint URI from the
// coordinator's Web UI API (GET /web/api/vless/{id}), collapsing
// the join flow to one command per machine: neither the ~250-char
// URI nor the node ID has to be copied between coordinator and
// client.
//
// The URI carries server-secret-derived material (pbk, sid, dest)
// that the client cannot compute locally, so it must come from the
// coordinator. When stealth control enforcement is on
// (xray.stealth.enforce_control), the Web UI API requires an API
// key — pass it via --api-key or STEALTHSCALE_CLI_API_KEY.
func fetchVLESSURI(
	ctx context.Context,
	coordinator string,
	nodeID types.NodeID,
	apiKey string,
	insecure bool,
	front *xray.VLESSConfig,
) (string, error) {
	_, err := parseCoordinatorURL(coordinator)
	if err != nil {
		return "", fmt.Errorf("invalid --coordinator URL %q: %w", coordinator, err)
	}

	endpointURL := strings.TrimSuffix(coordinator, "/") + "/web/api/vless/" + strconv.FormatUint(uint64(nodeID), 10)
	if !strings.Contains(coordinator, "://") {
		// The fetch may carry a Bearer API key, so default to HTTPS
		// for scheme-less coordinator URLs; pass http:// explicitly
		// for local plain-HTTP coordinators.
		endpointURL = "https://" + endpointURL
	}

	httpClient, cleanup := newCoordinatorHTTPClient(endpointURL, insecure, front)
	defer cleanup()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointURL, nil)
	if err != nil {
		return "", err
	}

	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetching VLESS endpoint from %s: %w", endpointURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		hint := ""

		if resp.StatusCode == http.StatusUnauthorized {
			hint = "\n\nThe coordinator requires an API key for its Web UI API (xray.stealth.enforce_control is enabled). Create one with 'stscale apikeys create' and pass it via --api-key or STEALTHSCALE_CLI_API_KEY."
		}

		return "", fmt.Errorf("%w from %s: HTTP %d%s", errFetchVLESSStatus, endpointURL, resp.StatusCode, hint)
	}

	var ep vlessEndpointResponse

	decodeErr := json.NewDecoder(resp.Body).Decode(&ep)
	if decodeErr != nil {
		return "", fmt.Errorf("decoding VLESS endpoint response from %s: %w", endpointURL, decodeErr)
	}

	if ep.URI == "" {
		return "", fmt.Errorf("%w for node %d: %s", errNoVLESSURI, uint64(nodeID), endpointURL)
	}

	return ep.URI, nil
}
