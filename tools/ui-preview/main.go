// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

// ui-preview serves the real embedded StealthScale WebUI backed by deterministic
// fake demo data (loopback only, zero real secrets). Used for local visual
// auditing and deterministic PNG golden-hash rendering.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/tomiwebpro/stealthscale/hscontrol/derp"
	"github.com/tomiwebpro/stealthscale/hscontrol/stealth"
	"github.com/tomiwebpro/stealthscale/hscontrol/types"
	"github.com/tomiwebpro/stealthscale/hscontrol/webui"
	"tailscale.com/tailcfg"
	"tailscale.com/types/views"
)

type demoState struct {
	mu      sync.Mutex
	nodes   []types.NodeView
	users   []types.User
	keys    []types.PreAuthKey
	apiKeys []types.APIKey
	policy  *types.Policy
	derpMap *tailcfg.DERPMap
	runtime bool
}

func newDemoState() *demoState {
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	exp1 := t0.Add(30 * 24 * time.Hour)
	exp2 := t0.Add(90 * 24 * time.Hour)
	uid1 := uint(1)
	uid2 := uint(2)
	ip4a := netip.MustParseAddr("100.64.0.1")
	ip4b := netip.MustParseAddr("100.64.0.2")
	ip4c := netip.MustParseAddr("100.64.0.3")
	ip6a := netip.MustParseAddr("fd7a:115c:a1e0::1")
	ip6b := netip.MustParseAddr("fd7a:115c:a1e0::2")
	ip6c := netip.MustParseAddr("fd7a:115c:a1e0::3")

	n1 := (&types.Node{
		ID:        1,
		Hostname:  "studio-laptop",
		GivenName: "studio-laptop",
		UserID:    &uid1,
		IPv4:      &ip4a,
		IPv6:      &ip6a,
		Tags:      []string{"tag:laptop", "tag:owner"},
		Expiry:    &exp2,
	}).View()
	n2 := (&types.Node{
		ID:        2,
		Hostname:  "home-nas",
		GivenName: "home-nas",
		UserID:    &uid1,
		IPv4:      &ip4b,
		IPv6:      &ip6b,
		Tags:      []string{"tag:server"},
	}).View()
	n3 := (&types.Node{
		ID:        3,
		Hostname:  "travel-phone",
		GivenName: "travel-phone",
		UserID:    &uid2,
		IPv4:      &ip4c,
		IPv6:      &ip6c,
		Expiry:    &exp1,
	}).View()

	created := t0.Add(-48 * time.Hour)
	dm := &tailcfg.DERPMap{
		Regions: map[int]*tailcfg.DERPRegion{
			901: {
				RegionID:   901,
				RegionCode: "ams",
				RegionName: "Amsterdam Relay",
				Nodes: []*tailcfg.DERPNode{
					{Name: "901a", RegionID: 901, HostName: "relay-eu.example.test", DERPPort: 443, STUNPort: 3478},
				},
			},
			902: {
				RegionID:   902,
				RegionCode: "nyc",
				RegionName: "New York Relay",
				Nodes: []*tailcfg.DERPNode{
					{Name: "902a", RegionID: 902, HostName: "relay-us.example.test", DERPPort: 443, STUNPort: 3478},
				},
			},
			903: {
				RegionID:   903,
				RegionCode: "sin",
				RegionName: "Singapore Relay",
				Nodes: []*tailcfg.DERPNode{
					{Name: "903a", RegionID: 903, HostName: "relay-ap.example.test", DERPPort: 443, STUNPort: 3478},
				},
			},
		},
	}

	return &demoState{
		nodes: []types.NodeView{n1, n2, n3},
		users: []types.User{
			{Name: "alex", DisplayName: "Alex Mercer", Email: "alex@example.test", Provider: "local"},
			{Name: "sam", DisplayName: "Sam Rivera", Email: "sam@example.test", Provider: "local"},
		},
		keys: []types.PreAuthKey{
			{ID: 1, Prefix: "demo1234", Key: "demo1234...", UserID: &uid1, Reusable: true, Expiration: &exp1, CreatedAt: &created},
			{ID: 2, Prefix: "demo5678", Key: "demo5678...", UserID: &uid2, Ephemeral: true, Expiration: &exp2, CreatedAt: &created},
		},
		apiKeys: []types.APIKey{
			{ID: 1, Prefix: "demokey1", CreatedAt: &created, Expiration: &exp2},
		},
		policy: &types.Policy{
			Data: "{\n  \"acls\": [\n    {\"action\": \"accept\", \"src\": [\"*\"], \"dst\": [\"*:*\"]}\n  ]\n}",
		},
		derpMap: dm,
	}
}

func (s *demoState) ListNodes(nodeIDs ...types.NodeID) views.Slice[types.NodeView] {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(nodeIDs) == 0 {
		return views.SliceOf(s.nodes)
	}
	want := make(map[types.NodeID]struct{}, len(nodeIDs))
	for _, id := range nodeIDs {
		want[id] = struct{}{}
	}
	var out []types.NodeView
	for _, n := range s.nodes {
		if _, ok := want[n.ID()]; ok {
			out = append(out, n)
		}
	}
	return views.SliceOf(out)
}

func (s *demoState) ListAllUsers() ([]types.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]types.User, len(s.users))
	for i, u := range s.users {
		u.ID = uint(i + 1)
		out[i] = u
	}
	return out, nil
}

func (s *demoState) ListPreAuthKeys() ([]types.PreAuthKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]types.PreAuthKey(nil), s.keys...), nil
}

func (s *demoState) ListAPIKeys() ([]types.APIKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]types.APIKey(nil), s.apiKeys...), nil
}

func (s *demoState) GetPolicy() (*types.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.policy, nil
}

func (s *demoState) DERPMap() tailcfg.DERPMapView {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.derpMap == nil {
		return tailcfg.DERPMapView{}
	}
	return s.derpMap.View()
}

func (s *demoState) DERPMapIsRuntime() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runtime
}

func (s *demoState) SetDERPMapRuntime(dm *tailcfg.DERPMap) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.derpMap = dm
	s.runtime = true
}

func (s *demoState) PingDB(_ context.Context) error { return nil }

func (s *demoState) ElectionSnapshot() map[string]any {
	return map[string]any{
		"mode":         "auto",
		"primary_node": "1",
		"has_primary":  true,
	}
}

func (s *demoState) CreatePreAuthKey(uid *types.UserID, reusable, ephemeral bool, exp *time.Time, _ []string) (*types.PreAuthKeyNew, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := fmt.Sprintf("demo-pak-%02d", len(s.keys)+1)
	id := uint64(len(s.keys) + 1)
	var rawUID *uint
	if uid != nil {
		u := uint(*uid)
		rawUID = &u
	}
	s.keys = append(s.keys, types.PreAuthKey{
		ID:         id,
		Prefix:     "demo",
		Key:        k,
		UserID:     rawUID,
		Reusable:   reusable,
		Ephemeral:  ephemeral,
		Expiration: exp,
	})
	return &types.PreAuthKeyNew{
		ID:         id,
		Key:        k,
		Reusable:   reusable,
		Ephemeral:  ephemeral,
		Expiration: exp,
	}, nil
}

type demoDecoy struct {
	mu  sync.Mutex
	cfg *types.Config
}

func (d *demoDecoy) SetRealityDecoy(_ context.Context, dest string, serverNames []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cfg.XRay.Reality.Dest = dest
	d.cfg.XRay.Reality.ServerNames = append([]string(nil), serverNames...)
	return nil
}

func (d *demoDecoy) ProbeRealityDecoy(_ context.Context) error {
	return nil
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8787", "Loopback bind address for preview server")
	flag.Parse()

	cfg := &types.Config{
		ServerURL: "https://demo.example.test",
		DERP: types.DERPConfig{
			ServerEnabled: true,
		},
		XRay: types.XRayConfig{
			Enabled:        true,
			ListenAddr:     "203.0.113.10",
			BaseListenPort: 443,
			MaxListenPort:  443,
			Security:       "reality_xtls",
			Secret:         "deterministic-ui-preview-secret",
			UTLSFingerprint: "chrome",
			Reality: types.RealityConfig{
				Dest:        "www.cloudflare.com:443",
				ServerNames: []string{"www.cloudflare.com", "cloudflare.com"},
				PublicKey:   strings.Repeat("a", 64),
				ShortID:     "0123456789abcdef",
			},
			Stealth: types.StealthConfig{
				Enforce:        true,
				EnforceControl: false, // Preview/golden fixture mode only (loopback)
			},
		},
	}

	checker := stealth.New(&cfg.XRay)
	checker.SetReady(true)
	derp.SetStealthChecker(checker)

	st := newDemoState()
	dc := &demoDecoy{cfg: cfg}
	h := webui.HandlerWithOptions(cfg, st, dc)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/web/", http.StatusFound)
			return
		}
		h.ServeHTTP(w, r)
	})

	fmt.Printf("StealthScale UI preview listening on http://%s/web/ (fake demo data)\n", *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}
