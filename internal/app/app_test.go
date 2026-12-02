package app

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/ReeA11/change-ip/internal/network"
	"github.com/ReeA11/change-ip/internal/persist"
)

type fakeBackend struct {
	state     network.State
	mutations int
	added     []netip.Prefix
	routes    []network.Route
	rules     []network.Rule
}

func (f *fakeBackend) Interfaces() ([]string, error) { return []string{f.state.Interface}, nil }
func (f *fakeBackend) DefaultRoutes() ([]network.Route, error) {
	return []network.Route{f.state.DefaultRoute}, nil
}
func (f *fakeBackend) Snapshot(string) (network.State, error) { return f.state, nil }
func (f *fakeBackend) RouteTo(_ netip.Addr, iface string) (network.RouteResult, error) {
	return network.RouteResult{Interface: f.state.Interface, Source: f.state.OutboundSource, Gateway: f.state.DefaultRoute.Gateway, Table: f.state.DefaultRoute.Table}, nil
}
func (f *fakeBackend) AddAddress(_ string, prefix netip.Prefix) error {
	f.mutations++
	f.added = append(f.added, prefix)
	return nil
}
func (f *fakeBackend) DeleteAddress(string, netip.Prefix) error { f.mutations++; return nil }
func (f *fakeBackend) ReplaceRoute(route network.Route) error {
	f.mutations++
	f.routes = append(f.routes, route)
	return nil
}
func (f *fakeBackend) DeleteRoute(network.Route) error { f.mutations++; return nil }
func (f *fakeBackend) Rules() ([]network.Rule, error)  { return nil, nil }
func (f *fakeBackend) AddRule(rule network.Rule) error {
	f.mutations++
	f.rules = append(f.rules, rule)
	return nil
}
func (f *fakeBackend) DeleteRule(network.Rule) error { f.mutations++; return nil }
func appState() network.State {
	return network.State{Interface: "eth0", Addresses: []network.Address{{Prefix: netip.MustParsePrefix("192.0.2.10/24")}, {Prefix: netip.MustParsePrefix("192.0.2.20/24")}}, OutboundSource: netip.MustParseAddr("192.0.2.10"), DefaultRoute: network.Route{Interface: "eth0", Gateway: netip.MustParseAddr("192.0.2.1"), Source: netip.MustParseAddr("192.0.2.10"), Table: 254, Metric: 50}}
}
func TestResolveExistingAddressWithoutPrefix(t *testing.T) {
	f := &fakeBackend{state: appState()}
	a := New(f, "/usr/local/sbin/change-ip")
	p, e := a.Resolve(Options{Target: "192.0.2.20", Interface: "eth0"})
	if e != nil {
		t.Fatal(e)
	}
	if p.Target.OutboundSource != netip.MustParseAddr("192.0.2.20") || p.AddressToAdd != nil {
		t.Fatalf("%+v", p)
	}
}
func TestDryRunDoesNotMutate(t *testing.T) {
	f := &fakeBackend{state: appState()}
	a := New(f, "/usr/local/sbin/change-ip")
	a.Out = os.Stdout
	if _, e := a.Apply(Options{Target: "192.0.2.30/24", Interface: "eth0", DryRun: true, Yes: true}, nil); e != nil {
		t.Fatal(e)
	}
	if f.mutations != 0 {
		t.Fatalf("mutations=%d", f.mutations)
	}
}

func TestRoyaleSavedPoolRestoresAllThirtyAddresses(t *testing.T) {
	current := network.State{
		Interface: "eno1",
		Addresses: []network.Address{
			{Prefix: netip.MustParsePrefix("45.94.222.26/32")},
			{Prefix: netip.MustParsePrefix("178.83.112.129/32")},
		},
		OutboundSource: netip.MustParseAddr("45.94.222.26"),
		DefaultRoute:   network.Route{Interface: "eno1", Gateway: netip.MustParseAddr("45.94.222.1"), Source: netip.MustParseAddr("45.94.222.26"), Table: 254, Metric: 100},
	}
	desired := current
	for last := 130; last <= 158; last++ {
		desired.Addresses = append(desired.Addresses, network.Address{Prefix: netip.MustParsePrefix(fmt.Sprintf("178.83.112.%d/32", last))})
	}
	desired.ManagedRules = []network.Rule{{Source: netip.MustParsePrefix("178.83.112.130/32"), Table: 10130, Priority: 10130}}
	f := &fakeBackend{state: current}
	if err := New(f, "/usr/local/bin/change-ip").ApplyDesiredState(current, desired); err != nil {
		t.Fatal(err)
	}
	if len(f.added) != 29 || f.added[0].Addr() != netip.MustParseAddr("178.83.112.130") || f.added[28].Addr() != netip.MustParseAddr("178.83.112.158") {
		t.Fatalf("restored addresses=%v", f.added)
	}
	if len(f.routes) == 0 || f.routes[len(f.routes)-1] != desired.DefaultRoute || len(f.rules) != 1 || f.rules[0] != desired.ManagedRules[0] {
		t.Fatalf("routing changed incorrectly: routes=%v rules=%v", f.routes, f.rules)
	}
}

func TestSavedPoolGuardRejectsShortenedRuntime(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "apply-eno1.json")
	desired := network.State{Interface: "eno1", OutboundSource: netip.MustParseAddr("45.94.222.26")}
	for last := 129; last <= 158; last++ {
		desired.Addresses = append(desired.Addresses, network.Address{Prefix: netip.MustParsePrefix(fmt.Sprintf("178.83.112.%d/32", last))})
	}
	data, err := json.Marshal(persist.Config{Version: 1, State: desired})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	target := desired
	target.Addresses = target.Addresses[:1]
	if err = protectSavedAddresses(path, target); err == nil || !strings.Contains(err.Error(), "178.83.112.130/32") {
		t.Fatalf("shortened pool was accepted: %v", err)
	}
	if err = protectSavedAddresses(path, desired); err != nil {
		t.Fatalf("complete pool was rejected: %v", err)
	}
}
func TestNewAddressRequiresPrefix(t *testing.T) {
	f := &fakeBackend{state: appState()}
	a := New(f, "/usr/local/sbin/change-ip")
	if _, e := a.Resolve(Options{Target: "192.0.2.30", Interface: "eth0"}); e == nil {
		t.Fatal("expected prefix error")
	}
}

func TestResolveAddAddressesPreservesOutboundRoute(t *testing.T) {
	f := &fakeBackend{state: appState()}
	a := New(f, "/usr/local/sbin/change-ip")
	p, err := a.ResolveAddAddresses(Options{Interface: "eth0", Targets: []string{"192.0.2.30/24", "198.51.100.30/32"}})
	if err != nil {
		t.Fatal(err)
	}
	if p.ReplaceDefault || p.Target.OutboundSource != p.Before.OutboundSource || p.Target.DefaultRoute != p.Before.DefaultRoute {
		t.Fatalf("address-only plan changed outbound routing: %+v", p)
	}
	if len(p.AddedAddresses()) != 2 {
		t.Fatalf("addresses=%v", p.AddedAddresses())
	}
}

func TestResolveGatewayKeepsOutboundSource(t *testing.T) {
	f := &fakeBackend{state: appState()}
	a := New(f, "/usr/local/sbin/change-ip")
	p, err := a.ResolveGateway(Options{Interface: "eth0", Gateway: "192.0.2.254"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Target.OutboundSource != p.Before.OutboundSource || p.Target.DefaultRoute.Source != p.Before.OutboundSource {
		t.Fatalf("gateway plan changed source: %+v", p)
	}
	if p.Target.DefaultRoute.Gateway != netip.MustParseAddr("192.0.2.254") {
		t.Fatalf("gateway=%s", p.Target.DefaultRoute.Gateway)
	}
}

func TestResolveGatewayUsesSelectedSource(t *testing.T) {
	f := &fakeBackend{state: appState()}
	a := New(f, "/usr/local/sbin/change-ip")
	p, err := a.ResolveGateway(Options{Interface: "eth0", Gateway: "192.0.2.254", Target: "192.0.2.20"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Target.OutboundSource != netip.MustParseAddr("192.0.2.20") || p.Target.DefaultRoute.Source != netip.MustParseAddr("192.0.2.20") {
		t.Fatalf("gateway plan source = %s", p.Target.OutboundSource)
	}
}

func TestResolveGatewayRejectsUnconfiguredSource(t *testing.T) {
	f := &fakeBackend{state: appState()}
	a := New(f, "/usr/local/sbin/change-ip")
	if _, err := a.ResolveGateway(Options{Interface: "eth0", Gateway: "192.0.2.254", Target: "192.0.2.99"}); err == nil {
		t.Fatal("expected unconfigured source error")
	}
}

func TestResolveDifferentSubnetRequiresGateway(t *testing.T) {
	f := &fakeBackend{state: appState()}
	a := New(f, "/usr/local/sbin/change-ip")
	if _, err := a.Resolve(Options{Target: "198.51.100.20/24", Interface: "eth0"}); err == nil || !strings.Contains(err.Error(), "no gateway is configured") {
		t.Fatalf("expected gateway request, got %v", err)
	}
}

func TestResolveDifferentSubnetAcceptsExplicitGateway(t *testing.T) {
	f := &fakeBackend{state: appState()}
	a := New(f, "/usr/local/sbin/change-ip")
	p, err := a.Resolve(Options{Target: "198.51.100.20/24", Interface: "eth0", Gateway: "198.51.100.1"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Target.DefaultRoute.Gateway != netip.MustParseAddr("198.51.100.1") {
		t.Fatalf("gateway = %s", p.Target.DefaultRoute.Gateway)
	}
}

func TestResolveDifferentSubnetCanKeepCurrentGateway(t *testing.T) {
	f := &fakeBackend{state: appState()}
	a := New(f, "/usr/local/sbin/change-ip")
	p, err := a.Resolve(Options{Target: "198.51.100.20/24", Interface: "eth0", Gateway: "192.0.2.1"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Target.DefaultRoute.Gateway != f.state.DefaultRoute.Gateway || p.Target.DefaultRoute.Source != netip.MustParseAddr("198.51.100.20") {
		t.Fatalf("current gateway was not retained for the new source: %+v", p)
	}
}

type multiBackend struct {
	states map[string]network.State
	routes []network.Route
	rules  []network.Rule
}

func (f *multiBackend) Interfaces() ([]string, error) {
	names := make([]string, 0, len(f.states))
	for name := range f.states {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}
func (f *multiBackend) DefaultRoutes() ([]network.Route, error)     { return f.routes, nil }
func (f *multiBackend) Snapshot(name string) (network.State, error) { return f.states[name], nil }
func (f *multiBackend) RouteTo(_ netip.Addr, iface string) (network.RouteResult, error) {
	name := iface
	if name == "" {
		name = "eth0"
	}
	s := f.states[name]
	return network.RouteResult{Interface: name, Source: s.OutboundSource, Gateway: s.DefaultRoute.Gateway, Table: s.DefaultRoute.Table}, nil
}
func (f *multiBackend) AddAddress(string, netip.Prefix) error    { return nil }
func (f *multiBackend) DeleteAddress(string, netip.Prefix) error { return nil }
func (f *multiBackend) ReplaceRoute(network.Route) error         { return nil }
func (f *multiBackend) DeleteRoute(network.Route) error          { return nil }
func (f *multiBackend) Rules() ([]network.Rule, error) {
	return append([]network.Rule(nil), f.rules...), nil
}
func (f *multiBackend) AddRule(network.Rule) error    { return nil }
func (f *multiBackend) DeleteRule(network.Rule) error { return nil }

func TestResolveDefaultInterfaceSelectsItsAddressAndBetterMetric(t *testing.T) {
	eth0 := appState()
	eth1 := network.State{
		Interface:      "eth1",
		Addresses:      []network.Address{{Prefix: netip.MustParsePrefix("198.51.100.10/24")}},
		OutboundSource: netip.MustParseAddr("198.51.100.10"),
		DefaultRoute:   network.Route{Interface: "eth1", Gateway: netip.MustParseAddr("198.51.100.1"), Source: netip.MustParseAddr("198.51.100.10"), Table: 254, Metric: 200},
	}
	f := &multiBackend{states: map[string]network.State{"eth0": eth0, "eth1": eth1}, routes: []network.Route{eth0.DefaultRoute, eth1.DefaultRoute}}
	a := New(f, "/usr/local/sbin/change-ip")
	p, err := a.ResolveDefaultInterface(Options{Interface: "eth1"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Target.Interface != "eth1" || p.Target.OutboundSource != netip.MustParseAddr("198.51.100.10") || p.Target.DefaultRoute.Metric != 49 || !p.VerifyGlobal {
		t.Fatalf("unexpected interface plan: %+v", p)
	}
	if len(p.DisableInterfaces) != 1 || p.DisableInterfaces[0] != "eth0" {
		t.Fatalf("persistence units to disable=%v", p.DisableInterfaces)
	}
}

func TestResolveDefaultInterfaceDemotesCompetingMetricZeroRoute(t *testing.T) {
	eth0 := appState()
	eth0.DefaultRoute.Metric = 0
	eth1 := network.State{
		Interface:      "eth1",
		Addresses:      []network.Address{{Prefix: netip.MustParsePrefix("198.51.100.10/24")}},
		OutboundSource: netip.MustParseAddr("198.51.100.10"),
		DefaultRoute:   network.Route{Interface: "eth1", Gateway: netip.MustParseAddr("198.51.100.1"), Source: netip.MustParseAddr("198.51.100.10"), Table: 254, Metric: 200},
	}
	f := &multiBackend{states: map[string]network.State{"eth0": eth0, "eth1": eth1}, routes: []network.Route{eth0.DefaultRoute, eth1.DefaultRoute}}
	a := New(f, "/usr/local/sbin/change-ip")
	p, err := a.ResolveDefaultInterface(Options{Interface: "eth1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.RouteChanges) != 1 || p.RouteChanges[0].Before.Metric != 0 || p.RouteChanges[0].Target.Metric != 1 {
		t.Fatalf("route changes=%+v", p.RouteChanges)
	}
	if len(p.Target.ManagedRoutes) == 0 || p.Target.ManagedRoutes[0].Interface != "eth0" {
		t.Fatalf("managed routes=%+v", p.Target.ManagedRoutes)
	}
}

func TestResolveDefaultInterfaceBuildsMissingRouteAndSourcePolicy(t *testing.T) {
	eth0 := network.State{
		Interface:      "eth0",
		Addresses:      []network.Address{{Prefix: netip.MustParsePrefix("104.167.197.68/23")}},
		OutboundSource: netip.MustParseAddr("104.167.197.68"),
		DefaultRoute:   network.Route{Interface: "eth0", Gateway: netip.MustParseAddr("104.167.197.1"), Source: netip.MustParseAddr("104.167.197.68"), Table: 254, Metric: 100},
	}
	eth1 := network.State{
		Interface: "eth1",
		Addresses: []network.Address{{Prefix: netip.MustParsePrefix("104.167.197.74/24"), Dynamic: true}},
		Routes:    []network.Route{{Destination: netip.MustParsePrefix("104.167.197.0/24"), Interface: "eth1", Table: 254, Scope: network.ScopeLink}},
	}
	eth3 := network.State{
		Interface: "eth3",
		Addresses: []network.Address{{Prefix: netip.MustParsePrefix("104.167.197.120/24"), Dynamic: true}},
	}
	f := &multiBackend{states: map[string]network.State{"eth0": eth0, "eth1": eth1, "eth3": eth3}, routes: []network.Route{eth0.DefaultRoute}}
	a := New(f, "/usr/local/sbin/change-ip")
	p, err := a.ResolveDefaultInterface(Options{Interface: "eth1"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Target.DefaultRoute.Interface != "eth1" || p.Target.DefaultRoute.Gateway != netip.MustParseAddr("104.167.197.1") || p.Target.DefaultRoute.Source != netip.MustParseAddr("104.167.197.74") {
		t.Fatalf("default route=%+v", p.Target.DefaultRoute)
	}
	if p.Target.DefaultRoute.Metric != 99 || !p.VerifyGlobal {
		t.Fatalf("unexpected plan=%+v", p)
	}
	found74, found120 := false, false
	for _, rule := range p.RulesToAdd {
		if rule.Source == netip.MustParsePrefix("104.167.197.74/32") {
			if rule.Priority >= 32766 {
				t.Fatalf("source rule priority %d runs after the main table", rule.Priority)
			}
			found74 = true
		}
		if rule.Source == netip.MustParsePrefix("104.167.197.120/32") {
			found120 = true
		}
	}
	if !found74 || !found120 {
		t.Fatalf("source policies for provider interfaces missing: %+v", p.RulesToAdd)
	}
}

func TestDirectChangeOnInterfaceWithoutDefaultUsesActiveGateway(t *testing.T) {
	eth0 := network.State{
		Interface:      "eth0",
		Addresses:      []network.Address{{Prefix: netip.MustParsePrefix("104.167.197.68/23")}},
		OutboundSource: netip.MustParseAddr("104.167.197.68"),
		DefaultRoute:   network.Route{Interface: "eth0", Gateway: netip.MustParseAddr("104.167.197.1"), Source: netip.MustParseAddr("104.167.197.68"), Table: 254, Metric: 100},
	}
	eth1 := network.State{Interface: "eth1", Addresses: []network.Address{{Prefix: netip.MustParsePrefix("104.167.197.74/24"), Dynamic: true}}}
	f := &multiBackend{states: map[string]network.State{"eth0": eth0, "eth1": eth1}, routes: []network.Route{eth0.DefaultRoute}}
	a := New(f, "/usr/local/sbin/change-ip")
	p, err := a.Resolve(Options{Interface: "eth1", Target: "104.167.197.74/24"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Target.DefaultRoute.Interface != "eth1" || p.Target.DefaultRoute.Gateway != netip.MustParseAddr("104.167.197.1") || !p.VerifyGlobal {
		t.Fatalf("direct switch plan=%+v", p)
	}
}

func TestResolveDefaultInterfaceReusesExistingSourcePolicy(t *testing.T) {
	eth0 := network.State{
		Interface:      "eth0",
		Addresses:      []network.Address{{Prefix: netip.MustParsePrefix("104.167.197.68/23")}},
		OutboundSource: netip.MustParseAddr("104.167.197.68"),
		DefaultRoute:   network.Route{Interface: "eth0", Gateway: netip.MustParseAddr("104.167.197.1"), Source: netip.MustParseAddr("104.167.197.68"), Table: 254, Metric: 100},
	}
	manualRule := network.Rule{Source: netip.MustParsePrefix("104.167.197.74/32"), Table: 1074, Priority: 1074}
	eth1 := network.State{
		Interface:    "eth1",
		Addresses:    []network.Address{{Prefix: netip.MustParsePrefix("104.167.197.74/24"), Dynamic: true}},
		DefaultRoute: network.Route{Gateway: netip.MustParseAddr("104.167.197.1"), Source: netip.MustParseAddr("104.167.197.74"), Interface: "eth1", Table: 1074},
		Routes: []network.Route{
			{Destination: netip.MustParsePrefix("104.167.197.0/24"), Source: netip.MustParseAddr("104.167.197.74"), Interface: "eth1", Table: 1074, Scope: network.ScopeLink},
			{Gateway: netip.MustParseAddr("104.167.197.1"), Source: netip.MustParseAddr("104.167.197.74"), Interface: "eth1", Table: 1074},
		},
	}
	f := &multiBackend{states: map[string]network.State{"eth0": eth0, "eth1": eth1}, routes: []network.Route{eth0.DefaultRoute}, rules: []network.Rule{manualRule}}
	a := New(f, "/usr/local/sbin/change-ip")
	p, err := a.ResolveDefaultInterface(Options{Interface: "eth1"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Target.DefaultRoute.Table != 254 || p.Target.DefaultRoute.Interface != "eth1" {
		t.Fatalf("manual policy route was mistaken for the main route: %+v", p.Target.DefaultRoute)
	}
	for _, rule := range p.RulesToAdd {
		if rule.Source == manualRule.Source {
			t.Fatalf("existing source rule was duplicated: %+v", p.RulesToAdd)
		}
	}
	found := false
	for _, rule := range p.Target.ManagedRules {
		if rule == manualRule {
			found = true
		}
	}
	if !found {
		t.Fatalf("manual rule not preserved: %+v", p.Target.ManagedRules)
	}
}

func TestResolveRejectsAddressOnTwoInterfaces(t *testing.T) {
	eth0 := appState()
	eth0.Addresses = append(eth0.Addresses, network.Address{Prefix: netip.MustParsePrefix("198.51.100.10/32")})
	eth1 := network.State{Interface: "eth1", Addresses: []network.Address{{Prefix: netip.MustParsePrefix("198.51.100.10/24")}}}
	f := &multiBackend{states: map[string]network.State{"eth0": eth0, "eth1": eth1}, routes: []network.Route{eth0.DefaultRoute}}
	a := New(f, "/usr/local/sbin/change-ip")
	_, err := a.ResolveDefaultInterface(Options{Interface: "eth1", Gateway: "198.51.100.1"})
	if err == nil || !strings.Contains(err.Error(), "more than one interface") {
		t.Fatalf("duplicate address error=%v", err)
	}
}

func TestDefaultBackupRootUsesInvokingUserHomeFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SUDO_USER", "change-ip-user-that-does-not-exist")
	if got, want := defaultBackupRoot(), filepath.Join(home, ".local", "state", "change-ip", "backups"); got != want {
		t.Fatalf("backup root=%q want %q", got, want)
	}
}

func TestResolveRemoveAddress(t *testing.T) {
	state := appState()
	state.Addresses[1].Secondary = true
	application := New(&fakeBackend{state: state}, "/usr/local/bin/change-ip")
	p, err := application.ResolveRemoveAddress(Options{Interface: "eth0", Target: "192.0.2.20"})
	if err != nil {
		t.Fatal(err)
	}
	if p.AddressToRemove == nil || *p.AddressToRemove != state.Addresses[1].Prefix ||
		len(p.Target.Addresses) != 1 || p.Target.DefaultRoute != state.DefaultRoute {
		t.Fatalf("unexpected removal plan: %+v", p)
	}
	for _, spec := range []string{"192.0.2.10", "192.0.2.20/32", "192.0.2.99"} {
		if _, err := application.ResolveRemoveAddress(Options{Interface: "eth0", Target: spec}); err == nil {
			t.Errorf("accepted removal of %s", spec)
		}
	}
}

func TestRemoveFromProfileKeepsUnrelatedAddressesAndPolicy(t *testing.T) {
	state := appState()
	removed := state.Addresses[1].Prefix.Addr()
	kept := state.OutboundSource
	state.ManagedRules = []network.Rule{
		{Source: netip.PrefixFrom(removed, 32), Table: 10001},
		{Source: netip.PrefixFrom(kept, 32), Table: 10002},
	}
	state.ManagedRoutes = []network.Route{
		{Interface: state.Interface, Source: removed, Table: 10001},
		{Interface: state.Interface, Source: kept, Table: 10002},
	}
	remote := state
	remote.Interface = "eth1"
	remote.Addresses = nil
	remote.ManagedRoutes = slices.Clone(state.ManagedRoutes)
	remote.ManagedRules = slices.Clone(state.ManagedRules)
	if !removeFromProfile(&remote, state.Interface, removed) || len(remote.ManagedRoutes) != 1 ||
		len(remote.ManagedRules) != 1 || remote.ManagedRules[0].Source.Addr() != kept {
		t.Fatalf("unexpected remote profile: %+v", remote)
	}
	if !removeFromProfile(&state, state.Interface, removed) || len(state.Addresses) != 1 ||
		state.Addresses[0].Prefix.Addr() != kept || state.DefaultRoute.Source != kept {
		t.Fatalf("unexpected local profile: %+v", state)
	}
}
