package app

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"

	"github.com/ReeA11/change-ip/internal/backup"
	"github.com/ReeA11/change-ip/internal/network"
	"github.com/ReeA11/change-ip/internal/persist"
	"github.com/ReeA11/change-ip/internal/transaction"
)

func (a *Application) ResolveRemoveAddress(o Options) (transaction.Plan, error) {
	iface, err := a.interfaceFor(o.Interface)
	if err != nil {
		return transaction.Plan{}, err
	}
	before, err := a.Net.Snapshot(iface)
	if err != nil {
		return transaction.Plan{}, err
	}
	prefix, known, err := parseTarget(o.Target, o.Prefix)
	if err != nil {
		return transaction.Plan{}, err
	}
	ip := prefix.Addr()
	address, ok := network.HasAddress(before, ip)
	if !ok || (known && address.Prefix != prefix) {
		return transaction.Plan{}, fmt.Errorf("address %s is not configured on %s", o.Target, iface)
	}
	if ip == before.OutboundSource || ip == before.DefaultRoute.Source {
		return transaction.Plan{}, fmt.Errorf("%s is the outbound IPv4 on %s; select another source first", ip, iface)
	}
	if address.Dynamic {
		return transaction.Plan{}, fmt.Errorf("%s is dynamically configured; remove it from its network manager", ip)
	}

	target := before
	target.Addresses = slices.DeleteFunc(slices.Clone(before.Addresses), func(other network.Address) bool {
		return other.Prefix == address.Prefix
	})
	// Linux can delete secondary addresses along with their subnet's primary.
	for _, other := range target.Addresses {
		if !address.Secondary && other.Secondary && other.Prefix.Masked() == address.Prefix.Masked() {
			return transaction.Plan{}, fmt.Errorf("removing %s could also remove secondary address %s", address.Prefix, other.Prefix)
		}
	}
	plan := transaction.Plan{Before: before, Target: target, AddressToRemove: &address.Prefix}
	for _, route := range before.Routes {
		if route.Source == ip {
			if route.IsDefault() && route.Table == 254 {
				return transaction.Plan{}, fmt.Errorf("%s is the preferred source of a default route", ip)
			}
			plan.RoutesToRemove = append(plan.RoutesToRemove, route)
		}
	}
	if _, owner, found, err := a.addressOwner(ip, iface); err != nil {
		return transaction.Plan{}, err
	} else if found {
		return transaction.Plan{}, fmt.Errorf("%s is also configured on %s", ip, owner)
	}
	return plan, nil
}

func (a *Application) RemoveAddress(o Options, signals <-chan os.Signal) (string, error) {
	plan, err := a.ResolveRemoveAddress(o)
	if err != nil {
		return "", err
	}
	return a.applyPlan(o, plan, signals)
}

// Profiles for other interfaces can contain source routes for this address.
func removalProfiles(ps *persist.Systemd, iface string, ip netip.Addr) (map[string]persist.Config, []backup.FileSnapshot, error) {
	paths, err := filepath.Glob(filepath.Join(ps.ConfigDir, "apply-*.json"))
	if err != nil {
		return nil, nil, err
	}
	profiles := make(map[string]persist.Config)
	var files []backup.FileSnapshot
	for _, path := range paths {
		cfg, err := persist.Load(path)
		if err != nil {
			return nil, nil, fmt.Errorf("read saved profile %s: %w", path, err)
		}
		if cfg.State.DefaultRoute.Source == ip || cfg.State.OutboundSource == ip ||
			(cfg.State.GatewayHostRoute != nil && cfg.State.GatewayHostRoute.Source == ip) {
			return nil, nil, fmt.Errorf("%s is required by saved profile %s; update that profile first", ip, path)
		}
		if !removeFromProfile(&cfg.State, iface, ip) {
			continue
		}
		file, err := backup.Capture(path)
		if err != nil {
			return nil, nil, err
		}
		profiles[path] = cfg
		files = append(files, file)
	}
	return profiles, files, nil
}

func removeFromProfile(state *network.State, iface string, ip netip.Addr) bool {
	before := len(state.Addresses) + len(state.Routes) + len(state.ManagedRoutes) + len(state.ManagedRules)
	if state.Interface == iface {
		state.Addresses = slices.DeleteFunc(state.Addresses, func(address network.Address) bool {
			return address.Prefix.Addr() == ip
		})
	}
	usesSource := func(route network.Route) bool { return route.Interface == iface && route.Source == ip }
	state.Routes = slices.DeleteFunc(state.Routes, usesSource)
	state.ManagedRoutes = slices.DeleteFunc(state.ManagedRoutes, usesSource)
	state.ManagedRules = slices.DeleteFunc(state.ManagedRules, func(rule network.Rule) bool {
		return rule.Source == netip.PrefixFrom(ip, 32)
	})
	return before != len(state.Addresses)+len(state.Routes)+len(state.ManagedRoutes)+len(state.ManagedRules)
}
