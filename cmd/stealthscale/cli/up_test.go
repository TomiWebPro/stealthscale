package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tomiwebpro/stealthscale/hscontrol/types"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

// setUpFlag sets a flag on upCmd and restores its previous
// value when the test ends, so flag state cannot leak
// between tests.
func setUpFlag(t *testing.T, name, value string) {
	t.Helper()

	flag := upCmd.Flags().Lookup(name)
	require.NotNil(t, flag, "up command has no --%s flag", name)

	old := flag.Value.String()
	require.NoError(t, flag.Value.Set(value))

	t.Cleanup(func() {
		require.NoError(t, flag.Value.Set(old))
	})
}

// vlessEndpointFixture serves GET /web/api/vless/{id} like
// the coordinator's Web UI API (hscontrol/webui/webui.go
// handleVLESS). When auth is non-nil the presented
// Authorization header is captured into it. A non-200
// status makes the fixture answer with that status instead
// of the JSON body.
func vlessEndpointFixture(t *testing.T, uri string, status int, auth *string) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth != nil {
			*auth = r.Header.Get("Authorization")
		}

		if status != http.StatusOK {
			http.Error(w, "authentication required", status)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"nodeID":  "1",
			"uuid":    "9f4d4f6c-d1e2-4a3b-9c8d-7a6b5c4d3e2f",
			"port":    10042,
			"uri":     uri,
			"config":  map[string]any{},
			"address": "10.0.0.5",
		})
	}))
	t.Cleanup(srv.Close)

	return srv
}

// TestFetchVLESSURIFetchesEndpointFromWebUIAPI pins the
// discovery contract behind `stscale up --node-id`: the URI
// comes from the coordinator's GET /web/api/vless/{id}, the
// node ID is rendered into the path, and the API key (when
// provided) is sent as a Bearer token.
func TestFetchVLESSURIFetchesEndpointFromWebUIAPI(t *testing.T) {
	const uri = "vless://9f4d4f6c-d1e2-4a3b-9c8d-7a6b5c4d3e2f@10.0.0.5:10042?security=reality_xtls&fp=chrome&dest=www.cloudflare.com%3A443&pbk=pubkey&sid=shortid"

	var gotPath, gotAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"nodeID":  "1",
			"uuid":    "9f4d4f6c-d1e2-4a3b-9c8d-7a6b5c4d3e2f",
			"port":    10042,
			"uri":     uri,
			"config":  map[string]any{},
			"address": "10.0.0.5",
		})
	}))
	t.Cleanup(srv.Close)

	got, err := fetchVLESSURI(context.Background(), srv.URL, types.NodeID(1), "test-api-key", false, nil)
	require.NoError(t, err)
	assert.Equal(t, uri, got)
	assert.Equal(t, "/web/api/vless/1", gotPath)
	assert.Equal(t, "Bearer test-api-key", gotAuth)
}

// TestFetchVLESSURINoAPIKeySendsNoAuthHeader verifies the
// fetch stays anonymous when no API key is configured (open
// Web UI API, stealth enforcement off) — no empty Bearer
// header is sent.
func TestFetchVLESSURINoAPIKeySendsNoAuthHeader(t *testing.T) {
	const uri = "vless://9f4d4f6c-d1e2-4a3b-9c8d-7a6b5c4d3e2f@10.0.0.5:10042?security=reality_xtls"

	var gotAuth string

	srv := vlessEndpointFixture(t, uri, http.StatusOK, &gotAuth)

	got, err := fetchVLESSURI(context.Background(), srv.URL, types.NodeID(1), "", false, nil)
	require.NoError(t, err)
	assert.Equal(t, uri, got)
	assert.Empty(t, gotAuth)
}

// TestFetchVLESSURIUnauthorized pins the failure mode when
// the coordinator enforces stealth control
// (xray.stealth.enforce_control): the Web UI API answers
// 401 and the CLI must tell the operator how to satisfy it
// (--api-key / STEALTHSCALE_CLI_API_KEY), not just
// surface the status code.
func TestFetchVLESSURIUnauthorized(t *testing.T) {
	srv := vlessEndpointFixture(t, "", http.StatusUnauthorized, nil)

	_, err := fetchVLESSURI(context.Background(), srv.URL, types.NodeID(1), "", false, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTP 401")
	assert.Contains(t, err.Error(), "--api-key")
	assert.Contains(t, err.Error(), "STEALTHSCALE_CLI_API_KEY")
}

// TestFetchVLESSURIMissingURI verifies a 200 response
// without a URI is an error, not a silently empty endpoint.
func TestFetchVLESSURIMissingURI(t *testing.T) {
	srv := vlessEndpointFixture(t, "", http.StatusOK, nil)

	_, err := fetchVLESSURI(context.Background(), srv.URL, types.NodeID(1), "", false, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no VLESS URI")
}

// TestUpNodeIDJoinsWithoutCopyPaste pins the one-command
// join: with --node-id and --coordinator, `stscale up`
// fetches the endpoint from the coordinator and dials it —
// no --vless-uri copy/paste. The flow is expected to fail
// at the VLESS dial (the fixture server is not a VLESS
// listener); the error must prove the fetched URI was used,
// not the missing-flag error.
func TestUpNodeIDJoinsWithoutCopyPaste(t *testing.T) {
	// The handler reads uri at request time, so the fixture
	// can serve a URI that points at the fixture server
	// itself — the dial then proves the fetched URI was used.
	var uri string

	var gotAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"nodeID":  "1",
			"uuid":    "9f4d4f6c-d1e2-4a3b-9c8d-7a6b5c4d3e2f",
			"port":    10042,
			"uri":     uri,
			"config":  map[string]any{},
			"address": "10.0.0.5",
		})
	}))
	t.Cleanup(srv.Close)

	// reality_xtls without pbk fails fast inside DialVLESS
	// (fail-closed: refuses to downgrade to plain uTLS).
	uri = fmt.Sprintf(
		"vless://9f4d4f6c-d1e2-4a3b-9c8d-7a6b5c4d3e2f@%s?security=reality_xtls&fp=chrome&dest=www.cloudflare.com%%3A443",
		srv.Listener.Addr().String(),
	)

	setUpFlag(t, "coordinator", srv.URL)
	setUpFlag(t, "node-id", "1")
	setUpFlag(t, "authkey", "test-auth-key")
	setUpFlag(t, "api-key", "test-api-key")
	setUpFlag(t, "timeout", "5s")

	err := upCmd.RunE(upCmd, []string{})
	require.Error(t, err)

	// URI resolution succeeded — the failure is the stealth
	// transport dial against the plain-HTTP fixture server.
	assert.Contains(t, err.Error(), "VLESS dial failed")
	assert.NotContains(
		t,
		err.Error(),
		"--vless-uri (or --endpoint) is required",
		"the endpoint must come from --node-id, not the missing-flag error",
	)
	assert.Contains(
		t,
		err.Error(),
		srv.Listener.Addr().String(),
		"the dial must target the address from the fetched URI",
	)
	assert.Equal(t, "Bearer test-api-key", gotAuth)
}

// TestUpNodeIDRequiresCoordinator pins the guard: --node-id
// without --coordinator is a usage error (the endpoint has
// to be fetched from somewhere).
func TestUpNodeIDRequiresCoordinator(t *testing.T) {
	setUpFlag(t, "node-id", "1")

	err := upCmd.RunE(upCmd, []string{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--node-id requires --coordinator")
}

// TestUpAddressOverrideAppliesToFetchedEndpoint pins the
// override for the common case where the coordinator's
// xray.listen_addr is 0.0.0.0 (not dialable from a client):
// --address replaces the address in the fetched URI before
// dialing, so the join stays copy/paste-free.
func TestUpAddressOverrideAppliesToFetchedEndpoint(t *testing.T) {
	// The fixture advertises a non-dialable address; the
	// override replaces it before the dial.
	srv := vlessEndpointFixture(
		t,
		"vless://9f4d4f6c-d1e2-4a3b-9c8d-7a6b5c4d3e2f@10.0.0.5:10042?security=reality_xtls&fp=chrome&dest=www.cloudflare.com%3A443",
		http.StatusOK,
		nil,
	)

	setUpFlag(t, "coordinator", srv.URL)
	setUpFlag(t, "node-id", "1")
	setUpFlag(t, "authkey", "test-auth-key")
	setUpFlag(t, "address", "127.0.0.1")
	setUpFlag(t, "timeout", "5s")

	err := upCmd.RunE(upCmd, []string{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "VLESS dial failed")
	assert.Contains(t, err.Error(), "127.0.0.1:10042")
	assert.NotContains(t, err.Error(), "10.0.0.5")

	// The dial-failure hints must point at real CLI surface:
	// 'stscale nodes vless' prints the PBK/SID/Dest/FP columns
	// by default. There is no --verbose flag — a hint that
	// references a non-existent flag is a dead end for the user.
	assert.Contains(t, err.Error(), "stscale nodes vless")
	assert.NotContains(t, err.Error(), "--verbose")
}

// TestLoadOrCreateNodeKeyPersistsIdentity pins the node-identity
// persistence the coordinator's restart fast-path depends on: the
// node key written by one `stscale up` run is the key the next
// run presents, so an existing node re-registering with the same
// node key skips pre-auth-key validation (hscontrol/state
// HandleNodeFromPreAuthKey) and re-registers even when its
// one-shot pre-auth key was already spent by the first run —
// the scenario TestGitHubIssue2830_NodeRestartWithUsedPreAuthKey
// pins server-side. Before the fix every run generated a fresh
// node key (the persisted node.key was written but never read),
// forcing the rotation path — which requires a valid, unspent
// key — on every restart.
func TestLoadOrCreateNodeKeyPersistsIdentity(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()

	first, err := loadOrCreateNodeKey(stateDir)
	require.NoError(t, err)
	require.False(t, first.IsZero(), "a fresh state dir must yield a generated key")

	// A second run in the same state dir must reuse the key, not
	// rotate it: a fresh key here is the bug that broke restarts
	// with a spent one-shot pre-auth key.
	second, err := loadOrCreateNodeKey(stateDir)
	require.NoError(t, err)
	assert.Equal(t, first, second, "re-runs must reuse the persisted node key")

	// The key file lands next to machine.key with 0600 perms.
	info, err := os.Stat(filepath.Join(stateDir, "node.key"))
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o600), info.Mode().Perm())

	// A corrupt file (e.g. a partially written upgrade) is
	// replaced with a fresh, valid key rather than failing the
	// join.
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "node.key"), []byte("not a node key"), 0o600))

	regenerated, err := loadOrCreateNodeKey(stateDir)
	require.NoError(t, err)
	require.False(t, regenerated.IsZero())
	assert.NotEqual(t, first, regenerated, "corrupt content must be replaced, not reused")
}

// TestLoadOrCreateNodeKeySharesStateDirWithMachineKey pins that
// both identity keys resolve to the same directory, so a single
// --state-dir (or the default ~/.stealthscale) backs the whole
// node identity: the machine key that opens the Noise session and
// the node key that registers must not live in different places.
func TestLoadOrCreateNodeKeySharesStateDirWithMachineKey(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()

	_, err := loadOrCreateMachineKey(stateDir)
	require.NoError(t, err)

	_, err = loadOrCreateNodeKey(stateDir)
	require.NoError(t, err)

	for _, name := range []string{"machine.key", "node.key"} {
		_, err := os.Stat(filepath.Join(stateDir, name))
		assert.NoError(t, err, "%s must be persisted in the shared state dir", name)
	}
}

// TestPendingRegistrationMessageSurfacesAuthURL pins that a
// pending registration surfaces the coordinator's registration
// URL verbatim: the URL embeds the auth ID and is the only
// handle the operator has on the pending session — opening it
// renders the exact `stealthscale auth register --auth-id
// <id> --user <user>` command (web provider) or the OIDC
// confirmation interstitial. A generic hint instead sends the
// operator hunting for the auth ID in the Web UI. An empty
// URL (the server minted none, e.g. an expired node key)
// must fall back to the generic hint — never print an empty
// URL.
func TestPendingRegistrationMessageSurfacesAuthURL(t *testing.T) {
	t.Parallel()

	authURL := "http://ctl.example.com/register/0123456789abcdef"

	assert.Equal(t,
		"register response: machine not yet authorized. Complete the registration at: "+authURL,
		pendingRegistrationMessage(authURL),
		"the registration URL must be surfaced verbatim so the operator can act on it")

	assert.Equal(t,
		"register response: machine not yet authorized (check authkey or approve via coordinator)",
		pendingRegistrationMessage(""),
		"no URL minted: fall back to the generic hint, never an empty URL")
}

// scriptedResponse is one canned RoundTrip answer.
type scriptedResponse struct {
	status int
	body   string
}

// scriptedTransport answers RoundTrip from a fixed script
// and records the decoded RegisterRequest of every call.
// When the script is exhausted the last entry repeats, so
// an "always failing" script keeps failing for as long as
// the caller retries.
type scriptedTransport struct {
	t         *testing.T
	responses []scriptedResponse
	requests  []tailcfg.RegisterRequest
}

func (rt *scriptedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.t.Helper()

	if len(rt.responses) == 0 {
		rt.t.Fatal("scriptedTransport: empty response script")
	}

	var regReq tailcfg.RegisterRequest

	if req.Body != nil {
		data, err := io.ReadAll(req.Body)
		require.NoError(rt.t, err)
		require.NoError(rt.t, json.Unmarshal(data, &regReq))
	}

	rt.requests = append(rt.requests, regReq)

	i := len(rt.requests) - 1

	if i >= len(rt.responses) {
		i = len(rt.responses) - 1
	}

	next := rt.responses[i]

	//nolint:exhaustruct_v5 // test fixture: only the fields registerOnce reads
	return &http.Response{
		StatusCode: next.status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(next.body)),
		Request:    req,
	}, nil
}

// interactiveRegistrationFixture builds the RegisterRequest
// `stscale up` sends for an interactive (no pre-auth key)
// registration: the node identity and announced hostname
// must survive onto every followup poll.
func interactiveRegistrationFixture(nodeKey key.NodePublic) tailcfg.RegisterRequest {
	//nolint:exhaustruct_v5 // test fixture: only the identity fields matter
	return tailcfg.RegisterRequest{
		Version: tailcfg.CurrentCapabilityVersion,
		NodeKey: nodeKey,
		//nolint:exhaustruct_v5 // test fixture: only the hostname matters
		Hostinfo: &tailcfg.Hostinfo{Hostname: "interactive-node"},
	}
}

// TestCompleteInteractiveRegistrationPollsUntilAuthorized
// pins the interactive half of the join flow (no --authkey):
// the pending answer's registration URL becomes the followup
// poll, the poll carries no auth key, and the loop survives
// a transient poll failure (the coordinator's wait window
// expiring) until the operator's approval verdict lands.
func TestCompleteInteractiveRegistrationPollsUntilAuthorized(t *testing.T) {
	t.Parallel()

	const authURL = "http://ctl.example.com/register/0123456789abcdef"

	nodeKey := key.NewNode()

	//nolint:exhaustruct_v5 // test fixture: requests fills up during RoundTrip
	rt := &scriptedTransport{
		t: t,
		responses: []scriptedResponse{
			{status: http.StatusOK, body: `{"AuthURL":"` + authURL + `"}`},
			{status: http.StatusUnauthorized, body: "registration timed out"},
			{status: http.StatusOK, body: `{"MachineAuthorized":true,"User":{"ID":1,"DisplayName":"alice"},"Login":{"Provider":"web","LoginName":"alice@example.com"}}`},
		},
	}

	resp, err := completeInteractiveRegistration(context.Background(), rt, interactiveRegistrationFixture(nodeKey.Public()), authURL, 5*time.Second)
	require.NoError(t, err)
	require.True(t, resp.MachineAuthorized)

	//nolint:exhaustruct_v5 // test fixture: only ID and DisplayName are set
	assert.Equal(t, tailcfg.User{ID: 1, DisplayName: "alice"}, resp.User)
	assert.Equal(t, "alice@example.com", resp.Login.LoginName)

	require.Len(t, rt.requests, 3)

	// Every recorded request is a followup poll (the
	// initial register request is sent by RunE before
	// the polling loop starts): each must carry the
	// session URL and no auth key.
	for i, got := range rt.requests {
		assert.Equal(t, authURL, got.Followup, "poll %d must carry the registration URL as followup", i)
		assert.Nil(t, got.Auth, "poll %d must not carry an auth key", i)
		assert.Equal(t, nodeKey.Public(), got.NodeKey, "poll %d must keep the node identity", i)
		assert.Equal(t, "interactive-node", got.Hostinfo.Hostname, "poll %d must keep the announced hostname", i)
	}
}

// TestCompleteInteractiveRegistrationFollowsRestartedURL
// pins the rejection/expiry restart: when the coordinator
// answers a poll with a fresh registration URL, the CLI
// surfaces it and keeps polling the NEW URL — the operator
// must approve the fresh session, so polling the dead one
// would hang the join until the budget expired.
func TestCompleteInteractiveRegistrationFollowsRestartedURL(t *testing.T) {
	t.Parallel()

	firstURL := "http://ctl.example.com/register/first"
	restartedURL := "http://ctl.example.com/register/restarted"

	//nolint:exhaustruct_v5 // test fixture: requests fills up during RoundTrip
	rt := &scriptedTransport{
		t: t,
		responses: []scriptedResponse{
			{status: http.StatusOK, body: `{"AuthURL":"` + firstURL + `"}`},
			{status: http.StatusOK, body: `{"AuthURL":"` + restartedURL + `"}`},
			{status: http.StatusOK, body: `{"MachineAuthorized":true,"User":{"ID":1,"DisplayName":"alice"},"Login":{"Provider":"web","LoginName":"alice@example.com"}}`},
		},
	}

	nodeKey := key.NewNode()

	resp, err := completeInteractiveRegistration(context.Background(), rt, interactiveRegistrationFixture(nodeKey.Public()), firstURL, 5*time.Second)
	require.NoError(t, err)
	require.True(t, resp.MachineAuthorized)

	require.Len(t, rt.requests, 3)

	assert.Equal(t, firstURL, rt.requests[1].Followup)
	assert.Equal(t, restartedURL, rt.requests[2].Followup, "the poll must follow the restarted session URL")
}

// TestCompleteInteractiveRegistrationTimesOut pins the
// budget: a coordinator that never authorizes the
// registration (every poll fails) ends the join with an
// actionable error instead of hanging or hammering the
// coordinator — the retry delay bounds the polling rate.
func TestCompleteInteractiveRegistrationTimesOut(t *testing.T) {
	t.Parallel()

	//nolint:exhaustruct_v5 // test fixture: requests fills up during RoundTrip
	rt := &scriptedTransport{
		t: t,
		responses: []scriptedResponse{
			{status: http.StatusUnauthorized, body: "registration timed out"},
		},
	}

	start := time.Now()

	_, err := completeInteractiveRegistration(
		context.Background(),
		rt,
		interactiveRegistrationFixture(key.NewNode().Public()),
		"http://ctl.example.com/register/0123456789abcdef",
		100*time.Millisecond,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "interactive registration not completed")
	assert.Contains(t, err.Error(), "registration timed out")
	assert.Less(t, time.Since(start), 5*time.Second, "the budget must bound the loop")

	// 100ms of budget with a 500ms retry delay allows
	// only the first poll, never a hot loop.
	assert.LessOrEqual(t, len(rt.requests), 2)
}

// TestCompleteInteractiveRegistrationWithoutURL pins the
// guard: a pending answer without a registration URL is a
// hard error — there is no handle on the session, so
// polling cannot even start.
func TestCompleteInteractiveRegistrationWithoutURL(t *testing.T) {
	t.Parallel()

	rt := &scriptedTransport{t: t} //nolint:exhaustruct_v5 // test fixture: no answers are scripted

	_, err := completeInteractiveRegistration(context.Background(), rt, interactiveRegistrationFixture(key.NewNode().Public()), "", 5*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no registration URL provided")
	assert.Empty(t, rt.requests, "the guard must fire before any request is sent")
}

// TestCompleteInteractiveRegistrationNeighboringFailureModes
// pins the failure modes a poll answer can carry: a dropped
// registration URL (no followup left to poll — must fail
// closed instead of silently minting fresh sessions), an
// expired node key, and a still-pending answer that carries
// the same URL (must keep polling, not error).
func TestCompleteInteractiveRegistrationNeighboringFailureModes(t *testing.T) {
	t.Parallel()

	t.Run("poll answer without URL fails closed", func(t *testing.T) {
		t.Parallel()

		//nolint:exhaustruct_v5 // test fixture: requests fills up during RoundTrip
		rt := &scriptedTransport{
			t: t,
			responses: []scriptedResponse{
				{status: http.StatusOK, body: `{}`},
			},
		}

		_, err := completeInteractiveRegistration(
			context.Background(),
			rt,
			interactiveRegistrationFixture(key.NewNode().Public()),
			"http://ctl.example.com/register/0123456789abcdef",
			5*time.Second,
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no registration URL provided")
	})

	t.Run("poll answer with expired node key errors", func(t *testing.T) {
		t.Parallel()

		//nolint:exhaustruct_v5 // test fixture: requests fills up during RoundTrip
		rt := &scriptedTransport{
			t: t,
			responses: []scriptedResponse{
				{status: http.StatusOK, body: `{"NodeKeyExpired":true}`},
			},
		}

		_, err := completeInteractiveRegistration(
			context.Background(),
			rt,
			interactiveRegistrationFixture(key.NewNode().Public()),
			"http://ctl.example.com/register/0123456789abcdef",
			5*time.Second,
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "node key expired")
	})

	t.Run("still-pending answer keeps polling", func(t *testing.T) {
		t.Parallel()

		const authURL = "http://ctl.example.com/register/0123456789abcdef"

		//nolint:exhaustruct_v5 // test fixture: requests fills up during RoundTrip
		rt := &scriptedTransport{
			t: t,
			responses: []scriptedResponse{
				{status: http.StatusOK, body: `{"AuthURL":"` + authURL + `"}`},
				{status: http.StatusOK, body: `{"AuthURL":"` + authURL + `"}`},
				{status: http.StatusOK, body: `{"MachineAuthorized":true,"User":{"ID":1,"DisplayName":"alice"},"Login":{"Provider":"web","LoginName":"alice@example.com"}}`},
			},
		}

		resp, err := completeInteractiveRegistration(context.Background(), rt, interactiveRegistrationFixture(key.NewNode().Public()), authURL, 5*time.Second)
		require.NoError(t, err)
		require.True(t, resp.MachineAuthorized)

		require.Len(t, rt.requests, 3)

		assert.Equal(t, authURL, rt.requests[2].Followup)
	})
}

// TestRegisterOnceSurfacesInBodyError pins the coordinator's
// actual registration-failure channel: the noise
// RegistrationHandler answers every registration failure —
// an invalid or spent pre-auth key, a node key already in
// use, a machine-key mismatch (hscontrol/noise.go
// RegistrationHandler wraps handleRegister's HTTPError, and
// any other error, via regErr) — with HTTP 200 and an
// in-body {"Error":"..."}, not an HTTP error status.
// registerOnce must fail closed on that body and surface
// the coordinator's message: silently treating it as a
// pending or authorized answer would misreport a rejected
// join as in progress.
func TestRegisterOnceSurfacesInBodyError(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		message string
	}{
		{name: "spent pre-auth key", message: "invalid pre auth key"},
		{
			name:    "machine-key mismatch",
			message: "node key in request does not match the one associated with this machine key",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			nodeKey := key.NewNode().Public()

			//nolint:exhaustruct_v5 // test fixture: requests fill up during RoundTrip
			rt := &scriptedTransport{
				t: t,
				responses: []scriptedResponse{
					{status: http.StatusOK, body: `{"Error":"` + tc.message + `"}`},
				},
			}

			_, err := registerOnce(context.Background(), rt, interactiveRegistrationFixture(nodeKey))
			require.Error(t, err, "an in-body coordinator error must fail the registration")
			require.ErrorIs(t, err, errRegisterError)
			assert.Contains(t, err.Error(), tc.message, "the coordinator's verdict must be surfaced verbatim")

			require.Len(t, rt.requests, 1)
			assert.Equal(t, nodeKey, rt.requests[0].NodeKey)
		})
	}
}
