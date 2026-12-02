package app

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ReeA11/change-ip/internal/backup"
	"github.com/ReeA11/change-ip/internal/config"
	"github.com/ReeA11/change-ip/internal/diagnostics"
	"github.com/ReeA11/change-ip/internal/network"
	"github.com/ReeA11/change-ip/internal/persist"
	"github.com/ReeA11/change-ip/internal/transaction"
)

type Options struct {
	Target, Prefix, Gateway, Interface, Profile    string
	Targets                                        []string
	DryRun, RuntimeOnly, Yes, CheckEgress, Verbose bool
	Progress                                       func(string)
}

const (
	ProgressAddress     = "address"
	ProgressGateway     = "gateway-route"
	ProgressDefault     = "default-route"
	ProgressPersistence = "persistence"
	ProgressVerify      = "verification"
)

func progress(o Options, stage string) {
	if o.Progress != nil {
		o.Progress(stage)
	}
}

type Application struct {
	Net        network.Backend
	Binary     string
	Out, Err   io.Writer
	BackupRoot string
}

func New(n network.Backend, binary string) *Application {
	return &Application{Net: n, Binary: binary, Out: os.Stdout, Err: os.Stderr, BackupRoot: defaultBackupRoot()}
}

func defaultBackupRoot() string {
	home, _ := os.UserHomeDir()
	if sudoUser := os.Getenv("SUDO_USER"); sudoUser != "" && sudoUser != "root" {
		if account, err := user.Lookup(sudoUser); err == nil && account.HomeDir != "" {
			home = account.HomeDir
		}
	}
	if home == "" {
		home = "/root"
	}
	return filepath.Join(home, ".local", "state", "change-ip", "backups")
}

func (a *Application) interfaceFor(explicit string) (string, error) {
	if explicit != "" {
		if explicit == "lo" {
			return "", fmt.Errorf("refusing loopback interface")
		}
		if e := persist.ValidateInterface(explicit); e != nil {
			return "", e
		}
		// An explicitly selected provider interface may not have a default
		// route yet. Selecting it is precisely what will create that route.
		return explicit, nil
	} else if routed, e := a.Net.RouteTo(netip.MustParseAddr("1.1.1.1"), ""); e == nil && network.InterfaceAllowed(routed.Interface) {
		return routed.Interface, nil
	}
	routes, e := a.Net.DefaultRoutes()
	if e != nil {
		return "", e
	}
	r, e := network.SelectDefault(routes, explicit)
	if e != nil {
		return "", e
	}
	return r.Interface, nil
}
func parseTarget(spec, prefix string) (netip.Prefix, bool, error) {
	if strings.Contains(spec, "/") {
		p, e := netip.ParsePrefix(spec)
		if e != nil || !p.Addr().Is4() || p.Bits() < 1 || !config.UsableIPv4(p.Addr()) {
			return netip.Prefix{}, false, fmt.Errorf("invalid or unusable IPv4 prefix %q", spec)
		}
		if prefix != "" && prefix != fmt.Sprint(p.Bits()) {
			return netip.Prefix{}, false, fmt.Errorf("conflicting prefix lengths")
		}
		return netip.PrefixFrom(p.Addr(), p.Bits()), true, nil
	}
	ip, e := netip.ParseAddr(spec)
	if e != nil || !config.UsableIPv4(ip) {
		return netip.Prefix{}, false, fmt.Errorf("invalid or unusable IPv4 %q", spec)
	}
	if prefix == "" {
		return netip.PrefixFrom(ip, 32), false, nil
	}
	p, e := netip.ParsePrefix(spec + "/" + strings.TrimPrefix(prefix, "/"))
	if e != nil || p.Bits() < 1 {
		return netip.Prefix{}, false, fmt.Errorf("invalid IPv4 prefix %q", prefix)
	}
	return netip.PrefixFrom(ip, p.Bits()), true, nil
}
func (a *Application) Resolve(o Options) (transaction.Plan, error) {
	iface, e := a.interfaceFor(o.Interface)
	if e != nil {
		return transaction.Plan{}, e
	}
	before, e := a.Net.Snapshot(iface)
	if e != nil {
		return transaction.Plan{}, e
	}
	target, prefixKnown, e := parseTarget(o.Target, o.Prefix)
	if e != nil {
		return transaction.Plan{}, e
	}
	var profileEntry config.ProfileEntry
	var profileFound bool
	if o.Profile != "" {
		entries, profileErr := config.LoadProfile(o.Profile)
		if profileErr != nil && !os.IsNotExist(profileErr) {
			return transaction.Plan{}, profileErr
		}
		profileEntry, profileFound = entries[target.Addr()]
		if profileFound && o.Gateway == "" && profileEntry.Gateway.IsValid() {
			o.Gateway = profileEntry.Gateway.String()
		}
	}
	gatewayProvided := strings.TrimSpace(o.Gateway) != ""
	if prefixKnown && profileFound && profileEntry.Prefix.Bits() != target.Bits() {
		return transaction.Plan{}, fmt.Errorf("requested /%d conflicts with profile /%d for %s", target.Bits(), profileEntry.Prefix.Bits(), target.Addr())
	}
	if !prefixKnown {
		if profileFound {
			target = profileEntry.Prefix
			prefixKnown = true
		} else if old, ok := network.HasAddress(before, target.Addr()); ok {
			target = old.Prefix
			prefixKnown = true
		} else if other, owner, ok, ownerErr := a.addressOwner(target.Addr(), iface); ownerErr != nil {
			return transaction.Plan{}, ownerErr
		} else if ok {
			return transaction.Plan{}, fmt.Errorf("IP %s is already configured on %s; choose that connection instead of adding it to %s", other.Prefix.Addr(), owner, iface)
		}
		if !prefixKnown {
			return transaction.Plan{}, fmt.Errorf("prefix required for new IP %s; it is never guessed", target.Addr())
		}
	}
	gw := before.DefaultRoute.Gateway
	requireGateway := false
	if !gatewayProvided {
		if current, ok := network.HasAddress(before, before.OutboundSource); ok && !sameSubnet(current.Prefix, target) {
			gw = netip.Addr{}
			requireGateway = true
		}
	}
	active, defaultRoutes, e := a.activeDefaultRoute()
	if e != nil {
		return transaction.Plan{}, e
	}
	if o.Gateway != "" {
		gw, e = netip.ParseAddr(o.Gateway)
		if e != nil || !config.UsableIPv4(gw) {
			return transaction.Plan{}, fmt.Errorf("invalid gateway %q", o.Gateway)
		}
	} else if !gw.IsValid() && !requireGateway {
		if target.Bits() < 32 && target.Contains(active.Gateway) {
			gw = active.Gateway
		} else {
			for _, address := range before.Addresses {
				if address.Prefix.Bits() < 32 && address.Prefix.Contains(active.Gateway) {
					gw = active.Gateway
					break
				}
			}
		}
	}
	if !gw.IsValid() {
		return transaction.Plan{}, fmt.Errorf("no gateway is configured for %s; provide the gateway shown by your provider", iface)
	}
	planningBefore := before
	if planningBefore.DefaultRoute.Interface == "" || planningBefore.DefaultRoute.Table != active.Table {
		planningBefore.DefaultRoute = network.Route{}
		planningBefore.GatewayHostRoute = nil
	}
	plan, err := transaction.BuildPlan(planningBefore, target, gw)
	if err != nil {
		return transaction.Plan{}, err
	}
	if active.Interface != iface || planningBefore.DefaultRoute.Interface == "" {
		prepareDefaultSwitch(&plan, active, defaultRoutes)
	}
	fallbackGateway := gw
	if active.Gateway.IsValid() {
		fallbackGateway = active.Gateway
	}
	if err = a.attachSourcePolicies(&plan, fallbackGateway); err != nil {
		return transaction.Plan{}, err
	}
	return plan, nil
}

func sameSubnet(a, b netip.Prefix) bool {
	return a.Contains(b.Addr()) && b.Contains(a.Addr())
}

func (a *Application) ResolveAddAddresses(o Options) (transaction.Plan, error) {
	iface, err := a.interfaceFor(o.Interface)
	if err != nil {
		return transaction.Plan{}, err
	}
	before, err := a.Net.Snapshot(iface)
	if err != nil {
		return transaction.Plan{}, err
	}
	specs := o.Targets
	if len(specs) == 0 && strings.TrimSpace(o.Target) != "" {
		specs = strings.Fields(o.Target)
	}
	prefixes := make([]netip.Prefix, 0, len(specs))
	for _, spec := range specs {
		prefix, known, parseErr := parseTarget(strings.TrimSpace(spec), o.Prefix)
		if parseErr != nil {
			return transaction.Plan{}, parseErr
		}
		if !known {
			if existing, ok := network.HasAddress(before, prefix.Addr()); ok {
				prefix = existing.Prefix
			} else {
				return transaction.Plan{}, fmt.Errorf("prefix required for new IP %s; it is never guessed", prefix.Addr())
			}
		}
		prefixes = append(prefixes, prefix)
	}
	plan, err := transaction.BuildAddressPlan(before, prefixes)
	if err != nil {
		return transaction.Plan{}, err
	}
	if err = a.validateAddressOwnership(plan.Target); err != nil {
		return transaction.Plan{}, err
	}
	return plan, nil
}

func (a *Application) ResolveGateway(o Options) (transaction.Plan, error) {
	iface, err := a.interfaceFor(o.Interface)
	if err != nil {
		return transaction.Plan{}, err
	}
	before, err := a.Net.Snapshot(iface)
	if err != nil {
		return transaction.Plan{}, err
	}
	if strings.TrimSpace(o.Gateway) == "" {
		return transaction.Plan{}, fmt.Errorf("gateway is required")
	}
	gateway, err := netip.ParseAddr(strings.TrimSpace(o.Gateway))
	if err != nil || !config.UsableIPv4(gateway) {
		return transaction.Plan{}, fmt.Errorf("invalid gateway %q", o.Gateway)
	}
	address, err := preferredInterfaceAddress(before, strings.TrimSpace(o.Target))
	if err != nil {
		return transaction.Plan{}, err
	}
	plan, err := transaction.BuildPlan(before, address, gateway)
	if err != nil {
		return transaction.Plan{}, err
	}
	if err = a.attachSourcePolicies(&plan, gateway); err != nil {
		return transaction.Plan{}, err
	}
	return plan, nil
}

func preferredInterfaceAddress(state network.State, explicit string) (netip.Prefix, error) {
	if explicit != "" {
		addr, err := netip.ParseAddr(explicit)
		if err != nil || !addr.Is4() {
			return netip.Prefix{}, fmt.Errorf("invalid source IPv4 %q", explicit)
		}
		if configured, ok := network.HasAddress(state, addr); ok {
			return configured.Prefix, nil
		}
		return netip.Prefix{}, fmt.Errorf("source IPv4 %s is not configured on %s", addr, state.Interface)
	}
	for _, candidate := range []netip.Addr{state.DefaultRoute.Source, state.OutboundSource} {
		if candidate.IsValid() {
			if configured, ok := network.HasAddress(state, candidate); ok {
				return configured.Prefix, nil
			}
		}
	}
	for _, address := range state.Addresses {
		if !address.Dynamic && config.UsableIPv4(address.Prefix.Addr()) {
			return address.Prefix, nil
		}
	}
	for _, address := range state.Addresses {
		if config.UsableIPv4(address.Prefix.Addr()) {
			return address.Prefix, nil
		}
	}
	return netip.Prefix{}, fmt.Errorf("no usable IPv4 address on %s", state.Interface)
}

func (a *Application) ResolveDefaultInterface(o Options) (transaction.Plan, error) {
	if strings.TrimSpace(o.Interface) == "" {
		return transaction.Plan{}, fmt.Errorf("interface is required")
	}
	iface, err := a.interfaceFor(o.Interface)
	if err != nil {
		return transaction.Plan{}, err
	}
	before, err := a.Net.Snapshot(iface)
	if err != nil {
		return transaction.Plan{}, err
	}
	prefix, err := preferredInterfaceAddress(before, strings.TrimSpace(o.Target))
	if err != nil {
		return transaction.Plan{}, err
	}
	active, routes, err := a.activeDefaultRoute()
	if err != nil {
		return transaction.Plan{}, err
	}
	gateway := before.DefaultRoute.Gateway
	if o.Gateway != "" {
		gateway, err = netip.ParseAddr(strings.TrimSpace(o.Gateway))
		if err != nil || !config.UsableIPv4(gateway) {
			return transaction.Plan{}, fmt.Errorf("invalid gateway %q", o.Gateway)
		}
	} else if !gateway.IsValid() && active.Gateway.IsValid() {
		for _, address := range before.Addresses {
			if address.Prefix.Bits() < 32 && address.Prefix.Contains(active.Gateway) {
				gateway = active.Gateway
				break
			}
		}
	}
	if !gateway.IsValid() {
		return transaction.Plan{}, fmt.Errorf("no gateway is configured for %s; enter the gateway shown by your provider", iface)
	}
	planningBefore := before
	if planningBefore.DefaultRoute.Interface == "" || planningBefore.DefaultRoute.Table != active.Table {
		planningBefore.DefaultRoute = network.Route{}
		planningBefore.GatewayHostRoute = nil
	}
	plan, err := transaction.BuildPlan(planningBefore, prefix, gateway)
	if err != nil {
		return transaction.Plan{}, err
	}
	prepareDefaultSwitch(&plan, active, routes)
	fallbackGateway := active.Gateway
	if !fallbackGateway.IsValid() {
		fallbackGateway = gateway
	}
	if err = a.attachSourcePolicies(&plan, fallbackGateway); err != nil {
		return transaction.Plan{}, err
	}
	return plan, nil
}
func printPlan(out io.Writer, p transaction.Plan, runtimeOnly bool) {
	if p.AddressToRemove != nil {
		fmt.Fprintf(out, "\nChangeIP plan\n  Connection : %s\n  Remove IP   : %s\n  Outbound IP : %s\n  Update ChangeIP profiles: %t\n\n", p.Before.Interface, p.AddressToRemove, p.Before.OutboundSource, !runtimeOnly)
		return
	}
	if !p.ReplaceDefault {
		fmt.Fprintf(out, "\nChangeIP plan\n  Connection : %s\n  Outbound IP: %s (unchanged)\n  Add IPs    :", p.Before.Interface, p.Before.OutboundSource)
		for _, prefix := range p.AddedAddresses() {
			fmt.Fprintf(out, " %s", prefix)
		}
		fmt.Fprintf(out, "\n  Persist   : %t\n\n", !runtimeOnly)
		return
	}
	previous := p.Before.OutboundSource.String()
	if !p.Before.OutboundSource.IsValid() {
		previous = "current connection"
	}
	fmt.Fprintf(out, "\nChangeIP plan\n  Connection : %s\n  Current IP : %s\n  New IP     : %s\n  Gateway    : %s\n  Add IP     : %t\n  Keep IPs reachable: %t\n  Save after reboot : %t\n\n", p.Target.Interface, previous, p.Target.OutboundSource, p.Target.DefaultRoute.Gateway, p.AddressToAdd != nil, len(p.Target.ManagedRules) > 0, !runtimeOnly)
	if p.Before.DefaultRoute.Interface != "" && p.Before.DefaultRoute.Gateway != p.Target.DefaultRoute.Gateway {
		fmt.Fprintln(out, "[WARNING] Gateway changes; a wrong provider gateway can disconnect the server.")
	}
}
func confirm(in io.Reader, out io.Writer) bool {
	fmt.Fprint(out, "Apply network change? [y/N] ")
	s := bufio.NewScanner(in)
	return s.Scan() && (s.Text() == "y" || s.Text() == "Y")
}
func systemdAvailable() bool {
	_, e := os.Stat("/run/systemd/system")
	if e != nil {
		return false
	}
	_, e = exec.LookPath("systemctl")
	return e == nil
}

func unitEnabled(path string) bool {
	return exec.Command("systemctl", "is-enabled", filepath.Base(path)).Run() == nil
}

func restoreUnitState(unitPath string, wasEnabled bool) error {
	if err := exec.Command("systemctl", "daemon-reload").Run(); err != nil {
		return err
	}
	action := "disable"
	if wasEnabled {
		action = "reenable"
	}
	cmd := exec.Command("systemctl", action, filepath.Base(unitPath))
	if err := cmd.Run(); err != nil && wasEnabled {
		return err
	}
	return nil
}

func disableUnit(unitPath string) error {
	if err := exec.Command("systemctl", "daemon-reload").Run(); err != nil {
		return err
	}
	if err := exec.Command("systemctl", "disable", filepath.Base(unitPath)).Run(); err != nil {
		return err
	}
	return nil
}

func (a *Application) Apply(o Options, signals <-chan os.Signal) (backupDir string, err error) {
	p, e := a.Resolve(o)
	if e != nil {
		return "", e
	}
	return a.applyPlan(o, p, signals)
}

func (a *Application) AddAddresses(o Options, signals <-chan os.Signal) (backupDir string, err error) {
	p, e := a.ResolveAddAddresses(o)
	if e != nil {
		return "", e
	}
	return a.applyPlan(o, p, signals)
}

func (a *Application) ChangeGateway(o Options, signals <-chan os.Signal) (backupDir string, err error) {
	p, e := a.ResolveGateway(o)
	if e != nil {
		return "", e
	}
	return a.applyPlan(o, p, signals)
}

func (a *Application) ChangeDefaultInterface(o Options, signals <-chan os.Signal) (backupDir string, err error) {
	p, e := a.ResolveDefaultInterface(o)
	if e != nil {
		return "", e
	}
	return a.applyPlan(o, p, signals)
}

func (a *Application) applyPlan(o Options, p transaction.Plan, signals <-chan os.Signal) (backupDir string, err error) {
	var e error
	printPlan(a.Out, p, o.RuntimeOnly)
	if o.DryRun {
		fmt.Fprintln(a.Out, "[OK] Dry-run complete; no changes applied.")
		return "", nil
	}
	if os.Geteuid() != 0 {
		return "", fmt.Errorf("run as root")
	}
	if !o.Yes && !confirm(os.Stdin, a.Out) {
		return "", fmt.Errorf("aborted by user")
	}
	if !o.RuntimeOnly && !systemdAvailable() {
		return "", fmt.Errorf("active systemd is required; use --runtime-only for a temporary change")
	}
	tx := &transaction.Transaction{Backend: a.Net, Plan: p}
	var manifest backup.Manifest
	var manifestPath string
	var ps *persist.Systemd
	var otherUnits []backup.UnitState
	var removalConfigs map[string]persist.Config
	rollback := func(cause error) error {
		var all []error
		all = append(all, cause)
		if manifest.PersistenceChanged {
			if e := backup.RestoreFiles(manifest.Files); e != nil {
				all = append(all, fmt.Errorf("rollback persistence: %w", e))
			}
			if manifest.AddressRemoved == nil && len(manifest.Files) > 1 {
				_ = restoreUnitState(manifest.Files[1].Path, manifest.UnitWasEnabled)
			}
			for _, unit := range manifest.OtherUnits {
				if unit.WasEnabled {
					_ = restoreUnitState(unit.Path, true)
				}
			}
		}
		if e := tx.Rollback(); e != nil {
			all = append(all, e)
		}
		if manifestPath != "" && (p.AddressToRemove == nil || len(all) == 1) {
			manifest.Status = "rolled_back"
			_ = backup.Write(manifestPath, manifest)
		}
		return errors.Join(all...)
	}
	if !o.RuntimeOnly {
		ps = persist.NewSystemd(a.Binary)
		var files []backup.FileSnapshot
		var wasEnabled bool
		if p.AddressToRemove != nil {
			removalConfigs, files, e = removalProfiles(ps, p.Before.Interface, p.AddressToRemove.Addr())
			if e != nil {
				return "", e
			}
		} else {
			cfg, unit, e := ps.Paths(p.Before.Interface)
			if e != nil {
				return "", e
			}
			if e = protectSavedAddresses(cfg, p.Target); e != nil {
				return "", e
			}
			f1, e := backup.Capture(cfg)
			if e != nil {
				return "", e
			}
			f2, e := backup.Capture(unit)
			if e != nil {
				return "", e
			}
			files = []backup.FileSnapshot{f1, f2}
			wasEnabled = unitEnabled(unit)
			for _, otherInterface := range p.DisableInterfaces {
				_, otherUnit, pathErr := ps.Paths(otherInterface)
				if pathErr != nil {
					return "", pathErr
				}
				otherUnits = append(otherUnits, backup.UnitState{Path: otherUnit, WasEnabled: unitEnabled(otherUnit)})
			}
		}
		if e = os.MkdirAll(a.BackupRoot, 0700); e != nil {
			return "", fmt.Errorf("create backup directory: %w", e)
		}
		backupDir, e = os.MkdirTemp(a.BackupRoot, "change-ip-backup.")
		if e != nil {
			return "", fmt.Errorf("create backup: %w", e)
		}
		manifestPath = filepath.Join(backupDir, "manifest.json")
		manifest = backup.Manifest{Created: time.Now().UTC(), Status: "pending", Interface: p.Before.Interface, Before: p.Before, Target: p.Target, AddressAdded: len(p.AddedAddresses()) > 0, AddressesAdded: p.AddedAddresses(), HostRouteAdded: p.HostRouteToAdd != nil, RouteChanges: append([]network.RouteChange(nil), p.RouteChanges...), RoutesAdded: append([]network.Route(nil), p.RoutesToAdd...), RulesAdded: append([]network.Rule(nil), p.RulesToAdd...), PersistenceChanged: true, UnitWasEnabled: wasEnabled, OtherUnits: otherUnits, Files: files, AddressRemoved: p.AddressToRemove, RoutesRemoved: p.RoutesToRemove}
		if e = backup.Write(manifestPath, manifest); e != nil {
			return "", e
		}
	}
	checkSignal := func() error {
		if signals == nil {
			return nil
		}
		select {
		case sig := <-signals:
			return fmt.Errorf("interrupted by %s", sig)
		default:
			return nil
		}
	}
	if signalErr := checkSignal(); signalErr != nil {
		return backupDir, rollback(signalErr)
	}
	if e = tx.Apply(); e != nil {
		if manifestPath != "" {
			manifest.Status = "rolled_back"
			_ = backup.Write(manifestPath, manifest)
		}
		return backupDir, e
	}
	if p.AddressToRemove != nil || len(p.AddedAddresses()) > 0 {
		progress(o, ProgressAddress)
	}
	if p.HostRouteToAdd != nil {
		progress(o, ProgressGateway)
	}
	if p.ReplaceDefault {
		progress(o, ProgressDefault)
	}
	if signalErr := checkSignal(); signalErr != nil {
		return backupDir, rollback(signalErr)
	}
	manifest.AddressAdded = tx.AddressAdded
	manifest.AddressesAdded = append([]netip.Prefix(nil), tx.AddressesAdded...)
	manifest.HostRouteAdded = tx.HostRouteAdded
	manifest.RoutesAdded = append([]network.Route(nil), p.RoutesToAdd[:tx.RoutesAdded]...)
	manifest.RulesAdded = append([]network.Rule(nil), p.RulesToAdd[:tx.RulesAdded]...)
	if !o.RuntimeOnly {
		if p.AddressToRemove != nil {
			for _, file := range manifest.Files {
				if e = persist.WriteConfig(file.Path, removalConfigs[file.Path]); e != nil {
					return backupDir, rollback(fmt.Errorf("write persistence: %w", e))
				}
			}
		} else {
			_, unit, e := ps.Write(p.Target)
			if e != nil {
				return backupDir, rollback(fmt.Errorf("write persistence: %w", e))
			}
			manifest.PersistenceChanged = true
			if e = backup.Write(manifestPath, manifest); e != nil {
				return backupDir, rollback(e)
			}
			if e = ps.Enable(unit); e != nil {
				return backupDir, rollback(e)
			}
			for _, otherUnit := range otherUnits {
				if otherUnit.WasEnabled {
					if e = disableUnit(otherUnit.Path); e != nil {
						return backupDir, rollback(fmt.Errorf("disable previous persistence unit: %w", e))
					}
				}
			}
		}
		progress(o, ProgressPersistence)
		if signalErr := checkSignal(); signalErr != nil {
			return backupDir, rollback(signalErr)
		}
	}
	if e = tx.Verify(); e != nil {
		return backupDir, rollback(fmt.Errorf("verification failed: %w", e))
	}
	progress(o, ProgressVerify)
	if o.CheckEgress {
		a.checkEgress(p.Target.OutboundSource, p.Target.Interface)
	}
	if signalErr := checkSignal(); signalErr != nil {
		return backupDir, rollback(signalErr)
	}
	if manifestPath != "" {
		manifest.Status = "committed"
		if e = backup.Write(manifestPath, manifest); e != nil {
			return backupDir, rollback(fmt.Errorf("commit transaction metadata: %w", e))
		}
	}
	tx.Committed = true
	if p.ReplaceDefault {
		fmt.Fprintf(a.Out, "[OK] Outbound source is %s\n", p.Target.OutboundSource)
	} else if p.AddressToRemove != nil {
		fmt.Fprintf(a.Out, "[OK] IPv4 address %s removed from %s\n", p.AddressToRemove, p.Before.Interface)
	} else {
		fmt.Fprintf(a.Out, "[OK] IPv4 addresses added; outbound source remains %s\n", p.Target.OutboundSource)
	}
	if backupDir != "" {
		fmt.Fprintf(a.Out, "Backup: %s\n", backupDir)
	}
	return backupDir, nil
}

func protectSavedAddresses(path string, target network.State) error {
	saved, err := persist.Load(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read saved state before replacing it: %w", err)
	}
	present := make(map[netip.Prefix]bool, len(target.Addresses))
	for _, address := range target.Addresses {
		present[address.Prefix] = true
	}
	var missing []string
	for _, address := range saved.State.Addresses {
		if address.Dynamic && address.Prefix.Addr() != saved.State.OutboundSource {
			continue
		}
		if !present[address.Prefix] {
			missing = append(missing, address.Prefix.String())
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("refusing to replace saved state while persisted addresses are missing from runtime: %s; restore the saved profile first", strings.Join(missing, ", "))
	}
	return nil
}

func (a *Application) checkEgress(source netip.Addr, iface string) {
	if r, e := a.Net.RouteTo(netip.MustParseAddr("8.8.8.8"), iface); e != nil {
		fmt.Fprintf(a.Err, "[WARNING] route to 8.8.8.8: %v\n", e)
	} else {
		fmt.Fprintf(a.Out, "[OK] route to 8.8.8.8 uses %s src %s\n", r.Interface, r.Source)
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second, LocalAddr: &net.TCPAddr{IP: net.IP(source.AsSlice())}}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: dialer.DialContext}}
	resp, e := client.Get("https://ifconfig.me/ip")
	if e != nil {
		fmt.Fprintf(a.Err, "[WARNING] external IPv4 service unavailable: %v\n", e)
		return
	}
	defer resp.Body.Close()
	b, e := io.ReadAll(io.LimitReader(resp.Body, 64))
	if e != nil || resp.StatusCode/100 != 2 {
		fmt.Fprintf(a.Err, "[WARNING] external IPv4 service returned %s\n", resp.Status)
		return
	}
	external := strings.TrimSpace(string(b))
	fmt.Fprintf(a.Out, "External IPv4: %s\n", external)
	if external != source.String() {
		fmt.Fprintf(a.Err, "[WARNING] external IPv4 differs from selected source (NAT/provider policy may apply)\n")
	}
}

func (a *Application) Status(iface string, doctor bool) error {
	s, e := a.Collect(iface)
	if e != nil {
		return e
	}
	fmt.Fprintf(a.Out, "Interface     : %s\nOutbound src  : %s\nGateway       : %s\nDefault route : table %d metric %d onlink=%t\nAddresses     :", s.State.Interface, s.State.OutboundSource, s.State.DefaultRoute.Gateway, s.State.DefaultRoute.Table, s.State.DefaultRoute.Metric, s.State.DefaultRoute.OnLink)
	for _, x := range s.State.Addresses {
		fmt.Fprintf(a.Out, " %s", x.Prefix)
	}
	fmt.Fprintf(a.Out, "\nPersistence   : %s\nSystemd unit  : %s / %s\n", s.ConfigPath, s.UnitEnabled, s.UnitActive)
	if s.Desired != nil {
		fmt.Fprintf(a.Out, "After reboot  : src %s via %s table %d metric %d\n", s.Desired.OutboundSource, s.Desired.DefaultRoute.Gateway, s.Desired.DefaultRoute.Table, s.Desired.DefaultRoute.Metric)
	} else {
		fmt.Fprintln(a.Out, "After reboot  : current network manager configuration")
	}
	if doctor {
		problems := diagnostics.Problems(s)
		if len(problems) == 0 {
			fmt.Fprintln(a.Out, "[OK] No problems detected")
		} else {
			for _, p := range problems {
				fmt.Fprintf(a.Out, "[WARNING] %s\n", p)
			}
			unit := filepath.Base(s.UnitPath)
			if s.UnitActive == "failed" {
				cmd := exec.Command("journalctl", "-u", unit, "-b", "--no-pager", "-n", "40")
				cmd.Stdout = a.Out
				cmd.Stderr = a.Err
				_ = cmd.Run()
			}
		}
		if xs, e := a.Backups(); e == nil {
			for _, dir := range xs {
				if m, e := backup.Read(filepath.Join(dir, "manifest.json")); e == nil && m.Status == "pending" {
					fmt.Fprintf(a.Err, "[WARNING] unfinished transaction metadata: %s\n", dir)
				}
			}
		}
	}
	return nil
}

// Collect returns fresh structured runtime and persistence diagnostics for UI clients.
func (a *Application) Collect(iface string) (diagnostics.Status, error) {
	if iface == "" {
		x, e := a.interfaceFor("")
		if e != nil {
			return diagnostics.Status{}, e
		}
		iface = x
	}
	s, e := diagnostics.Collect(a.Net, iface, a.Binary)
	if e != nil {
		return diagnostics.Status{}, e
	}
	return s, nil
}

func validBackupDir(root, dir string) bool {
	abs, e := filepath.Abs(dir)
	if e != nil {
		return false
	}
	rr, e := filepath.Abs(root)
	if e != nil {
		return false
	}
	return filepath.Dir(abs) == rr && strings.HasPrefix(filepath.Base(abs), "change-ip-backup.")
}
func (a *Application) Backups() ([]string, error) {
	xs, e := filepath.Glob(filepath.Join(a.BackupRoot, "change-ip-backup.*"))
	if e != nil {
		return nil, e
	}
	sort.Slice(xs, func(i, j int) bool {
		ai, _ := os.Stat(xs[i])
		aj, _ := os.Stat(xs[j])
		return ai.ModTime().After(aj.ModTime())
	})
	return xs, nil
}
func (a *Application) Rollback(dir string) error {
	if !validBackupDir(a.BackupRoot, dir) {
		return fmt.Errorf("unsafe backup directory %q", dir)
	}
	m, e := backup.Read(filepath.Join(dir, "manifest.json"))
	if e != nil {
		return e
	}
	p := transaction.Plan{Before: m.Before, Target: m.Target, AddressToRemove: m.AddressRemoved, RoutesToRemove: m.RoutesRemoved, ReplaceDefault: m.Before.DefaultRoute != m.Target.DefaultRoute, RouteChanges: append([]network.RouteChange(nil), m.RouteChanges...), RoutesToAdd: append([]network.Route(nil), m.RoutesAdded...), RulesToAdd: append([]network.Rule(nil), m.RulesAdded...)}
	if len(m.AddressesAdded) > 0 {
		p.AddressesToAdd = append([]netip.Prefix(nil), m.AddressesAdded...)
	} else if m.AddressAdded {
		for _, x := range m.Target.Addresses {
			if _, ok := network.HasAddress(m.Before, x.Prefix.Addr()); !ok {
				q := x.Prefix
				p.AddressToAdd = &q
				break
			}
		}
	}
	if m.HostRouteAdded && m.Target.GatewayHostRoute != nil {
		p.HostRouteToAdd = m.Target.GatewayHostRoute
	}
	tx := transaction.Transaction{Backend: a.Net, Plan: p, AddressRemoved: m.AddressRemoved != nil, AddressAdded: m.AddressAdded, AddressesAdded: append([]netip.Prefix(nil), m.AddressesAdded...), HostRouteAdded: m.HostRouteAdded, DefaultChanged: p.ReplaceDefault, RoutesChanged: len(m.RouteChanges), RoutesAdded: len(m.RoutesAdded), RulesAdded: len(m.RulesAdded)}
	var errs []error
	if e = backup.RestoreFiles(m.Files); e != nil {
		errs = append(errs, e)
	}
	if m.AddressRemoved == nil && len(m.Files) > 1 {
		if e = restoreUnitState(m.Files[1].Path, m.UnitWasEnabled); e != nil {
			errs = append(errs, e)
		}
	}
	for _, unit := range m.OtherUnits {
		if unit.WasEnabled {
			if e = restoreUnitState(unit.Path, true); e != nil {
				errs = append(errs, e)
			}
		}
	}
	if e = tx.Rollback(); e != nil {
		errs = append(errs, e)
	}
	if m.AddressRemoved == nil || len(errs) == 0 {
		m.Status = "rolled_back"
		if e = backup.Write(filepath.Join(dir, "manifest.json"), m); e != nil {
			errs = append(errs, e)
		}
	}
	return errors.Join(errs...)
}

func (a *Application) ApplyProfile(path string) error {
	clean := filepath.Clean(path)
	if filepath.Dir(clean) != "/usr/local/lib/change-ip" || !strings.HasPrefix(filepath.Base(clean), "apply-") || !strings.HasSuffix(clean, ".json") {
		return fmt.Errorf("unsafe apply configuration path %q", path)
	}
	c, e := persist.Load(clean)
	if e != nil {
		return e
	}
	interfaces := map[string]bool{c.State.Interface: true}
	for _, route := range c.State.ManagedRoutes {
		if route.Interface != "" {
			interfaces[route.Interface] = true
		}
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		ready := true
		for iface := range interfaces {
			state, snapshotErr := a.Net.Snapshot(iface)
			if snapshotErr != nil {
				ready = false
				break
			}
			if iface == c.State.Interface {
				continue
			}
			for _, route := range c.State.ManagedRoutes {
				if route.Interface != iface || !route.Source.IsValid() {
					continue
				}
				if _, present := network.HasAddress(state, route.Source); !present {
					ready = false
					break
				}
			}
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("network interfaces did not become ready")
		}
		time.Sleep(time.Second)
	}
	current, e := a.Net.Snapshot(c.State.Interface)
	if e != nil {
		return e
	}
	return a.ApplyDesiredState(current, c.State)
}

// ApplyDesiredState is the netlink-only body used by the systemd boot path.
// It is exported inside the internal package tree so namespace integration
// tests can exercise reboot persistence without running systemd.
func (a *Application) ApplyDesiredState(current, desired network.State) error {
	for _, addr := range desired.Addresses {
		if addr.Dynamic && addr.Prefix.Addr() != desired.OutboundSource {
			continue
		}
		if _, ok := network.HasAddress(current, addr.Prefix.Addr()); !ok {
			if e := a.Net.AddAddress(desired.Interface, addr.Prefix); e != nil {
				return fmt.Errorf("restore address %s: %w", addr.Prefix, e)
			}
		}
	}
	if desired.GatewayHostRoute != nil {
		if e := a.Net.ReplaceRoute(*desired.GatewayHostRoute); e != nil {
			return fmt.Errorf("restore gateway route: %w", e)
		}
	}
	for _, route := range desired.ManagedRoutes {
		if e := a.Net.ReplaceRoute(route); e != nil {
			return fmt.Errorf("restore managed route: %w", e)
		}
	}
	for _, rule := range desired.ManagedRules {
		if e := a.Net.AddRule(rule); e != nil {
			return fmt.Errorf("restore source rule: %w", e)
		}
	}
	if e := a.Net.ReplaceRoute(desired.DefaultRoute); e != nil {
		return fmt.Errorf("restore default route: %w", e)
	}
	return nil
}
