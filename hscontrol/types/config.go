package types

import (
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/prometheus/common/model"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/viper"
	"github.com/tomiwebpro/stealthscale/hscontrol/util"
	"go4.org/netipx"
	"tailscale.com/net/tsaddr"
	"tailscale.com/tailcfg"
	"tailscale.com/types/dnstype"
	"tailscale.com/util/set"
)

const (
	PKCEMethodPlain string = "plain"
	PKCEMethodS256  string = "S256"

	defaultNodeStoreBatchSize = 100
)

var (
	errOidcMutuallyExclusive     = errors.New("oidc_client_secret and oidc_client_secret_path are mutually exclusive")
	errOIDCIssuerInvalid         = errors.New("oidc.issuer must be a valid http(s) URL")
	errOIDCClientIDRequired      = errors.New("oidc.client_id is required when oidc.issuer is set")
	errOIDCClientSecretRequired  = errors.New("oidc.client_secret or oidc.client_secret_path is required when oidc.issuer is set")
	errServerURLSuffix           = errors.New("server_url cannot be part of base_domain in a way that could make the DERP and stealthscale server unreachable")
	errServerURLSame             = errors.New("server_url cannot use the same domain as base_domain in a way that could make the DERP and stealthscale server unreachable")
	errInvalidPKCEMethod         = errors.New("pkce.method must be either 'plain' or 'S256'")
	errTrustedProxyZeroRange     = errors.New("0.0.0.0/0 and ::/0 are not allowed")
	ErrNoPrefixConfigured        = errors.New("no IPv4 or IPv6 prefix configured, minimum one prefix is required")
	ErrInvalidAllocationStrategy = errors.New("invalid prefix allocation strategy")
)

type IPAllocationStrategy string

const (
	IPAllocationStrategySequential IPAllocationStrategy = "sequential"
	IPAllocationStrategyRandom     IPAllocationStrategy = "random"
)

type PolicyMode string

const (
	PolicyModeDB   = "database"
	PolicyModeFile = "file"
)

// EphemeralConfig contains configuration for ephemeral node lifecycle.
type EphemeralConfig struct {
	// InactivityTimeout is how long an ephemeral node can be offline
	// before it is automatically deleted.
	InactivityTimeout time.Duration
}

// HARouteConfig contains configuration for HA subnet router health probing.
type HARouteConfig struct {
	// ProbeInterval is how often HA subnet routers are probed.
	// A zero or negative duration disables probing.
	ProbeInterval time.Duration

	// ProbeTimeout is the maximum time to wait for a probe response
	// before declaring a node unhealthy. Must be less than [HARouteConfig.ProbeInterval].
	ProbeTimeout time.Duration
}

// RouteConfig contains configuration for route behaviour.
type RouteConfig struct {
	HA HARouteConfig
}

// PreAuthKeysConfig contains configuration for pre-auth key lifecycle.
type PreAuthKeysConfig struct {
	// RevokedRetention is how long a soft-revoked pre-auth key (revoked via the
	// v2 API's DELETE) is kept retrievable before the background collector
	// hard-deletes it. A zero or negative duration disables the collector.
	RevokedRetention time.Duration
}

// NodeConfig contains configuration for node lifecycle and expiry.
type NodeConfig struct {
	// Expiry is the default key expiry duration for non-tagged nodes.
	// Applies to all registration methods (auth key, CLI, web, OIDC).
	// Tagged nodes are exempt and never expire.
	// A zero/negative duration means no default expiry (nodes never expire).
	Expiry time.Duration

	// Ephemeral contains configuration for ephemeral node lifecycle.
	Ephemeral EphemeralConfig

	// Routes contains configuration for route behaviour.
	Routes RouteConfig
}

// Config contains the initial StealthScale configuration.
type Config struct {
	ServerURL           string
	Addr                string
	MetricsAddr         string
	TrustedProxies      []netip.Prefix
	Node                NodeConfig
	PreAuthKeys         PreAuthKeysConfig
	PrefixV4            *netip.Prefix
	PrefixV6            *netip.Prefix
	IPAllocation        IPAllocationStrategy
	NoisePrivateKeyPath string
	BaseDomain          string
	Log                 LogConfig
	DisableUpdateCheck  bool

	Database DatabaseConfig

	DERP DERPConfig

	TLS TLSConfig

	ACMEURL   string
	ACMEEmail string

	// DNSConfig is the stealthscale representation of the DNS configuration.
	// It is kept in the config update for some settings that are
	// not directly converted into a [tailcfg.DNSConfig].
	DNSConfig DNSConfig

	// TailcfgDNSConfig is the tailcfg representation of the DNS configuration,
	// it can be used directly when sending Netmaps to clients.
	TailcfgDNSConfig *tailcfg.DNSConfig

	UnixSocket           string
	UnixSocketPermission fs.FileMode

	OIDC OIDCConfig

	LogTail    LogTailConfig
	Taildrop   TaildropConfig
	AutoUpdate AutoUpdateConfig

	CLI CLIConfig

	Policy PolicyConfig

	XRay XRayConfig

	Tuning Tuning
}

// XRayConfig contains configuration for the XRay/VLESS transport layer.
// When enabled, the server replaces WireGuard with VLESS+uTLS as the
// transport for Tailscale control plane traffic.
//
// Default security is "reality_xtls" (VLESS+Reality via XTLS with uTLS
// ClientHello fingerprinting). DERP fallback is gated by stealth — it only
// activates when stealth checks pass (fail-closed).
type XRayConfig struct {
	// Enabled turns on the VLESS transport listeners.
	Enabled bool

	// ListenAddr is the address the VLESS listeners bind to.
	ListenAddr string

	// BaseListenPort is the first port in the VLESS allocation range.
	// When BaseListenPort == MaxListenPort (the default, 443) every node
	// shares one Reality listener on that port and the VLESS UUID selects
	// the node after the handshake.
	BaseListenPort int

	// MaxListenPort is the last port in the VLESS allocation range.
	MaxListenPort int

	// Security is the transport security mode:
	// "none", "tls", "xtls", or "reality_xtls" (default).
	// "reality_xtls" is VLESS+Reality via XTLS+uTLS — the stealth transport.
	Security string

	// CertFile and KeyFile are required when Security is "tls", "xtls" or
	// "reality_xtls" and Reality is not using a dest-based handshake.
	CertFile string
	KeyFile  string

	// Timeout is the connection idle timeout.
	Timeout time.Duration

	// Reality holds XTLS-Reality parameters when Security == "reality_xtls".
	// When unset, sensible defaults are used (dest = www.cloudflare.com:443).
	Reality RealityConfig

	// UTLS fingerprint to mimic (chrome, firefox, safari, randomized, etc).
	// Only effective with reality_xtls.
	UTLSFingerprint string

	// Stealth controls DERP fallback and handshake enforcement policy.
	Stealth StealthConfig

	// ExitNode controls whether registered nodes may tunnel outbound TCP/DNS
	// traffic through this coordinator over VLESS+Reality. Disabled by default.
	ExitNode ExitNodeConfig

	// StrictUUID disables unknown-UUID bootstrap acceptance on the shared
	// listener so only registered node UUIDs receive a VLESS ack.
	StrictUUID bool

	// Secret is the per-server secret used to derive node endpoint UUIDs and
	// ports. Populated by InitIdentity; do not set directly.
	Secret string

	// SecretPath optionally loads Secret from a 0600 file instead of inline YAML.
	SecretPath string
}

// ExitNodeConfig controls server-side VLESS exit-node tunneling (TCP and
// DNS-over-VLESS). Disabled by default; when enabled, private/loopback/link-local
// destinations are blocked unless AllowPrivate is explicitly set.
type ExitNodeConfig struct {
	Enabled      bool          `mapstructure:"enabled"`
	AllowPrivate bool          `mapstructure:"allow_private"`
	AllowDNS     bool          `mapstructure:"allow_dns"`
	DNSUpstream  string        `mapstructure:"dns_upstream"`
	DialTimeout  time.Duration `mapstructure:"dial_timeout"`
}

// RealityConfig holds XTLS-Reality handshake parameters.
// Reality makes the VLESS endpoint indistinguishable from a legitimate TLS
// site by performing a Reality handshake to a dest site.
type RealityConfig struct {
	// Dest is the decoy destination (e.g. "www.cloudflare.com:443").
	// If empty, defaults to www.cloudflare.com:443 (avoids the 8192-byte
	// microsoft.com cert bug: Xray-core#6402).
	Dest string `mapstructure:"dest"`

	// ServerNames is the list of SNI values that pass Reality verification.
	// Must match domains actually served by Dest to avoid SNI-mismatch
	// active-probe leaks. Defaults to hosts matching Dest (e.g.
	// [www.cloudflare.com, cloudflare.com] for www.cloudflare.com:443).
	ServerNames []string `mapstructure:"server_names"`

	// PrivateKey is the Reality private key (hex). If empty, auto-generated.
	PrivateKey string `mapstructure:"private_key"`

	// PrivateKeyPath optionally loads PrivateKey from a 0600 file instead of inline YAML.
	PrivateKeyPath string `mapstructure:"private_key_path"`

	// PublicKey is the derived public key for clients (hex, auto if empty).
	PublicKey string `mapstructure:"public_key"`

	// ShortID is the Reality short ID (hex, 0-8 bytes). Kept for backward
	// compat; prefer ShortIDs.
	ShortID string `mapstructure:"short_id"`

	// ShortIDs is the list of accepted short IDs. When empty but ShortID is
	// set, it is populated from ShortID. When both empty, an 8-hex-digit id
	// is derived from the server secret.
	ShortIDs []string `mapstructure:"short_ids"`

	// SpiderX is the Reality spiderX path prefix.
	SpiderX string `mapstructure:"spider_x"`

	// MaxTimeDiff bounds the allowed clock skew on the Reality ClientHello
	// timestamp (replay resistance). Defaults to 2m when unset.
	MaxTimeDiff time.Duration `mapstructure:"max_time_diff"`

	// DecoyProxy routes all server-to-decoy egress (MirrorConn,
	// ProbeRealityDest, and post-handshake record priming) through an upstream
	// socks5://, socks5h://, http://, or https:// proxy so the server's real IP
	// never dials dest directly.
	DecoyProxy string `mapstructure:"decoy_proxy"`

	// RequireDecoyProxy fails closed at startup and on every decoy dial if
	// DecoyProxy is unset or unreachable.
	RequireDecoyProxy bool `mapstructure:"require_decoy_proxy"`
}

// StealthConfig gates DERP fallback on stealth verification.
// When enabled (default with reality_xtls), DERP relays are only offered
// when the VLESS+Reality transport passes stealth checks. If stealth is
// not satisfied, DERP fallback is suppressed (fail-closed) to avoid leaking
// fingerprintable relay traffic.
type StealthConfig struct {
	// Enforce disables DERP fallback unless stealth checks pass.
	Enforce bool `mapstructure:"enforce"`

	// EnforceControl disables the legacy plaintext Tailscale Noise (/ts2021)
	// registration endpoint on the public router, forcing node registration to
	// occur only over the stealth VLESS transport. Defaults to true (see
	// viper.SetDefault for "xray.stealth.enforce_control"); turn it off only
	// when stock (non-stealth-capable) clients must be able to register.
	EnforceControl bool `mapstructure:"enforce_control"`

	// ProbeInterval is how often stealth probes run.
	ProbeInterval time.Duration `mapstructure:"probe_interval"`

	// ProbeTimeout is the stealth probe timeout.
	ProbeTimeout time.Duration `mapstructure:"probe_timeout"`
}

// DefaultServerNamesForDest derives SNI values consistent with dest so
// Reality never advertises unrelated decoy domains that fail SNI checks
// against the forwarded decoy server.
func DefaultServerNamesForDest(dest string) []string {
	d := strings.TrimSpace(dest)
	if d == "" {
		d = "www.cloudflare.com:443"
	}
	if strings.Contains(d, "://") {
		if u, err := url.Parse(d); err == nil && u.Hostname() != "" {
			d = u.Hostname()
		}
	}
	host := d
	if h, _, err := net.SplitHostPort(d); err == nil && h != "" {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return []string{"www.cloudflare.com", "cloudflare.com"}
	}
	if _, err := netip.ParseAddr(host); err == nil {
		// IP literal dest (local testing): keep standard decoy fallback name.
		return []string{"www.cloudflare.com", "cloudflare.com"}
	}
	if strings.HasPrefix(host, "www.") && len(host) > 4 {
		return []string{host, strings.TrimPrefix(host, "www.")}
	}
	return []string{host}
}

// ServerNameMatchesDest reports whether sni is plausibly served by destHost
// (exact match, same host without/with "www.", or same parent domain).
func ServerNameMatchesDest(dest, sni string) bool {
	return serverNameMatchesDest(dest, sni)
}

// serverNameMatchesDest reports whether sni is plausibly served by destHost
// (exact match, same host without/with "www.", or same parent domain).
func serverNameMatchesDest(dest, sni string) bool {
	d := strings.TrimSpace(dest)
	if d == "" {
		d = "www.cloudflare.com:443"
	}
	if strings.Contains(d, "://") {
		if u, err := url.Parse(d); err == nil && u.Hostname() != "" {
			d = u.Hostname()
		}
	}
	destHost := d
	if h, _, err := net.SplitHostPort(d); err == nil && h != "" {
		destHost = h
	}
	destHost = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(destHost)), ".")
	// Local/IP test destinations accept arbitrary test SNIs.
	if _, err := netip.ParseAddr(destHost); err == nil || destHost == "localhost" {
		return true
	}
	sn := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(sni)), ".")
	if sn == "" {
		return false
	}
	if sn == destHost {
		return true
	}
	baseDest := strings.TrimPrefix(destHost, "www.")
	baseSNI := strings.TrimPrefix(sn, "www.")
	if baseDest == baseSNI {
		return true
	}
	return strings.HasSuffix(sn, "."+baseDest) || strings.HasSuffix(destHost, "."+baseSNI)
}
// realityHMAC returns the HMAC-SHA256 of label keyed by the server secret.
func realityHMAC(secret, label string) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(label))
	return mac.Sum(nil)
}

// InitIdentity loads or creates the per-server secret and derives the Reality
// keypair/short id from it (when not explicitly configured). The secret is
// persisted next to the database so endpoint UUIDs/ports stay stable across
// restarts while remaining uncomputable by an outsider who lacks the secret.
func (x *XRayConfig) InitIdentity(stateDir string) error {
	if x.Secret == "" {
		secret, err := loadOrCreateSecret(stateDir)
		if err != nil {
			return err
		}
		x.Secret = secret
	}

	// Derive or normalise the Reality keypair.
	if x.Reality.PrivateKey == "" {
		priv := realityHMAC(x.Secret, "reality-priv")
		if len(priv) > 32 {
			priv = priv[:32]
		}
		pub, err := deriveX25519Public(priv)
		if err != nil {
			return fmt.Errorf("deriving reality key: %w", err)
		}
		x.Reality.PrivateKey = hex.EncodeToString(priv)
		x.Reality.PublicKey = hex.EncodeToString(pub)
		clear(priv)
	} else if x.Reality.PublicKey == "" {
		priv, err := hex.DecodeString(x.Reality.PrivateKey)
		if err != nil {
			return fmt.Errorf("invalid reality private key: %w", err)
		}
		pub, err := deriveX25519Public(priv)
		clear(priv)
		if err != nil {
			return fmt.Errorf("deriving reality public key: %w", err)
		}
		x.Reality.PublicKey = hex.EncodeToString(pub)
	}

	if x.Reality.ShortID == "" {
		sid := realityHMAC(x.Secret, "reality-sid")
		if len(sid) > 8 {
			sid = sid[:8]
		}
		x.Reality.ShortID = hex.EncodeToString(sid)
		clear(sid)
	}
	// Normalise ShortIDs / ServerNames decoys (both microsoft+cloudflare).
	if len(x.Reality.ShortIDs) == 0 && x.Reality.ShortID != "" {
		x.Reality.ShortIDs = []string{x.Reality.ShortID}
	} else if len(x.Reality.ShortIDs) == 0 {
		x.Reality.ShortIDs = []string{x.Reality.ShortID}
	}
	// Keep ShortID as first entry for compat.
	if len(x.Reality.ShortIDs) > 0 && x.Reality.ShortID == "" {
		x.Reality.ShortID = x.Reality.ShortIDs[0]
	}
	if x.Reality.Dest == "" {
		x.Reality.Dest = "www.cloudflare.com:443"
	}
	if len(x.Reality.ServerNames) == 0 {
		x.Reality.ServerNames = DefaultServerNamesForDest(x.Reality.Dest)
	}
	if x.Reality.SpiderX == "" {
		x.Reality.SpiderX = "/"
	}
	if x.Reality.MaxTimeDiff <= 0 {
		x.Reality.MaxTimeDiff = 2 * time.Minute
	}

	return nil
}

// deriveX25519Public returns the X25519 public key bytes for a 32-byte scalar.
func deriveX25519Public(scalar []byte) ([]byte, error) {
	if len(scalar) != 32 {
		return nil, fmt.Errorf("x25519 scalar must be 32 bytes, got %d", len(scalar))
	}
	priv, err := ecdh.X25519().NewPrivateKey(scalar)
	if err != nil {
		return nil, err
	}
	return priv.PublicKey().Bytes(), nil
}

// loadOrCreateSecret returns the persisted secret for stateDir, creating one
// if absent. When stateDir is empty (e.g. postgres without a configured
// secret or a test with no sqlite path) it returns an ephemeral secret —
// acceptable only for ephemeral deployments/tests, as it changes on
// restart. Production postgres deployments must set xray.secret explicitly
// (enforced in validateServerConfig) so the identity is stable.
func loadOrCreateSecret(stateDir string) (string, error) {
	if stateDir == "" {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		return hex.EncodeToString(b), nil
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		// In restricted environments (e.g. CI runners without permission to
		// create /var/lib/stealthscale) fall back to an ephemeral secret
		// rather than failing the entire config load. The fallback is
		// logged and still produces a valid identity; callers that need a
		// stable identity should set xray.secret explicitly.
		log.Warn().Err(err).Str("path", stateDir).Msg("xray secret: cannot create state dir, using ephemeral secret")
		b := make([]byte, 32)
		if _, err2 := rand.Read(b); err2 != nil {
			return "", err2
		}
		return hex.EncodeToString(b), nil
	}
	p := filepath.Join(stateDir, ".xray_secret")
	if data, err := os.ReadFile(p); err == nil {
		trimmed := strings.TrimSpace(string(data))
		if len(trimmed) == 64 {
			if _, err := hex.DecodeString(trimmed); err == nil {
				return trimmed, nil
			}
			log.Warn().Str("path", p).Msg("xray secret is not valid hex (expected 64 hex chars from openssl rand -hex 32), regenerating")
		} else if len(trimmed) >= 16 {
			// Legacy weak secret (16+ chars but not 64 hex) — reject to avoid
			// reduced NodeUUID/NodePort entropy. Regenerate a strong one.
			log.Warn().Str("path", p).Int("len", len(trimmed)).Msg("xray secret is weak (not 64 hex chars), regenerating with strong 32-byte hex")
		}
		// If file exists but invalid, fall through to regenerate
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	secret := hex.EncodeToString(b)
	if err := os.WriteFile(p, []byte(secret), 0o600); err != nil {
		return "", err
	}
	return secret, nil
}

type DNSConfig struct {
	MagicDNS         bool   `mapstructure:"magic_dns"`
	BaseDomain       string `mapstructure:"base_domain"`
	OverrideLocalDNS bool   `mapstructure:"override_local_dns"`
	Nameservers      Nameservers
	SearchDomains    []string            `mapstructure:"search_domains"`
	ExtraRecords     []tailcfg.DNSRecord `mapstructure:"extra_records"`
	ExtraRecordsPath string              `mapstructure:"extra_records_path"`
}

type Nameservers struct {
	Global []string
	Split  map[string][]string
}

type SqliteConfig struct {
	Path              string
	WriteAheadLog     bool
	WALAutoCheckPoint int
}

type PostgresConfig struct {
	Host                string
	Port                int
	Name                string
	User                string
	Pass                string `json:"-"` // never serialise the database password
	Ssl                 string
	MaxOpenConnections  int
	MaxIdleConnections  int
	ConnMaxIdleTimeSecs int
}

type GormConfig struct {
	Debug                 bool
	SlowThreshold         time.Duration
	SkipErrRecordNotFound bool
	ParameterizedQueries  bool
	PrepareStmt           bool
}

type DatabaseConfig struct {
	// Type sets the database type, either "sqlite3" or "postgres"
	Type  string
	Debug bool

	// Type sets the gorm configuration
	Gorm GormConfig

	Sqlite   SqliteConfig
	Postgres PostgresConfig
}

type TLSConfig struct {
	CertPath string
	KeyPath  string

	LetsEncrypt LetsEncryptConfig
}

type LetsEncryptConfig struct {
	Listen          string
	Hostname        string
	CacheDir        string
	ChallengeType   string
	AllowCTExposure bool
}

type PKCEConfig struct {
	Enabled bool
	Method  string
}

type OIDCConfig struct {
	OnlyStartIfOIDCIsAvailable bool
	Issuer                     string
	ClientID                   string
	ClientSecret               string `json:"-"` // never serialise the OIDC client secret
	Scope                      []string
	ExtraParams                map[string]string
	AllowedDomains             []string
	AllowedUsers               []string
	AllowedGroups              []string
	EmailVerifiedRequired      bool
	UseExpiryFromToken         bool
	PKCE                       PKCEConfig
	AllowExternalInStealth     bool
	ProxyURL                   string
}

type DERPConfig struct {
	ServerEnabled                      bool
	AutomaticallyAddEmbeddedDerpRegion bool
	ServerRegionID                     int
	ServerRegionCode                   string
	ServerRegionName                   string
	ServerPrivateKeyPath               string
	ServerVerifyClients                bool
	STUNAddr                           string
	URLs                               []url.URL
	Paths                              []string
	DERPMap                            *tailcfg.DERPMap
	AutoUpdate                         bool
	UpdateFrequency                    time.Duration
	IPv4                               string
	IPv6                               string
}

type LogTailConfig struct {
	Enabled bool
}

type TaildropConfig struct {
	Enabled bool
}

// AutoUpdateConfig controls the tailnet-wide default for client
// auto-update. When Enabled is true, stealthscale emits the
// [tailcfg.NodeAttrDefaultAutoUpdate] cap with value [true] on every
// node's CapMap; clients fall back to that default unless they have
// opted in or out locally.
type AutoUpdateConfig struct {
	Enabled bool
}

type CLIConfig struct {
	Address  string
	APIKey   string `json:"-"` // never serialise the stealthscale admin API key
	Timeout  time.Duration
	Insecure bool
}

type PolicyConfig struct {
	Path string
	Mode PolicyMode
}

func (p *PolicyConfig) IsEmpty() bool {
	return p.Mode == PolicyModeFile && p.Path == ""
}

type LogConfig struct {
	Format          string
	Level           zerolog.Level
	RedactClientIPs bool
}

// Tuning contains advanced performance tuning parameters for StealthScale.
// These settings control internal batching, timeouts, and resource allocation.
// The defaults are carefully chosen for typical deployments and should rarely
// need adjustment. Changes to these values can significantly impact performance
// and resource usage.
type Tuning struct {
	// NotifierSendTimeout is the maximum time to wait when sending notifications
	// to connected clients about network changes.
	NotifierSendTimeout time.Duration

	// BatchChangeDelay controls how long to wait before sending batched updates
	// to clients when multiple changes occur in rapid succession.
	BatchChangeDelay time.Duration

	// NodeMapSessionBufferedChanSize sets the buffer size for the channel that
	// queues map updates to be sent to connected clients.
	NodeMapSessionBufferedChanSize int

	// BatcherWorkers controls the number of parallel workers processing map
	// updates for connected clients.
	BatcherWorkers int

	// RegisterCacheExpiration is how long registration cache entries remain
	// valid before being eligible for eviction.
	RegisterCacheExpiration time.Duration

	// RegisterCacheMaxEntries bounds the number of pending registration
	// entries the auth cache will hold. Older entries are evicted (LRU)
	// when the cap is reached, preventing unauthenticated cache-fill DoS.
	// A value of 0 falls back to defaultRegisterCacheMaxEntries (1024).
	RegisterCacheMaxEntries int

	// NodeStoreBatchSize controls how many write operations are accumulated
	// before rebuilding the in-memory node snapshot.
	//
	// The NodeStore batches write operations (add/update/delete nodes) before
	// rebuilding its in-memory data structures. Rebuilding involves recalculating
	// peer relationships between all nodes based on the current ACL policy, which
	// is computationally expensive and scales with the square of the number of nodes.
	//
	// By batching writes, StealthScale can process N operations but only rebuild once,
	// rather than rebuilding N times. This significantly reduces CPU usage during
	// bulk operations like initial sync or policy updates.
	//
	// Trade-off: Higher values reduce CPU usage from rebuilds but increase latency
	// for individual operations waiting for their batch to complete.
	NodeStoreBatchSize int

	// NodeStoreBatchTimeout is the maximum time to wait before processing a
	// partial batch of node operations.
	//
	// When [Tuning.NodeStoreBatchSize] operations haven't accumulated, this timeout ensures
	// writes don't wait indefinitely. The batch processes when either the size
	// threshold is reached OR this timeout expires, whichever comes first.
	//
	// Trade-off: Lower values provide faster response for individual operations
	// but trigger more frequent (expensive) peer map rebuilds. Higher values
	// optimize for bulk throughput at the cost of individual operation latency.
	NodeStoreBatchTimeout time.Duration
}

func validatePKCEMethod(method string) error {
	if method != PKCEMethodPlain && method != PKCEMethodS256 {
		return errInvalidPKCEMethod
	}

	return nil
}

// validateOIDCConfig validates the OIDC settings, called when oidc.issuer is
// set. It fails fast on a setup that cannot work: an invalid PKCE method, a
// malformed issuer URL (which would otherwise surface as an opaque discovery
// error or, worse, resolve to an unintended provider), or a missing client
// id/secret.
func validateOIDCConfig() error {
	err := validatePKCEMethod(viper.GetString("oidc.pkce.method"))
	if err != nil {
		return err
	}

	issuer := viper.GetString("oidc.issuer")

	u, err := url.Parse(issuer)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("%w: got %q", errOIDCIssuerInvalid, issuer)
	}

	if viper.GetString("oidc.client_id") == "" {
		return errOIDCClientIDRequired
	}

	if viper.GetString("oidc.client_secret") == "" && viper.GetString("oidc.client_secret_path") == "" {
		return errOIDCClientSecretRequired
	}

	return nil
}

// Domain returns the hostname/domain part of the [Config.ServerURL].
// If the [Config.ServerURL] is not a valid URL, it returns the [Config.BaseDomain].
func (c *Config) Domain() string {
	u, err := url.Parse(c.ServerURL)
	if err != nil {
		return c.BaseDomain
	}

	return u.Hostname()
}

// LoadConfig prepares and loads the StealthScale configuration into Viper.
// This means it sets the default values, reads the configuration file and
// environment variables, and handles deprecated configuration options.
// It has to be called before [LoadServerConfig] and [LoadCLIConfig].
// The configuration is not validated and the caller should check for errors
// using a validation function.
func LoadConfig(path string, isFile bool) error {
	if isFile {
		viper.SetConfigFile(path)
	} else {
		viper.SetConfigName("config")

		if path == "" {
			switch runtime.GOOS {
			case "windows":
				if pd := os.Getenv("ProgramData"); pd != "" {
					viper.AddConfigPath(filepath.Join(pd, "stealthscale"))
				} else {
					viper.AddConfigPath(`C:\ProgramData\stealthscale`)
				}
				if ad := os.Getenv("APPDATA"); ad != "" {
					viper.AddConfigPath(filepath.Join(ad, "stealthscale"))
				}
				viper.AddConfigPath(".")
			case "darwin":
				viper.AddConfigPath("/usr/local/etc/stealthscale/")
				viper.AddConfigPath("/Library/Application Support/stealthscale/")
				if home := os.Getenv("HOME"); home != "" {
					viper.AddConfigPath(filepath.Join(home, "Library", "Application Support", "stealthscale"))
					viper.AddConfigPath(filepath.Join(home, ".stealthscale"))
				} else if hd, err := os.UserHomeDir(); err == nil && hd != "" {
					viper.AddConfigPath(filepath.Join(hd, "Library", "Application Support", "stealthscale"))
					viper.AddConfigPath(filepath.Join(hd, ".stealthscale"))
				}
				viper.AddConfigPath(".")
			default:
				viper.AddConfigPath("/etc/stealthscale/")
				if home := os.Getenv("HOME"); home != "" {
					viper.AddConfigPath(filepath.Join(home, ".stealthscale"))
				} else if hd, err := os.UserHomeDir(); err == nil && hd != "" {
					viper.AddConfigPath(filepath.Join(hd, ".stealthscale"))
				}
				viper.AddConfigPath(".")
			}
		} else {
			// For testing
			viper.AddConfigPath(path)
		}
	}

	envPrefix := "stealthscale"
	viper.SetEnvPrefix(envPrefix)
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	viper.AutomaticEnv()

	viper.SetDefault("policy.mode", "file")

	switch runtime.GOOS {
	case "windows":
		pd := os.Getenv("ProgramData")
		if pd == "" {
			pd = `C:\ProgramData`
		}
		viper.SetDefault("tls_letsencrypt_cache_dir", filepath.Join(pd, "stealthscale", "cache"))
	case "darwin":
		if home := os.Getenv("HOME"); home != "" {
			viper.SetDefault("tls_letsencrypt_cache_dir", filepath.Join(home, "Library", "Caches", "stealthscale"))
		} else {
			viper.SetDefault("tls_letsencrypt_cache_dir", "/Library/Caches/stealthscale")
		}
	default:
		viper.SetDefault("tls_letsencrypt_cache_dir", "/var/www/.cache")
	}
	viper.SetDefault("tls_letsencrypt_challenge_type", HTTP01ChallengeType)
	viper.SetDefault("tls_letsencrypt_allow_ct_exposure", false)

	viper.SetDefault("listen_addr", "127.0.0.1:8080")
	viper.SetDefault("metrics_listen_addr", "127.0.0.1:9090")
	viper.SetDefault("disable_check_updates", true)

	viper.SetDefault("log.level", "info")
	viper.SetDefault("log.format", TextLogFormat)
	viper.SetDefault("log.redact_client_ips", true)

	viper.SetDefault("dns.magic_dns", true)
	viper.SetDefault("dns.base_domain", "")
	viper.SetDefault("dns.override_local_dns", true)
	viper.SetDefault("dns.nameservers.global", []string{})
	viper.SetDefault("dns.nameservers.split", map[string]string{})
	viper.SetDefault("dns.search_domains", []string{})

	viper.SetDefault("derp.server.enabled", false)
	viper.SetDefault("derp.server.verify_clients", true)
	viper.SetDefault("derp.server.stun.enabled", true)
	viper.SetDefault("derp.server.automatically_add_embedded_derp_region", true)
	viper.SetDefault("derp.update_frequency", "3h")

	switch runtime.GOOS {
	case "windows":
		viper.SetDefault("unix_socket", `\\.\pipe\stealthscale`)
	case "darwin":
		// Keep /var/run for system daemon; user installs may override to $TMPDIR.
		viper.SetDefault("unix_socket", "/var/run/stealthscale/stealthscale.sock")
	default:
		viper.SetDefault("unix_socket", "/var/run/stealthscale/stealthscale.sock")
	}
	viper.SetDefault("unix_socket_permission", "0o700")

	viper.SetDefault("cli.timeout", "5s")
	viper.SetDefault("cli.insecure", false)

	viper.SetDefault("database.postgres.ssl", false)
	viper.SetDefault("database.postgres.max_open_conns", 10)
	viper.SetDefault("database.postgres.max_idle_conns", 10)
	viper.SetDefault("database.postgres.conn_max_idle_time_secs", 3600)

	viper.SetDefault("database.sqlite.write_ahead_log", true)
	viper.SetDefault("database.sqlite.wal_autocheckpoint", 1000) // SQLite default

	viper.SetDefault("oidc.scope", []string{oidc.ScopeOpenID, "profile", "email"})
	viper.SetDefault("oidc.only_start_if_oidc_is_available", true)
	viper.SetDefault("oidc.use_expiry_from_token", false)
	viper.SetDefault("oidc.pkce.enabled", false)
	viper.SetDefault("oidc.pkce.method", "S256")
	viper.SetDefault("oidc.email_verified_required", true)
	viper.SetDefault("oidc.allow_external_in_stealth", false)
	viper.SetDefault("oidc.proxy_url", "")

	viper.SetDefault("logtail.enabled", false)
	viper.SetDefault("taildrop.enabled", true)
	viper.SetDefault("auto_update.enabled", false)

	viper.SetDefault("node.expiry", "0")
	viper.SetDefault("node.ephemeral.inactivity_timeout", "120s")
	viper.SetDefault("preauth_keys.revoked_retention", "168h")
	viper.SetDefault("node.routes.ha.probe_interval", "10s")
	viper.SetDefault("node.routes.ha.probe_timeout", "5s")

	viper.SetDefault("xray.enabled", true)
	viper.SetDefault("xray.listen_addr", "0.0.0.0")
	viper.SetDefault("xray.listen_port", 443)
	viper.SetDefault("xray.max_listen_port", 443)
	viper.SetDefault("xray.security", "reality_xtls")
	viper.SetDefault("xray.timeout", "30s")
	viper.SetDefault("xray.utls_fingerprint", "chrome")
	viper.SetDefault("xray.reality.dest", "www.cloudflare.com:443")
	viper.SetDefault("xray.reality.server_names", []string{
		"www.cloudflare.com",
		"cloudflare.com",
	})
	viper.SetDefault("xray.reality.spider_x", "/")
	viper.SetDefault("xray.reality.max_time_diff", "2m")
	viper.SetDefault("xray.reality.decoy_proxy", "")
	viper.SetDefault("xray.reality.require_decoy_proxy", false)
	viper.SetDefault("xray.stealth.enforce", true)
	viper.SetDefault("xray.stealth.enforce_control", true)
	viper.SetDefault("xray.stealth.probe_interval", "30s")
	viper.SetDefault("xray.stealth.probe_timeout", "5s")
	viper.SetDefault("xray.strict_uuid", false)
	viper.SetDefault("xray.exit_node.enabled", false)
	viper.SetDefault("xray.exit_node.allow_private", false)
	viper.SetDefault("xray.exit_node.allow_dns", true)
	viper.SetDefault("xray.exit_node.dns_upstream", "https://cloudflare-dns.com/dns-query")
	viper.SetDefault("xray.exit_node.dial_timeout", "10s")

	viper.SetDefault("tuning.notifier_send_timeout", "800ms")
	viper.SetDefault("tuning.batch_change_delay", "800ms")
	viper.SetDefault("tuning.node_mapsession_buffered_chan_size", 30)
	viper.SetDefault("tuning.node_store_batch_size", defaultNodeStoreBatchSize)
	viper.SetDefault("tuning.node_store_batch_timeout", "500ms")

	viper.SetDefault("prefixes.allocation", string(IPAllocationStrategySequential))

	// Per-GOOS defaults for stateful paths (database, private keys) — required
	// for gap-multios and to avoid writing to C:\var\lib on Windows.
	switch runtime.GOOS {
	case "windows":
		pd := os.Getenv("ProgramData")
		if pd == "" {
			pd = `C:\ProgramData`
		}
		viper.SetDefault("database.sqlite.path", filepath.Join(pd, "stealthscale", "db.sqlite"))
		viper.SetDefault("noise.private_key_path", filepath.Join(pd, "stealthscale", "noise_private.key"))
		viper.SetDefault("derp.server.private_key_path", filepath.Join(pd, "stealthscale", "derp_server_private.key"))
	case "darwin":
		viper.SetDefault("database.sqlite.path", "/var/lib/stealthscale/db.sqlite")
		// Alternative per step docs: /Library/Application Support/stealthscale/db.sqlite also supported via config path
		viper.SetDefault("noise.private_key_path", "/var/lib/stealthscale/noise_private.key")
		viper.SetDefault("derp.server.private_key_path", "/var/lib/stealthscale/derp_server_private.key")
	default:
		viper.SetDefault("database.sqlite.path", "/var/lib/stealthscale/db.sqlite")
		viper.SetDefault("noise.private_key_path", "/var/lib/stealthscale/noise_private.key")
		viper.SetDefault("derp.server.private_key_path", "/var/lib/stealthscale/derp_server_private.key")
	}

	err := viper.ReadInConfig()
	if err != nil {
		if _, ok := errors.AsType[viper.ConfigFileNotFoundError](err); ok {
			log.Warn().Msg("no config file found, using defaults")
			return nil
		}

		return fmt.Errorf("fatal error reading config file: %w", err)
	}

	return nil
}

// resolveEphemeralInactivityTimeout resolves the ephemeral inactivity timeout
// from config, supporting both the new key (node.ephemeral.inactivity_timeout)
// and the old key (ephemeral_node_inactivity_timeout) for backwards compatibility.
//
// We cannot use viper.RegisterAlias here because aliases silently ignore
// config values set under the alias name. If a user writes the new key in
// their config file, RegisterAlias redirects reads to the old key (which
// has no config value), returning only the default and discarding the
// user's setting.
func resolveEphemeralInactivityTimeout() time.Duration {
	// New key takes precedence if explicitly set in config.
	if viper.IsSet("node.ephemeral.inactivity_timeout") &&
		viper.GetString("node.ephemeral.inactivity_timeout") != "" {
		return viper.GetDuration("node.ephemeral.inactivity_timeout")
	}

	// Fall back to old key for backwards compatibility.
	if viper.IsSet("ephemeral_node_inactivity_timeout") {
		return viper.GetDuration("ephemeral_node_inactivity_timeout")
	}

	// Default
	return viper.GetDuration("node.ephemeral.inactivity_timeout")
}

// resolveNodeExpiry parses the node.expiry config value.
// Returns 0 if set to "0" (no default expiry) or on parse failure.
func resolveNodeExpiry() time.Duration {
	value := viper.GetString("node.expiry")
	if value == "" || value == "0" {
		return 0
	}

	expiry, err := model.ParseDuration(value)
	if err != nil {
		log.Warn().
			Str("value", value).
			Msg("failed to parse node.expiry, defaulting to no expiry")

		return 0
	}

	return time.Duration(expiry)
}

func validateServerConfig() error {
	depr := deprecator{
		warns:  make(set.Set[string]),
		fatals: make(set.Set[string]),
	}

	// Register aliases for backward compatibility
	// Has to be called _after_ viper.ReadInConfig()
	// https://github.com/spf13/viper/issues/560

	// Alias the old ACL Policy path with the new configuration option.
	depr.fatalIfNewKeyIsNotUsed("policy.path", "acl_policy_path")

	// Move dns_config -> dns
	depr.fatalIfNewKeyIsNotUsed("dns.magic_dns", "dns_config.magic_dns")
	depr.fatalIfNewKeyIsNotUsed("dns.base_domain", "dns_config.base_domain")
	depr.fatalIfNewKeyIsNotUsed("dns.override_local_dns", "dns_config.override_local_dns")
	depr.fatalIfNewKeyIsNotUsed("dns.nameservers.global", "dns_config.nameservers")
	depr.fatalIfNewKeyIsNotUsed("dns.nameservers.split", "dns_config.restricted_nameservers")
	depr.fatalIfNewKeyIsNotUsed("dns.search_domains", "dns_config.domains")
	depr.fatalIfNewKeyIsNotUsed("dns.extra_records", "dns_config.extra_records")
	depr.fatal("dns.use_username_in_magic_dns")
	depr.fatal("dns_config.use_username_in_magic_dns")

	// Removed since version v0.26.0
	depr.fatal("oidc.strip_email_domain")
	depr.fatal("oidc.map_legacy_users")

	// Removed since v0.29.0: `randomize_client_port` moved to the ACL
	// policy as a top-level `randomizeClientPort` field, matching the
	// Tailscale-hosted control plane schema. Per-node `nodeAttrs`
	// entries granting `https://tailscale.com/cap/randomize-client-port`
	// also work.
	depr.fatalWithHint("randomize_client_port",
		`Set "randomizeClientPort": true at the top level of your policy file `+
			`(see policy.path / policy.mode), or grant the cap per-node via a `+
			`"nodeAttrs" entry. See CHANGELOG.md (BREAKING / Configuration).`)

	// Deprecated: ephemeral_node_inactivity_timeout -> node.ephemeral.inactivity_timeout
	depr.warnNoAlias("node.ephemeral.inactivity_timeout", "ephemeral_node_inactivity_timeout")

	// Removed: oidc.expiry -> node.expiry
	depr.fatalIfSet("oidc.expiry", "node.expiry")

	// OIDC is activated by setting oidc.issuer (see app.go), not by a
	// dedicated oidc.enabled key. Gate validation on the real activation
	// condition so a misconfiguration fails at startup.
	if viper.GetString("oidc.issuer") != "" {
		err := validateOIDCConfig()
		if err != nil {
			return err
		}
	}

	depr.Log()

	if viper.IsSet("dns.extra_records") && viper.IsSet("dns.extra_records_path") {
		log.Fatal().Msg("fatal config error: dns.extra_records and dns.extra_records_path are mutually exclusive. Please remove one of them from your config file")
	}

	// Collect any validation errors and return them all at once
	var errorText string
	if (viper.GetString("tls_letsencrypt_hostname") != "") &&
		((viper.GetString("tls_cert_path") != "") || (viper.GetString("tls_key_path") != "")) {
		errorText += "Fatal config error: set either tls_letsencrypt_hostname or tls_cert_path/tls_key_path, not both\n"
	}

	if viper.GetString("noise.private_key_path") == "" {
		errorText += "Fatal config error: stealthscale now requires a new `noise.private_key_path` field in the config file for the Tailscale v2 protocol\n"
	}

	if viper.GetBool("xray.enabled") {
		port := viper.GetInt("xray.listen_port")
		maxPort := viper.GetInt("xray.max_listen_port")
		if port <= 0 || maxPort > 65535 || port > maxPort {
			errorText += "Fatal config error: xray.listen_port must be a valid port and xray.max_listen_port must be greater than or equal to it and at most 65535\n"
		}
		security := viper.GetString("xray.security")
		if security != "none" && security != "tls" && security != "xtls" && security != "reality_xtls" && security != "reality" {
			errorText += "Fatal config error: the only supported values for xray.security are none, tls, xtls, reality_xtls (default) and reality\n"
		}
		// Normalize alias
		if security == "reality" {
			security = "reality_xtls"
		}
		if (security == "tls" || security == "xtls") &&
			(viper.GetString("xray.cert_file") == "" || viper.GetString("xray.key_file") == "") {
			errorText += "Fatal config error: xray.cert_file and xray.key_file are required when xray.security is tls or xtls\n"
		}
		// reality_xtls does NOT require cert_file/key_file — it uses Reality dest dial
		if security == "reality_xtls" {
			if viper.GetString("xray.cert_file") != "" || viper.GetString("xray.key_file") != "" {
				errorText += "Fatal config error: xray.security=reality_xtls but cert_file/key_file are set — refusing silent downgrade to plain TLS; set security: tls explicitly to use certs or unset cert_file/key_file\n"
			}
			dest := viper.GetString("xray.reality.dest")
			for _, sn := range viper.GetStringSlice("xray.reality.server_names") {
				if !serverNameMatchesDest(dest, sn) {
					errorText += fmt.Sprintf(
						"Fatal config error: xray.reality.server_names entry %q does not match xray.reality.dest %q — mismatched SNIs expose the server to active probing\n",
						sn,
						dest,
					)
				}
			}
		} else if viper.GetBool("xray.stealth.enforce") {
			errorText += fmt.Sprintf(
				"Fatal config error: xray.stealth.enforce=true requires xray.security=reality_xtls (got %q) — refusing non-Reality transport\n",
				security,
			)
		}
		if viper.IsSet("xray.reality.max_time_diff") && viper.GetDuration("xray.reality.max_time_diff") < 0 {
			errorText += "Fatal config error: xray.reality.max_time_diff must not be negative\n"
		}
		if viper.GetString("xray.secret") != "" && viper.GetString("xray.secret_path") != "" {
			errorText += "Fatal config error: xray.secret and xray.secret_path are mutually exclusive\n"
		}
		if viper.GetString("xray.reality.private_key") != "" && viper.GetString("xray.reality.private_key_path") != "" {
			errorText += "Fatal config error: xray.reality.private_key and xray.reality.private_key_path are mutually exclusive\n"
		}
		if viper.GetBool("xray.reality.require_decoy_proxy") && strings.TrimSpace(viper.GetString("xray.reality.decoy_proxy")) == "" {
			errorText += "Fatal config error: xray.reality.require_decoy_proxy=true requires xray.reality.decoy_proxy to be set\n"
		}
		if viper.GetBool("xray.stealth.enforce") {
			for _, sid := range viper.GetStringSlice("xray.reality.short_ids") {
				if isZeroOrEmptyShortID(sid) {
					errorText += "Fatal config error: xray.reality.short_ids must not contain empty or all-zero entries when xray.stealth.enforce=true\n"
				}
			}
			if viper.IsSet("xray.reality.short_id") && isZeroOrEmptyShortID(viper.GetString("xray.reality.short_id")) {
				errorText += "Fatal config error: xray.reality.short_id must not be empty or all-zero when xray.stealth.enforce=true\n"
			}
		}
		if viper.GetBool("xray.stealth.enforce_control") {
			if viper.GetString("tls_letsencrypt_hostname") != "" && !viper.GetBool("tls_letsencrypt_allow_ct_exposure") {
				errorText += "Fatal config error: tls_letsencrypt_hostname publishes your domain in public Certificate Transparency logs; unset it and serve behind Reality :443, or explicitly set tls_letsencrypt_allow_ct_exposure=true\n"
			}
			if viper.GetString("oidc.issuer") != "" && !viper.GetBool("oidc.allow_external_in_stealth") {
				errorText += "Fatal config error: oidc.issuer connects directly to an external IdP and redirects browsers outside Reality; unset it (use local/preauth/WebUI auth) or explicitly set oidc.allow_external_in_stealth=true (and consider oidc.proxy_url)\n"
			}
		}
		// For postgres there is no local state dir to persist .xray_secret, so
		// xray.secret (or xray.secret_path) must be set explicitly or the identity
		// will change on every restart (breaking NodeUUID/NodePort/Reality keys).
		if viper.GetString("database.type") == "postgres" &&
			viper.GetString("xray.secret") == "" &&
			viper.GetString("xray.secret_path") == "" {
			errorText += "Fatal config error: xray.secret is required when database.type is postgres (or set xray.secret_path; no local .xray_secret file); generate with 'openssl rand -hex 32' and set xray.secret or xray.secret_path\n"
		}
	}

	if (viper.GetString("tls_letsencrypt_hostname") != "") &&
		(viper.GetString("tls_letsencrypt_challenge_type") == TLSALPN01ChallengeType) &&
		(!strings.HasSuffix(viper.GetString("listen_addr"), ":443")) {
		// this is only a warning because there could be something sitting in front of stealthscale that redirects the traffic (e.g. an iptables rule)
		log.Warn().
			Msg("Warning: when using tls_letsencrypt_hostname with TLS-ALPN-01 as challenge type, stealthscale must be reachable on port 443, i.e. listen_addr should probably end in :443")
	}

	if (viper.GetString("tls_letsencrypt_challenge_type") != HTTP01ChallengeType) &&
		(viper.GetString("tls_letsencrypt_challenge_type") != TLSALPN01ChallengeType) {
		errorText += "Fatal config error: the only supported values for tls_letsencrypt_challenge_type are HTTP-01 and TLS-ALPN-01\n"
	}

	if !strings.HasPrefix(viper.GetString("server_url"), "http://") &&
		!strings.HasPrefix(viper.GetString("server_url"), "https://") {
		errorText += "Fatal config error: server_url must start with https:// or http://\n"
	}

	// Minimum inactivity time out is keepalive timeout (60s) plus a few seconds
	// to avoid races
	minInactivityTimeout := 65 * time.Second

	ephemeralTimeout := resolveEphemeralInactivityTimeout()
	if ephemeralTimeout <= minInactivityTimeout {
		errorText += fmt.Sprintf(
			"Fatal config error: node.ephemeral.inactivity_timeout (%s) is set too low, must be more than %s",
			ephemeralTimeout,
			minInactivityTimeout,
		)
	}

	if viper.GetBool("dns.override_local_dns") {
		if global := viper.GetStringSlice("dns.nameservers.global"); len(global) == 0 {
			errorText += "Fatal config error: dns.nameservers.global must be set when dns.override_local_dns is true\n"
		}
	}

	// Validate HA health probing parameters
	if haInterval := viper.GetDuration(
		"node.routes.ha.probe_interval",
	); haInterval > 0 {
		if haInterval < 2*time.Second {
			errorText += fmt.Sprintf(
				"Fatal config error: node.routes.ha.probe_interval (%s) must be >= 2s\n",
				haInterval,
			)
		}

		haTimeout := viper.GetDuration("node.routes.ha.probe_timeout")
		if haTimeout < 1*time.Second {
			errorText += fmt.Sprintf(
				"Fatal config error: node.routes.ha.probe_timeout (%s) must be >= 1s\n",
				haTimeout,
			)
		}

		if haTimeout >= haInterval {
			errorText += fmt.Sprintf(
				"Fatal config error: node.routes.ha.probe_timeout (%s) must be less than node.routes.ha.probe_interval (%s)\n",
				haTimeout,
				haInterval,
			)
		}
	}

	// Validate tuning parameters
	if size := viper.GetInt("tuning.node_store_batch_size"); size <= 0 {
		errorText += fmt.Sprintf(
			"Fatal config error: tuning.node_store_batch_size must be positive, got %d\n",
			size,
		)
	}

	if timeout := viper.GetDuration("tuning.node_store_batch_timeout"); timeout <= 0 {
		errorText += fmt.Sprintf(
			"Fatal config error: tuning.node_store_batch_timeout must be positive, got %s\n",
			timeout,
		)
	}

	if errorText != "" {
		// nolint
		return errors.New(strings.TrimSuffix(errorText, "\n"))
	}

	return nil
}

func tlsConfig() TLSConfig {
	return TLSConfig{
		LetsEncrypt: LetsEncryptConfig{
			Hostname: viper.GetString("tls_letsencrypt_hostname"),
			Listen:   viper.GetString("tls_letsencrypt_listen"),
			CacheDir: util.AbsolutePathFromConfigPath(
				viper.GetString("tls_letsencrypt_cache_dir"),
			),
			ChallengeType:   viper.GetString("tls_letsencrypt_challenge_type"),
			AllowCTExposure: viper.GetBool("tls_letsencrypt_allow_ct_exposure"),
		},
		CertPath: util.AbsolutePathFromConfigPath(
			viper.GetString("tls_cert_path"),
		),
		KeyPath: util.AbsolutePathFromConfigPath(
			viper.GetString("tls_key_path"),
		),
	}
}

func derpConfig() DERPConfig {
	serverEnabled := viper.GetBool("derp.server.enabled")
	serverRegionID := viper.GetInt("derp.server.region_id")
	serverRegionCode := viper.GetString("derp.server.region_code")
	serverRegionName := viper.GetString("derp.server.region_name")
	serverVerifyClients := viper.GetBool("derp.server.verify_clients")
	stunAddr := viper.GetString("derp.server.stun_listen_addr")
	privateKeyPath := util.AbsolutePathFromConfigPath(
		viper.GetString("derp.server.private_key_path"),
	)
	ipv4 := viper.GetString("derp.server.ipv4")
	ipv6 := viper.GetString("derp.server.ipv6")
	automaticallyAddEmbeddedDerpRegion := viper.GetBool(
		"derp.server.automatically_add_embedded_derp_region",
	)

	if serverEnabled && stunAddr == "" {
		log.Fatal().
			Msg("derp.server.stun_listen_addr must be set if derp.server.enabled is true")
	}

	urlStrs := viper.GetStringSlice("derp.urls")

	urls := make([]url.URL, 0, len(urlStrs))
	for _, urlStr := range urlStrs {
		urlAddr, err := url.Parse(urlStr)
		if err != nil {
			log.Error().
				Caller().
				Str("url", urlStr).
				Err(err).
				Msg("Failed to parse url, ignoring...")

			continue
		}

		urls = append(urls, *urlAddr)
	}

	paths := viper.GetStringSlice("derp.paths")

	if serverEnabled && !automaticallyAddEmbeddedDerpRegion && len(paths) == 0 {
		log.Fatal().
			Msg("Disabling derp.server.automatically_add_embedded_derp_region requires to configure the derp server in derp.paths")
	}

	autoUpdate := viper.GetBool("derp.auto_update_enabled")
	updateFrequency := viper.GetDuration("derp.update_frequency")

	return DERPConfig{
		ServerEnabled:                      serverEnabled,
		ServerRegionID:                     serverRegionID,
		ServerRegionCode:                   serverRegionCode,
		ServerRegionName:                   serverRegionName,
		ServerVerifyClients:                serverVerifyClients,
		ServerPrivateKeyPath:               privateKeyPath,
		STUNAddr:                           stunAddr,
		URLs:                               urls,
		Paths:                              paths,
		AutoUpdate:                         autoUpdate,
		UpdateFrequency:                    updateFrequency,
		IPv4:                               ipv4,
		IPv6:                               ipv6,
		AutomaticallyAddEmbeddedDerpRegion: automaticallyAddEmbeddedDerpRegion,
	}
}

func logtailConfig() LogTailConfig {
	enabled := viper.GetBool("logtail.enabled")

	return LogTailConfig{
		Enabled: enabled,
	}
}

func policyConfig() PolicyConfig {
	policyPath := viper.GetString("policy.path")
	policyMode := viper.GetString("policy.mode")

	return PolicyConfig{
		Path: policyPath,
		Mode: PolicyMode(policyMode),
	}
}

func logConfig() LogConfig {
	logLevelStr := viper.GetString("log.level")

	logLevel, err := zerolog.ParseLevel(logLevelStr)
	if err != nil {
		logLevel = zerolog.DebugLevel
	}

	logFormatOpt := viper.GetString("log.format")

	var logFormat string

	switch logFormatOpt {
	case JSONLogFormat:
		logFormat = JSONLogFormat
	case TextLogFormat:
		logFormat = TextLogFormat
	case "":
		logFormat = TextLogFormat
	default:
		log.Error().
			Caller().
			Str("func", "GetLogConfig").
			Msgf("Could not parse log format: %s. Valid choices are 'json' or 'text'", logFormatOpt)
	}

	return LogConfig{
		Format:          logFormat,
		Level:           logLevel,
		RedactClientIPs: viper.GetBool("log.redact_client_ips"),
	}
}

func databaseConfig() DatabaseConfig {
	debug := viper.GetBool("database.debug")

	type_ := viper.GetString("database.type")

	skipErrRecordNotFound := viper.GetBool("database.gorm.skip_err_record_not_found")
	slowThreshold := time.Duration(viper.GetInt64("database.gorm.slow_threshold")) * time.Millisecond
	parameterizedQueries := viper.GetBool("database.gorm.parameterized_queries")
	prepareStmt := viper.GetBool("database.gorm.prepare_stmt")

	switch type_ {
	case DatabaseSqlite, DatabasePostgres:
		break
	case "sqlite":
		type_ = "sqlite3"
	default:
		log.Fatal().
			Msgf("invalid database type %q, must be sqlite, sqlite3 or postgres", type_)
	}

	return DatabaseConfig{
		Type:  type_,
		Debug: debug,
		Gorm: GormConfig{
			Debug:                 debug,
			SkipErrRecordNotFound: skipErrRecordNotFound,
			SlowThreshold:         slowThreshold,
			ParameterizedQueries:  parameterizedQueries,
			PrepareStmt:           prepareStmt,
		},
		Sqlite: SqliteConfig{
			Path: util.AbsolutePathFromConfigPath(
				viper.GetString("database.sqlite.path"),
			),
			WriteAheadLog:     viper.GetBool("database.sqlite.write_ahead_log"),
			WALAutoCheckPoint: viper.GetInt("database.sqlite.wal_autocheckpoint"),
		},
		Postgres: PostgresConfig{
			Host:               viper.GetString("database.postgres.host"),
			Port:               viper.GetInt("database.postgres.port"),
			Name:               viper.GetString("database.postgres.name"),
			User:               viper.GetString("database.postgres.user"),
			Pass:               viper.GetString("database.postgres.pass"),
			Ssl:                viper.GetString("database.postgres.ssl"),
			MaxOpenConnections: viper.GetInt("database.postgres.max_open_conns"),
			MaxIdleConnections: viper.GetInt("database.postgres.max_idle_conns"),
			ConnMaxIdleTimeSecs: viper.GetInt(
				"database.postgres.conn_max_idle_time_secs",
			),
		},
	}
}

func dns() (DNSConfig, error) {
	var dns DNSConfig

	// TODO: Use this instead of manually getting settings when
	// UnmarshalKey is compatible with Environment Variables.
	// err := viper.UnmarshalKey("dns", &dns)
	// if err != nil {
	// 	return DNSConfig{}, fmt.Errorf("unmarshalling dns config: %w", err)
	// }

	dns.MagicDNS = viper.GetBool("dns.magic_dns")
	dns.BaseDomain = viper.GetString("dns.base_domain")
	dns.OverrideLocalDNS = viper.GetBool("dns.override_local_dns")
	dns.Nameservers.Global = viper.GetStringSlice("dns.nameservers.global")
	dns.Nameservers.Split = viper.GetStringMapStringSlice("dns.nameservers.split")
	dns.SearchDomains = viper.GetStringSlice("dns.search_domains")
	dns.ExtraRecordsPath = viper.GetString("dns.extra_records_path")

	if viper.IsSet("dns.extra_records") {
		var extraRecords []tailcfg.DNSRecord

		err := viper.UnmarshalKey("dns.extra_records", &extraRecords)
		if err != nil {
			return DNSConfig{}, fmt.Errorf("unmarshalling dns extra records: %w", err)
		}

		dns.ExtraRecords = extraRecords
	}

	return dns, nil
}

// parseResolvers converts nameserver strings into DNS resolvers.
// If a nameserver is a valid IP, it will be used as a regular resolver.
// If a nameserver is a valid URL, it will be used as a DoH resolver.
// If a nameserver is neither a valid URL nor a valid IP, it will be ignored.
// When domain is non-empty, it is included in the warning for invalid entries.
func parseResolvers(nameservers []string, domain string) []*dnstype.Resolver {
	var resolvers []*dnstype.Resolver

	for _, nsStr := range nameservers {
		if _, err := netip.ParseAddr(nsStr); err == nil { //nolint:noinlineerr
			resolvers = append(resolvers, &dnstype.Resolver{
				Addr: nsStr,
			})

			continue
		}

		if _, err := url.Parse(nsStr); err == nil { //nolint:noinlineerr
			resolvers = append(resolvers, &dnstype.Resolver{
				Addr: nsStr,
			})

			continue
		}

		e := log.Warn().Str("nameserver", nsStr)
		if domain != "" {
			e = e.Str("domain", domain)
		}

		e.Msg("invalid nameserver, ignoring")
	}

	return resolvers
}

// globalResolvers returns the global DNS resolvers
// defined in the config file.
func (d *DNSConfig) globalResolvers() []*dnstype.Resolver {
	return parseResolvers(d.Nameservers.Global, "")
}

// splitResolvers returns a map of domain to DNS resolvers.
func (d *DNSConfig) splitResolvers() map[string][]*dnstype.Resolver {
	routes := make(map[string][]*dnstype.Resolver)

	for domain, nameservers := range d.Nameservers.Split {
		routes[domain] = parseResolvers(nameservers, domain)
	}

	return routes
}

func dnsToTailcfgDNS(dns DNSConfig) *tailcfg.DNSConfig {
	cfg := tailcfg.DNSConfig{}

	if dns.BaseDomain == "" && dns.MagicDNS {
		log.Fatal().Msg("dns.base_domain must be set when using MagicDNS (dns.magic_dns)")
	}

	cfg.Proxied = dns.MagicDNS

	cfg.ExtraRecords = dns.ExtraRecords
	if dns.OverrideLocalDNS {
		cfg.Resolvers = dns.globalResolvers()
	} else {
		cfg.FallbackResolvers = dns.globalResolvers()
	}

	routes := dns.splitResolvers()

	cfg.Routes = routes
	if dns.BaseDomain != "" {
		cfg.Domains = []string{dns.BaseDomain}
	}

	cfg.Domains = append(cfg.Domains, dns.SearchDomains...)

	return &cfg
}

// warnBanner prints a highly visible warning banner to the log output.
// It wraps the provided lines in an ASCII-art box with a "Warning!" header.
// This is intended for critical configuration issues that users must not ignore.
func warnBanner(lines []string) {
	var b strings.Builder

	b.WriteString("\n")
	b.WriteString("################################################################\n")
	b.WriteString("###      __          __              _             _         ###\n")
	b.WriteString("###      \\ \\        / /             (_)           | |        ###\n")
	b.WriteString("###       \\ \\  /\\  / /_ _ _ __ _ __  _ _ __   __ _| |        ###\n")
	b.WriteString("###        \\ \\/  \\/ / _` | '__| '_ \\| | '_ \\ / _` | |        ###\n")
	b.WriteString("###         \\  /\\  / (_| | |  | | | | | | | | (_| |_|        ###\n")
	b.WriteString("###          \\/  \\/ \\__,_|_|  |_| |_|_|_| |_|\\__, (_)        ###\n")
	b.WriteString("###                                           __/ |          ###\n")
	b.WriteString("###                                          |___/           ###\n")
	b.WriteString("################################################################\n")
	b.WriteString("###                                                          ###\n")

	for _, line := range lines {
		fmt.Fprintf(&b, "###  %-54s  ###\n", line)
	}

	b.WriteString("###                                                          ###\n")
	b.WriteString("################################################################")

	log.Warn().Msg(b.String())
}

func parsePrefixConfig(key string, standardRange netip.Prefix, family string) (*netip.Prefix, bool, error) {
	s := viper.GetString(key)

	if s == "" {
		return nil, false, nil
	}

	prefix, err := netip.ParsePrefix(s)
	if err != nil {
		return nil, false, fmt.Errorf("parsing %s prefix from config: %w", family, err)
	}

	builder := netipx.IPSetBuilder{}
	builder.AddPrefix(standardRange)

	ipSet, _ := builder.IPSet()

	return &prefix, !ipSet.ContainsPrefix(prefix), nil
}

// trustedProxies rejects 0.0.0.0/0 and ::/0 because they defeat the
// peer-trust gate and almost always indicate misconfiguration.
func trustedProxies() ([]netip.Prefix, error) {
	raw := viper.GetStringSlice("trusted_proxies")
	if len(raw) == 0 {
		return nil, nil
	}

	out := make([]netip.Prefix, 0, len(raw))
	for i, s := range raw {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("trusted_proxies[%d] %q: %w", i, s, err)
		}

		if p.Bits() == 0 {
			return nil, fmt.Errorf("trusted_proxies[%d] %q: %w", i, s, errTrustedProxyZeroRange)
		}

		out = append(out, p.Masked())
	}

	return out, nil
}

// LoadCLIConfig returns the needed configuration for the CLI client
// of StealthScale to connect to a StealthScale server.
func LoadCLIConfig() (*Config, error) {
	logConfig := logConfig()
	zerolog.SetGlobalLevel(logConfig.Level)

	return &Config{
		DisableUpdateCheck: viper.GetBool("disable_check_updates"),
		UnixSocket:         viper.GetString("unix_socket"),
		CLI: CLIConfig{
			Address:  viper.GetString("cli.address"),
			APIKey:   viper.GetString("cli.api_key"),
			Timeout:  viper.GetDuration("cli.timeout"),
			Insecure: viper.GetBool("cli.insecure"),
		},
		Log: logConfig,
	}, nil
}

// LoadServerConfig returns the full StealthScale configuration to
// host a StealthScale server. This is called as part of `stealthscale serve`.
func LoadServerConfig() (*Config, error) {
	if err := validateServerConfig(); err != nil { //nolint:noinlineerr
		return nil, err
	}

	logConfig := logConfig()
	zerolog.SetGlobalLevel(logConfig.Level)

	prefix4, v4NonStandard, err := parsePrefixConfig("prefixes.v4", tsaddr.CGNATRange(), "IPv4")
	if err != nil {
		return nil, err
	}

	prefix6, v6NonStandard, err := parsePrefixConfig("prefixes.v6", tsaddr.TailscaleULARange(), "IPv6")
	if err != nil {
		return nil, err
	}

	trusted, err := trustedProxies()
	if err != nil {
		return nil, err
	}

	if prefix4 == nil && prefix6 == nil {
		return nil, ErrNoPrefixConfigured
	}

	if v4NonStandard || v6NonStandard {
		warnBanner([]string{
			"You have overridden the default StealthScale IP prefixes",
			"with a range outside of the standard CGNAT and/or ULA",
			"ranges. This is NOT a supported configuration.",
			"",
			"Using subsets of the default ranges (100.64.0.0/10 for",
			"IPv4, fd7a:115c:a1e0::/48 for IPv6) is fine. Using",
			"ranges outside of these will cause undefined behaviour",
			"as the Tailscale client is NOT designed to operate on",
			"any other ranges.",
			"",
			"Please revert your prefixes to subsets of the standard",
			"ranges as described in the example configuration.",
			"",
			"Any issue raised using a range outside of the",
			"supported range will be labelled as wontfix",
			"and closed.",
		})
	}

	allocStr := viper.GetString("prefixes.allocation")

	var alloc IPAllocationStrategy

	switch allocStr {
	case string(IPAllocationStrategySequential):
		alloc = IPAllocationStrategySequential
	case string(IPAllocationStrategyRandom):
		alloc = IPAllocationStrategyRandom
	default:
		return nil, fmt.Errorf(
			"%w: %q, allowed options: %s, %s",
			ErrInvalidAllocationStrategy,
			allocStr,
			IPAllocationStrategySequential,
			IPAllocationStrategyRandom,
		)
	}

	dnsConfig, err := dns()
	if err != nil {
		return nil, err
	}

	derpConfig := derpConfig()
	logTailConfig := logtailConfig()

	oidcClientSecret := viper.GetString("oidc.client_secret")

	oidcClientSecretPath := viper.GetString("oidc.client_secret_path")
	if oidcClientSecretPath != "" && oidcClientSecret != "" {
		return nil, errOidcMutuallyExclusive
	}

	if oidcClientSecretPath != "" {
		secretBytes, err := os.ReadFile(os.ExpandEnv(oidcClientSecretPath))
		if err != nil {
			return nil, err
		}

		oidcClientSecret = strings.TrimSpace(string(secretBytes))
	}

	serverURL := viper.GetString("server_url")

	// BaseDomain cannot be the same as the server URL.
	// This is because Tailscale takes over the domain in BaseDomain,
	// causing the stealthscale server and DERP to be unreachable.
	// For Tailscale upstream, the following is true:
	// - DERP run on their own domains
	// - Control plane runs on login.tailscale.com/controlplane.tailscale.com
	// - MagicDNS (BaseDomain) for users is on a *.ts.net domain per tailnet (e.g. tail-scale.ts.net)
	if dnsConfig.BaseDomain != "" {
		err := isSafeServerURL(serverURL, dnsConfig.BaseDomain)
		if err != nil {
			return nil, err
		}
	}

	scfg := &Config{
		ServerURL:          serverURL,
		Addr:               viper.GetString("listen_addr"),
		MetricsAddr:        viper.GetString("metrics_listen_addr"),
		TrustedProxies:     trusted,
		DisableUpdateCheck: viper.GetBool("disable_check_updates"),

		PrefixV4:     prefix4,
		PrefixV6:     prefix6,
		IPAllocation: alloc,

		NoisePrivateKeyPath: util.AbsolutePathFromConfigPath(
			viper.GetString("noise.private_key_path"),
		),
		BaseDomain: dnsConfig.BaseDomain,

		DERP: derpConfig,

		Node: NodeConfig{
			Expiry: resolveNodeExpiry(),
			Ephemeral: EphemeralConfig{
				InactivityTimeout: resolveEphemeralInactivityTimeout(),
			},
			Routes: RouteConfig{
				HA: HARouteConfig{
					ProbeInterval: viper.GetDuration("node.routes.ha.probe_interval"),
					ProbeTimeout:  viper.GetDuration("node.routes.ha.probe_timeout"),
				},
			},
		},

		PreAuthKeys: PreAuthKeysConfig{
			RevokedRetention: viper.GetDuration("preauth_keys.revoked_retention"),
		},

		Database: databaseConfig(),

		TLS: tlsConfig(),

		DNSConfig:        dnsConfig,
		TailcfgDNSConfig: dnsToTailcfgDNS(dnsConfig),

		ACMEEmail: viper.GetString("acme_email"),
		ACMEURL:   viper.GetString("acme_url"),

		UnixSocket:           viper.GetString("unix_socket"),
		UnixSocketPermission: util.GetFileMode("unix_socket_permission"),

		OIDC: OIDCConfig{
			OnlyStartIfOIDCIsAvailable: viper.GetBool(
				"oidc.only_start_if_oidc_is_available",
			),
			Issuer:                viper.GetString("oidc.issuer"),
			ClientID:              viper.GetString("oidc.client_id"),
			ClientSecret:          oidcClientSecret,
			Scope:                 viper.GetStringSlice("oidc.scope"),
			ExtraParams:           viper.GetStringMapString("oidc.extra_params"),
			AllowedDomains:        viper.GetStringSlice("oidc.allowed_domains"),
			AllowedUsers:          viper.GetStringSlice("oidc.allowed_users"),
			AllowedGroups:         viper.GetStringSlice("oidc.allowed_groups"),
			EmailVerifiedRequired:  viper.GetBool("oidc.email_verified_required"),
			UseExpiryFromToken:     viper.GetBool("oidc.use_expiry_from_token"),
			AllowExternalInStealth: viper.GetBool("oidc.allow_external_in_stealth"),
			ProxyURL:               viper.GetString("oidc.proxy_url"),
			PKCE: PKCEConfig{
				Enabled: viper.GetBool("oidc.pkce.enabled"),
				Method:  viper.GetString("oidc.pkce.method"),
			},
		},

		LogTail: logTailConfig,
		Taildrop: TaildropConfig{
			Enabled: viper.GetBool("taildrop.enabled"),
		},
		AutoUpdate: AutoUpdateConfig{
			Enabled: viper.GetBool("auto_update.enabled"),
		},

		Policy: policyConfig(),

		XRay: XRayConfig{
			Enabled:        viper.GetBool("xray.enabled"),
			ListenAddr:     viper.GetString("xray.listen_addr"),
			BaseListenPort: viper.GetInt("xray.listen_port"),
			MaxListenPort:  viper.GetInt("xray.max_listen_port"),
			Security: func() string {
				s := viper.GetString("xray.security")
				if s == "reality" {
					return "reality_xtls"
				}
				return s
			}(),
			CertFile:        viper.GetString("xray.cert_file"),
			KeyFile:         viper.GetString("xray.key_file"),
			Timeout:         viper.GetDuration("xray.timeout"),
			UTLSFingerprint: viper.GetString("xray.utls_fingerprint"),
			Reality: RealityConfig{
				Dest:              viper.GetString("xray.reality.dest"),
				ServerNames:       viper.GetStringSlice("xray.reality.server_names"),
				PrivateKey:        viper.GetString("xray.reality.private_key"),
				PrivateKeyPath:    viper.GetString("xray.reality.private_key_path"),
				PublicKey:         viper.GetString("xray.reality.public_key"),
				ShortID:           viper.GetString("xray.reality.short_id"),
				ShortIDs:          viper.GetStringSlice("xray.reality.short_ids"),
				SpiderX:           viper.GetString("xray.reality.spider_x"),
				MaxTimeDiff:       viper.GetDuration("xray.reality.max_time_diff"),
				DecoyProxy:        viper.GetString("xray.reality.decoy_proxy"),
				RequireDecoyProxy: viper.GetBool("xray.reality.require_decoy_proxy"),
			},
			Stealth: StealthConfig{
				Enforce:        viper.GetBool("xray.stealth.enforce"),
				EnforceControl: viper.GetBool("xray.stealth.enforce_control"),
				ProbeInterval:  viper.GetDuration("xray.stealth.probe_interval"),
				ProbeTimeout:   viper.GetDuration("xray.stealth.probe_timeout"),
			},
			ExitNode: ExitNodeConfig{
				Enabled:      viper.GetBool("xray.exit_node.enabled"),
				AllowPrivate: viper.GetBool("xray.exit_node.allow_private"),
				AllowDNS:     viper.GetBool("xray.exit_node.allow_dns"),
				DNSUpstream:  viper.GetString("xray.exit_node.dns_upstream"),
				DialTimeout:  viper.GetDuration("xray.exit_node.dial_timeout"),
			},
			StrictUUID: viper.GetBool("xray.strict_uuid"),
		},

		CLI: CLIConfig{
			Address:  viper.GetString("cli.address"),
			APIKey:   viper.GetString("cli.api_key"),
			Timeout:  viper.GetDuration("cli.timeout"),
			Insecure: viper.GetBool("cli.insecure"),
		},

		Log: logConfig,

		Tuning: Tuning{
			NotifierSendTimeout: viper.GetDuration("tuning.notifier_send_timeout"),
			BatchChangeDelay:    viper.GetDuration("tuning.batch_change_delay"),
			NodeMapSessionBufferedChanSize: viper.GetInt(
				"tuning.node_mapsession_buffered_chan_size",
			),
			BatcherWorkers: func() int {
				if workers := viper.GetInt("tuning.batcher_workers"); workers > 0 {
					return workers
				}

				return DefaultBatcherWorkers()
			}(),
			RegisterCacheExpiration: viper.GetDuration("tuning.register_cache_expiration"),
			RegisterCacheMaxEntries: viper.GetInt("tuning.register_cache_max_entries"),
			NodeStoreBatchSize:      viper.GetInt("tuning.node_store_batch_size"),
			NodeStoreBatchTimeout:   viper.GetDuration("tuning.node_store_batch_timeout"),
		},
	}

	// Initialise the per-server stealth secret and derive the Reality keypair /
	// short id. File-based secrets (xray.secret_path / private_key_path) are
	// enforced to have 0600-style permissions on POSIX and zeroized after read.
	scfg.XRay.Secret = viper.GetString("xray.secret")
	scfg.XRay.SecretPath = viper.GetString("xray.secret_path")
	if scfg.XRay.SecretPath != "" {
		if scfg.XRay.Secret != "" {
			return nil, fmt.Errorf("xray.secret and xray.secret_path are mutually exclusive")
		}
		sec, err := readSecretFileStrict(scfg.XRay.SecretPath, "xray.secret_path")
		if err != nil {
			return nil, err
		}
		scfg.XRay.Secret = sec
	}
	if scfg.XRay.Reality.PrivateKeyPath != "" {
		if scfg.XRay.Reality.PrivateKey != "" {
			return nil, fmt.Errorf("xray.reality.private_key and xray.reality.private_key_path are mutually exclusive")
		}
		pk, err := readSecretFileStrict(scfg.XRay.Reality.PrivateKeyPath, "xray.reality.private_key_path")
		if err != nil {
			return nil, err
		}
		scfg.XRay.Reality.PrivateKey = pk
	}
	stateDir := ""
	if scfg.Database.Type == "sqlite3" && scfg.Database.Sqlite.Path != "" {
		stateDir = filepath.Dir(scfg.Database.Sqlite.Path)
	}
	if err := scfg.XRay.InitIdentity(stateDir); err != nil {
		return nil, fmt.Errorf("initialising xray identity: %w", err)
	}

	return scfg, nil
}

func isZeroOrEmptyShortID(sidHex string) bool {
	s := strings.TrimSpace(sidHex)
	if s == "" {
		return true
	}
	b, err := hex.DecodeString(s)
	if err != nil || len(b) == 0 || len(b) > 8 {
		return false // malformed lengths are validated separately
	}
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func readSecretFileStrict(path, label string) (string, error) {
	resolved := os.ExpandEnv(strings.TrimSpace(path))
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(resolved); err == nil && fi.Mode().Perm()&0o077 != 0 {
			return "", fmt.Errorf("refusing to read %s from %q with insecure permissions %04o (run chmod 600)", label, resolved, fi.Mode().Perm())
		}
	}
	b, err := os.ReadFile(resolved)
	if err != nil {
		return "", fmt.Errorf("reading %s %q: %w", label, resolved, err)
	}
	val := strings.TrimSpace(string(b))
	clear(b)
	return val, nil
}

// ResolveXRayIdentity returns the per-server secret and derived Reality
// parameters exactly as the running server computes them, using the current
// viper configuration. The CLI uses it to generate VLESS URIs whose endpoint
// UUID/port match the server's listeners. It mirrors LoadServerConfig's
// identity initialisation (including the persisted secret at the database
// directory) so the two stay consistent.
func ResolveXRayIdentity() (secret, publicKey, shortID, dest string) {
	secret = viper.GetString("xray.secret")
	stateDir := ""
	// Mirror LoadServerConfig: only use sqlite path when database.type is sqlite.
	dbType := viper.GetString("database.type")
	if dbType == "" {
		dbType = "sqlite3"
	}
	if dbType == "sqlite" {
		dbType = "sqlite3"
	}
	if dbType == "sqlite3" {
		if dbPath := viper.GetString("database.sqlite.path"); dbPath != "" {
			stateDir = filepath.Dir(dbPath)
		}
	}
	x := XRayConfig{
		Secret: secret,
		Reality: RealityConfig{
			Dest:        viper.GetString("xray.reality.dest"),
			ServerNames: viper.GetStringSlice("xray.reality.server_names"),
			PrivateKey:  viper.GetString("xray.reality.private_key"),
			PublicKey:   viper.GetString("xray.reality.public_key"),
			ShortID:     viper.GetString("xray.reality.short_id"),
			ShortIDs:    viper.GetStringSlice("xray.reality.short_ids"),
			SpiderX:     viper.GetString("xray.reality.spider_x"),
		},
	}
	_ = x.InitIdentity(stateDir)
	return x.Secret, x.Reality.PublicKey, x.Reality.ShortID, x.Reality.Dest
}

// BaseDomain cannot be a suffix of the server URL.
// This is because Tailscale takes over the domain in BaseDomain,
// causing the stealthscale server and DERP to be unreachable.
// For Tailscale upstream, the following is true:
// - DERP run on their own domains.
// - Control plane runs on login.tailscale.com/controlplane.tailscale.com.
// - MagicDNS (BaseDomain) for users is on a *.ts.net domain per tailnet (e.g. tail-scale.ts.net).
func isSafeServerURL(serverURL, baseDomain string) error {
	server, err := url.Parse(serverURL)
	if err != nil {
		return err
	}

	if server.Hostname() == baseDomain {
		return errServerURLSame
	}

	if strings.HasSuffix(server.Hostname(), "."+baseDomain) {
		return errServerURLSuffix
	}

	return nil
}

type deprecator struct {
	warns  set.Set[string]
	fatals set.Set[string]
}

// fatal deprecates and adds an entry to the fatal list of options if the oldKey is set.
func (d *deprecator) fatal(oldKey string) {
	if viper.IsSet(oldKey) {
		d.fatals.Add(
			fmt.Sprintf(
				"The %q configuration key has been removed. Please see the changelog for more details.",
				oldKey,
			),
		)
	}
}

// fatalWithHint behaves like fatal but appends a remediation pointer to
// the message so operators see exactly what to do without leaving the
// terminal. Use it when the removed key has a clean replacement on the
// policy side.
func (d *deprecator) fatalWithHint(oldKey, hint string) {
	if viper.IsSet(oldKey) {
		d.fatals.Add(
			fmt.Sprintf(
				"The %q configuration key has been removed. %s",
				oldKey,
				hint,
			),
		)
	}
}

// fatalIfNewKeyIsNotUsed deprecates and adds an entry to the fatal list of options if the oldKey is set and the new key is _not_ set.
// If the new key is set, a warning is emitted instead.
func (d *deprecator) fatalIfNewKeyIsNotUsed(newKey, oldKey string) {
	if viper.IsSet(oldKey) && !viper.IsSet(newKey) {
		d.fatals.Add(
			fmt.Sprintf(
				"The %q configuration key is deprecated. Please use %q instead. %q has been removed.",
				oldKey,
				newKey,
				oldKey,
			),
		)
	} else if viper.IsSet(oldKey) {
		d.warns.Add(fmt.Sprintf("The %q configuration key is deprecated. Please use %q instead. %q has been removed.", oldKey, newKey, oldKey))
	}
}

// fatalIfSet fatals if the oldKey is set at all, regardless of whether
// the newKey is set. Use this when the old key has been fully removed
// and any use of it should be a hard error.
func (d *deprecator) fatalIfSet(oldKey, newKey string) {
	if viper.IsSet(oldKey) {
		d.fatals.Add(
			fmt.Sprintf(
				"The %q configuration key has been removed. Please use %q instead.",
				oldKey,
				newKey,
			),
		)
	}
}

// warn deprecates and adds an option to log a warning if the oldKey is set.
//
//nolint:unused
func (d *deprecator) warnNoAlias(newKey, oldKey string) {
	if viper.IsSet(oldKey) {
		d.warns.Add(
			fmt.Sprintf(
				"The %q configuration key is deprecated. Please use %q instead. %q has been removed.",
				oldKey,
				newKey,
				oldKey,
			),
		)
	}
}

func (d *deprecator) String() string {
	var b strings.Builder

	for _, w := range d.warns.Slice() {
		fmt.Fprintf(&b, "WARN: %s\n", w)
	}

	for _, f := range d.fatals.Slice() {
		fmt.Fprintf(&b, "FATAL: %s\n", f)
	}

	return b.String()
}

func (d *deprecator) Log() {
	if len(d.fatals) > 0 {
		log.Fatal().Msg("\n" + d.String())
	} else if len(d.warns) > 0 {
		log.Warn().Msg("\n" + d.String())
	}
}

// tailcfgDNSMu guards concurrent access to the mutable ExtraRecords of
// [Config.TailcfgDNSConfig] between the extra-records file watcher (writer)
// and the per-client map builds that clone it (readers). It is a package-level
// lock so [Config] stays freely copyable during construction.
var tailcfgDNSMu sync.RWMutex

// CloneTailcfgDNSConfig returns a deep copy of [Config.TailcfgDNSConfig], or
// nil if none is set. Safe for concurrent use with [Config.SetExtraRecords].
func (c *Config) CloneTailcfgDNSConfig() *tailcfg.DNSConfig {
	tailcfgDNSMu.RLock()
	defer tailcfgDNSMu.RUnlock()

	if c.TailcfgDNSConfig == nil {
		return nil
	}

	return c.TailcfgDNSConfig.Clone()
}

// SetExtraRecords replaces the ExtraRecords of [Config.TailcfgDNSConfig]. Safe
// for concurrent use with [Config.CloneTailcfgDNSConfig].
func (c *Config) SetExtraRecords(records []tailcfg.DNSRecord) {
	tailcfgDNSMu.Lock()
	defer tailcfgDNSMu.Unlock()

	if c.TailcfgDNSConfig != nil {
		c.TailcfgDNSConfig.ExtraRecords = records
	}
}
