package ui

import (
	"fmt"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ReeA11/change-ip/internal/app"
	"github.com/ReeA11/change-ip/internal/backup"
	"github.com/ReeA11/change-ip/internal/config"
	"github.com/ReeA11/change-ip/internal/diagnostics"
	"github.com/ReeA11/change-ip/internal/network"
	"github.com/ReeA11/change-ip/internal/transaction"
)

type UI struct {
	app      *app.Application
	term     *terminal
	version  string
	signals  <-chan os.Signal
	resize   chan os.Signal
	color    bool
	quit     bool
	language language
}

func CanRun(in, out *os.File) bool { return isTTY(in) && isTTY(out) }

func Run(a *app.Application, version string, signals <-chan os.Signal) error {
	if !CanRun(os.Stdin, os.Stdout) {
		return fmt.Errorf("interactive mode requires a TTY")
	}
	t, err := openTerminal(os.Stdin, os.Stdout)
	if err != nil {
		return err
	}
	u := &UI{app: a, term: t, version: version, signals: signals, resize: make(chan os.Signal, 1), language: loadLanguage(languagePath)}
	_, noColor := os.LookupEnv("NO_COLOR")
	u.color = !noColor
	signal.Notify(u.resize, syscall.SIGWINCH)
	defer signal.Stop(u.resize)
	defer t.close()
	return u.home()
}

func (u *UI) home() error {
	selected := 0
	for {
		items := []string{
			u.t("Change outbound IP", "Сменить исходящий IP"),
			u.t("Add IPv4 addresses", "Добавить IPv4-адреса"),
			u.t("Change gateway", "Изменить шлюз"),
			u.t("Choose main connection", "Выбрать основное подключение"),
			u.t("Status", "Статус"),
			u.t("Doctor", "Диагностика"),
			u.t("Rollback", "Откат"),
			u.t("Language · English", "Язык · Русский"),
			u.t("Remove IPv4 address", "Удалить IPv4-адрес"),
			u.t("Exit", "Выход"),
		}
		status, err := u.app.Collect("")
		if err != nil {
			return err
		}
		for {
			u.term.draw(u.renderHome(status, items, selected))
			k, quit := u.event()
			if quit {
				return nil
			}
			switch k {
			case keyUp:
				selected = previous(selected, len(items))
			case keyDown:
				selected = next(selected, len(items))
			case keyEnter:
				switch selected {
				case 0:
					if err := u.changeAddress(status); err != nil {
						u.message("ChangeIP", "✕ "+u.localizeError(err), "")
					}
				case 1:
					if err := u.addAddresses(status); err != nil {
						u.message("ChangeIP", "✕ "+u.localizeError(err), "")
					}
				case 2:
					if err := u.changeGateway(status); err != nil {
						u.message("ChangeIP", "✕ "+u.localizeError(err), "")
					}
				case 3:
					if err := u.changeDefaultInterface(); err != nil {
						u.message("ChangeIP", "✕ "+u.localizeError(err), "")
					}
				case 4:
					u.detail(status, false)
				case 5:
					u.detail(status, true)
				case 6:
					u.rollback(status)
				case 7:
					if err := u.switchLanguage(); err != nil {
						u.message("ChangeIP", u.t("Could not save language", "Не удалось сохранить язык")+":\n"+err.Error(), "")
					}
				case 8:
					if err := u.removeAddress(); err != nil {
						u.message("ChangeIP", "✕ "+u.localizeError(err), "")
					}
				case 9:
					return nil
				}
				if u.quit {
					return nil
				}
				goto refresh
			case keyQuit:
				return nil
			}
		}
	refresh:
	}
}

type uiOperation func(app.Options, <-chan os.Signal) (string, error)

func (u *UI) runOperation(plan transaction.Plan, o app.Options, operation uiOperation) (string, bool, error) {
	completed := make(map[string]bool)
	u.term.draw(u.renderProgress(plan, completed))
	oldOut, oldErr := u.app.Out, u.app.Err
	var log strings.Builder
	u.app.Out, u.app.Err = &log, &log
	o.Yes = true
	o.Progress = func(stage string) {
		completed[stage] = true
		u.term.draw(u.renderProgress(plan, completed))
	}
	applySignals := make(chan os.Signal, 1)
	applyDone := make(chan struct{})
	listenerDone := make(chan struct{})
	interrupted := make(chan struct{}, 1)
	go func() {
		defer close(listenerDone)
		for {
			select {
			case k, ok := <-u.term.keys:
				if !ok || k == keyInterrupt {
					interrupted <- struct{}{}
					applySignals <- syscall.SIGINT
					return
				}
			case sig := <-u.signals:
				interrupted <- struct{}{}
				applySignals <- sig
				return
			case <-applyDone:
				return
			}
		}
	}()
	backupDir, err := operation(o, applySignals)
	close(applyDone)
	<-listenerDone
	u.app.Out, u.app.Err = oldOut, oldErr
	select {
	case <-interrupted:
		u.quit = true
		return backupDir, true, err
	default:
		return backupDir, false, err
	}
}

func (u *UI) addAddresses(s diagnostics.Status) error {
	var addresses []string
	for {
		items := []string{u.t("Add address", "Добавить адрес")}
		if len(addresses) > 0 {
			items = append(items,
				u.t("Edit address", "Изменить адрес"),
				u.t("Delete address", "Удалить адрес"),
				u.t("Continue", "Продолжить"),
			)
		}
		items = append(items, u.t("Cancel", "Отмена"))
		action, ok := u.choose(u.addressListHeader(addresses), items, u.t("↑↓ navigate   enter select   esc cancel", "↑↓ навигация   enter выбрать   esc отмена"))
		if !ok {
			return nil
		}
		if len(addresses) == 0 {
			if action == 1 {
				return nil
			}
			if address, accepted := u.editAddress(s.State.Interface, addresses, ""); accepted {
				addresses = append(addresses, address)
			}
			continue
		}
		switch action {
		case 0:
			if address, accepted := u.editAddress(s.State.Interface, addresses, ""); accepted {
				addresses = append(addresses, address)
			}
		case 1:
			selected, chosen := u.choose(u.addressListHeader(addresses), addresses, u.t("↑↓ navigate   enter edit   esc back", "↑↓ навигация   enter изменить   esc назад"))
			if chosen {
				others := append([]string(nil), addresses[:selected]...)
				others = append(others, addresses[selected+1:]...)
				if address, accepted := u.editAddress(s.State.Interface, others, addresses[selected]); accepted {
					addresses[selected] = address
				}
			}
		case 2:
			selected, chosen := u.choose(u.t("Delete IPv4 address", "Удаление IPv4-адреса"), addresses, u.t("↑↓ navigate   enter delete   esc back", "↑↓ навигация   enter удалить   esc назад"))
			if chosen {
				addresses = append(addresses[:selected], addresses[selected+1:]...)
			}
		case 3:
			goto review
		default:
			return nil
		}
	}

review:
	o := app.Options{Interface: s.State.Interface, Targets: addresses}
	plan, err := u.app.ResolveAddAddresses(o)
	if err != nil {
		return err
	}
	var body strings.Builder
	fmt.Fprintf(&body, "%s\n\n%s\n%s\n\n", u.title(), u.t("Addresses to add", "Добавляемые адреса"), strings.Join(addresses, "\n"))
	fmt.Fprintf(&body, "%-15s%s\n%-15s%s\n\n", u.t("Interface", "Интерфейс"), plan.Target.Interface, u.t("Outbound", "Исходящий IP"), plan.Before.OutboundSource.String()+u.t(" (unchanged)", " (без изменений)"))
	choice, ok := u.choose(body.String(), []string{u.t("Apply", "Применить"), u.t("Cancel", "Отмена")}, u.t("↑↓ navigate   enter select   esc cancel", "↑↓ навигация   enter выбрать   esc отмена"))
	if !ok || choice != 0 {
		return nil
	}
	backupDir, interrupted, err := u.runOperation(plan, o, u.app.AddAddresses)
	if interrupted {
		return nil
	}
	if err != nil {
		return err
	}
	message := u.t("✓ IPv4 addresses added\n\nOutbound source was not changed.", "✓ IPv4-адреса добавлены\n\nИсходящий IP не изменён.")
	if backupDir != "" {
		message += "\n\n" + u.t("Backup", "Резервная копия") + "\n" + filepath.Base(backupDir)
	}
	u.message("ChangeIP", message, "")
	return nil
}

func (u *UI) removeAddress() error {
	iface, ok, err := u.chooseInterface(u.t("Choose connection", "Выберите подключение"))
	if err != nil || !ok {
		return err
	}
	state, err := u.app.Net.Snapshot(iface)
	if err != nil {
		return err
	}
	var addresses []string
	for _, address := range state.Addresses {
		if address.Dynamic || address.Prefix.Addr() == state.OutboundSource || address.Prefix.Addr() == state.DefaultRoute.Source {
			continue
		}
		addresses = append(addresses, address.Prefix.String())
	}
	if len(addresses) == 0 {
		u.message("ChangeIP", u.t("No additional static IPv4 addresses on ", "Нет дополнительных статических IPv4-адресов на ")+iface, "")
		return nil
	}
	selected, ok := u.choose(u.t("Select IPv4 address to remove", "Выберите IPv4-адрес для удаления"), addresses, "")
	if !ok {
		return nil
	}
	o := app.Options{Interface: iface, Target: addresses[selected]}
	plan, err := u.app.ResolveRemoveAddress(o)
	if err != nil {
		return err
	}
	body := fmt.Sprintf(u.t("Remove %s from %s?\nConnections using this address may drop.", "Удалить %s с %s?\nСоединения через этот адрес могут оборваться."), o.Target, iface)
	choice, ok := u.choose(body, []string{u.t("Cancel", "Отмена"), u.t("Remove", "Удалить")}, "")
	if !ok || choice != 1 {
		return nil
	}
	dir, interrupted, err := u.runOperation(plan, o, u.app.RemoveAddress)
	if interrupted || err != nil {
		return err
	}
	confirmed, err := u.confirmOrRollback(dir)
	if err != nil || !confirmed {
		return err
	}
	u.message("ChangeIP", u.t("IPv4 address removed", "IPv4-адрес удалён"), dir)
	return nil
}

func (u *UI) addressListHeader(addresses []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n%s", u.title(), u.t("IPv4 addresses to add", "IPv4-адреса для добавления"))
	if len(addresses) == 0 {
		fmt.Fprintf(&b, "\n  %s", u.t("No addresses entered yet", "Адреса пока не введены"))
	} else {
		for i, address := range addresses {
			fmt.Fprintf(&b, "\n  %d. %s  ✓", i+1, address)
		}
	}
	return b.String()
}

func (u *UI) editAddress(iface string, existing []string, initial string) (string, bool) {
	value := initial
	for {
		address, ok := u.input(u.addressListHeader(existing), u.t("Address (IP/PREFIX)", "Адрес (IP/PREFIX)"), value)
		if !ok {
			return "", false
		}
		candidate := append(append([]string(nil), existing...), address)
		if _, err := u.app.ResolveAddAddresses(app.Options{Interface: iface, Targets: candidate}); err != nil {
			u.message(u.t("Invalid address", "Неверный адрес"), u.localizeError(err), u.t("The entered value will be preserved for correction.", "Введённое значение сохранится для исправления."))
			if u.quit {
				return "", false
			}
			value = address
			continue
		}
		return address, true
	}
}

func (u *UI) changeGateway(s diagnostics.Status) error {
	var addresses []network.Address
	for _, address := range s.State.Addresses {
		if config.UsableIPv4(address.Prefix.Addr()) && address.Prefix.Addr() == s.State.OutboundSource {
			addresses = append(addresses, address)
		}
	}
	for _, address := range s.State.Addresses {
		if config.UsableIPv4(address.Prefix.Addr()) && address.Prefix.Addr() != s.State.OutboundSource {
			addresses = append(addresses, address)
		}
	}
	if len(addresses) == 0 {
		return fmt.Errorf("no usable IPv4 address on %s", s.State.Interface)
	}
	items := make([]string, 0, len(addresses))
	for _, address := range addresses {
		label := address.Prefix.String()
		if address.Prefix.Addr() == s.State.OutboundSource {
			label += u.t("    current", "    текущий")
		}
		items = append(items, label)
	}
	selected, ok := u.choose(
		u.title()+"\n\n"+u.t("Select the IPv4 to bind to the new gateway", "Выберите IPv4 для привязки к новому шлюзу"),
		items,
		u.t("↑↓ navigate   enter select   esc back", "↑↓ навигация   enter выбрать   esc назад"),
	)
	if !ok {
		return nil
	}
	gateway, ok := u.input(u.t("Change gateway", "Изменение шлюза"), u.t("Gateway", "Шлюз"), s.State.DefaultRoute.Gateway.String())
	if !ok {
		return nil
	}
	o := app.Options{Interface: s.State.Interface, Gateway: gateway, Target: addresses[selected].Prefix.Addr().String()}
	plan, err := u.app.ResolveGateway(o)
	if err != nil {
		return err
	}
	if !u.review(plan) {
		return nil
	}
	backupDir, interrupted, err := u.runOperation(plan, o, u.app.ChangeGateway)
	if interrupted || err != nil {
		return err
	}
	confirmed, err := u.confirmOrRollback(backupDir)
	if err != nil || !confirmed {
		return err
	}
	u.message("ChangeIP", fmt.Sprintf(u.t("✓ Gateway changed\n\nOutbound IP: %s", "✓ Шлюз изменён\n\nИсходящий IP: %s"), plan.Target.OutboundSource), "")
	return nil
}

func (u *UI) chooseInterface(title string) (string, bool, error) {
	names, err := u.app.Net.Interfaces()
	if err != nil {
		return "", false, err
	}
	var interfaces []string
	for _, name := range names {
		if network.InterfaceAllowed(name) {
			interfaces = append(interfaces, name)
		}
	}
	if len(interfaces) == 0 {
		return "", false, fmt.Errorf("no usable network interfaces")
	}
	selected, ok := u.choose(title, interfaces, u.t("↑↓ navigate   enter select   esc back", "↑↓ навигация   enter выбрать   esc назад"))
	if !ok {
		return "", false, nil
	}
	return interfaces[selected], true, nil
}

func (u *UI) changeDefaultInterface() error {
	iface, ok, err := u.chooseInterface(u.t("Choose main connection", "Выберите основное подключение"))
	if err != nil || !ok {
		return err
	}
	status, err := u.app.Collect(iface)
	if err != nil {
		return err
	}
	o := app.Options{Interface: iface}
	if len(status.State.Addresses) == 0 {
		return fmt.Errorf("no usable IPv4 address on %s", status.State.Interface)
	}
	if len(status.State.Addresses) > 1 {
		items := make([]string, 0, len(status.State.Addresses))
		for _, address := range status.State.Addresses {
			items = append(items, address.Prefix.String())
		}
		address, chosen := u.choose(u.t("Select outbound IPv4", "Выберите исходящий IPv4"), items, u.t("↑↓ navigate   enter select   esc back", "↑↓ навигация   enter выбрать   esc назад"))
		if !chosen {
			return nil
		}
		o.Target = status.State.Addresses[address].Prefix.Addr().String()
	}
	plan, err := u.app.ResolveDefaultInterface(o)
	if err != nil && strings.Contains(err.Error(), "no gateway is configured") {
		gateway, accepted := u.input(
			u.t("Connection setup", "Настройка подключения"),
			u.t("Provider gateway", "Шлюз от провайдера"),
			"",
		)
		if !accepted {
			return nil
		}
		o.Gateway = gateway
		plan, err = u.app.ResolveDefaultInterface(o)
	}
	if err != nil {
		return err
	}
	if !u.review(plan) {
		return nil
	}
	backupDir, interrupted, err := u.runOperation(plan, o, u.app.ChangeDefaultInterface)
	if interrupted || err != nil {
		return err
	}
	confirmed, err := u.confirmOrRollback(backupDir)
	if err != nil || !confirmed {
		return err
	}
	u.message("ChangeIP", fmt.Sprintf(u.t("✓ Main connection changed to %s", "✓ Основное подключение изменено на %s"), plan.Target.Interface), "")
	return nil
}

func (u *UI) renderHome(s diagnostics.Status, items []string, selected int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n%s\n\n", u.title(), u.t("Network", "Сеть"))
	u.writeNetwork(&b, s.State)
	fmt.Fprintf(&b, "\n%s\n\n", u.t("IPv4 addresses", "IPv4-адреса"))
	u.writeAddresses(&b, s.State)
	persistence := u.t("not configured", "не настроена")
	if s.Desired != nil && s.UnitEnabled == "enabled" && s.UnitActive != "failed" {
		persistence = u.t("enabled", "включена")
	} else if s.Desired != nil || s.UnitEnabled != "missing" {
		persistence = u.t("warning", "предупреждение")
	}
	problems := u.problems(s)
	health := u.green(u.t("✓ healthy", "✓ исправно"))
	if len(problems) > 0 {
		health = u.yellow(fmt.Sprintf(u.t("! %d problems", "! проблем: %d"), len(problems)))
	}
	fmt.Fprintf(&b, "\n%-17s%s\n%-17s%s\n\n", u.t("Persistence", "Автозагрузка"), persistence, u.t("Health", "Состояние"), health)
	writeMenu(&b, items, selected, u)
	fmt.Fprintln(&b, "\n"+u.gray(u.t("↑↓ navigate   enter select   q quit", "↑↓ навигация   enter выбрать   q выход")))
	return b.String()
}

func (u *UI) changeAddress(s diagnostics.Status) error {
	type addressChoice struct {
		interfaceName string
		prefix        netip.Prefix
	}
	var choices []addressChoice
	var items []string
	currentGateway := ""
	if s.State.DefaultRoute.Gateway.IsValid() {
		currentGateway = s.State.DefaultRoute.Gateway.String()
	}
	names, err := u.app.Net.Interfaces()
	if err != nil {
		return err
	}
	for _, name := range names {
		if !network.InterfaceAllowed(name) {
			continue
		}
		state, snapshotErr := u.app.Net.Snapshot(name)
		if snapshotErr != nil {
			continue
		}
		for _, address := range state.Addresses {
			label := fmt.Sprintf("%-18s %s", address.Prefix, name)
			if name == s.State.Interface && address.Prefix.Addr() == s.State.OutboundSource {
				label += u.t("    current", "    текущий")
			}
			choices = append(choices, addressChoice{interfaceName: name, prefix: address.Prefix})
			items = append(items, label)
		}
	}
	items = append(items, u.t("+ Add another IPv4", "+ Добавить другой IPv4"))
	selected, ok := u.choose("ChangeIP\n\n"+u.t("Select the outbound IPv4", "Выберите исходящий IPv4"), items, u.t("↑↓ navigate   enter select   esc back", "↑↓ навигация   enter выбрать   esc назад"))
	if !ok {
		return nil
	}
	o := app.Options{Profile: "/etc/change-ip-addresses.conf"}
	var plan transaction.Plan
	var operation uiOperation
	if selected < len(choices) {
		choice := choices[selected]
		o.Interface = choice.interfaceName
		if choice.interfaceName == s.State.Interface {
			o.Target = choice.prefix.String()
			plan, err = u.app.Resolve(o)
			operation = u.app.Apply
		} else {
			o.Target = choice.prefix.Addr().String()
			plan, err = u.app.ResolveDefaultInterface(o)
			operation = u.app.ChangeDefaultInterface
		}
	} else {
		o.Interface = s.State.Interface
		address, ok := u.input(u.t("Add IPv4", "Добавление IPv4"), u.t("Address", "Адрес"), "")
		if !ok {
			return nil
		}
		o.Target = address
		plan, err = u.app.Resolve(o)
		if err != nil && strings.Contains(err.Error(), "prefix required for new IP") {
			prefix, ok := u.input(u.t("Add IPv4", "Добавление IPv4"), u.t("Prefix", "Префикс"), "")
			if !ok {
				return nil
			}
			o.Prefix = prefix
			plan, err = u.app.Resolve(o)
		}
		if err != nil && strings.Contains(err.Error(), "no gateway is configured") {
			gateway, gatewayOK := u.input(u.t("Add IPv4", "Добавление IPv4"), u.t("Provider gateway (confirm to keep current)", "Шлюз от провайдера (подтвердите, чтобы оставить текущий)"), currentGateway)
			if !gatewayOK {
				return nil
			}
			o.Gateway = gateway
			plan, err = u.app.Resolve(o)
		}
		operation = u.app.Apply
	}
	if err != nil && strings.Contains(err.Error(), "no gateway is configured") {
		gateway, accepted := u.input(u.t("Connection setup", "Настройка подключения"), u.t("Provider gateway (confirm to keep current)", "Шлюз от провайдера (подтвердите, чтобы оставить текущий)"), currentGateway)
		if !accepted {
			return nil
		}
		o.Gateway = gateway
		if selected < len(choices) && choices[selected].interfaceName != s.State.Interface {
			plan, err = u.app.ResolveDefaultInterface(o)
		} else {
			plan, err = u.app.Resolve(o)
		}
	}
	if err != nil {
		return err
	}
	if !u.review(plan) {
		return nil
	}
	backupDir, interrupted, applyErr := u.runOperation(plan, o, operation)
	if interrupted {
		return nil
	}
	if applyErr != nil {
		return applyErr
	}
	confirmed, err := u.confirmOrRollback(backupDir)
	if err != nil || !confirmed {
		return err
	}
	fresh, err := u.app.Collect(plan.Target.Interface)
	if err != nil {
		return err
	}
	var body strings.Builder
	fmt.Fprintf(&body, "%s\n\n%s → %s\n\n%s\n\n", u.t("✓ IP changed successfully", "✓ IP успешно изменён"), s.State.OutboundSource, fresh.State.OutboundSource, u.t("Network", "Сеть"))
	u.writeNetwork(&body, fresh.State)
	if backupDir != "" {
		fmt.Fprintf(&body, "\n%-17s%s\n", u.t("Backup", "Резервная копия"), filepath.Base(backupDir))
	}
	u.message("ChangeIP", body.String(), "")
	return nil
}

const networkConfirmationTimeout = 60 * time.Second

func (u *UI) confirmOrRollback(backupDir string) (bool, error) {
	if backupDir == "" {
		return true, nil
	}
	if u.confirmNetworkChange(networkConfirmationTimeout) {
		return true, nil
	}
	u.term.draw(u.t("Restoring the previous network configuration...", "Восстановление предыдущей сетевой конфигурации..."))
	if err := u.app.Rollback(backupDir); err != nil {
		return false, fmt.Errorf("automatic rollback: %w", err)
	}
	if !u.quit {
		u.message("ChangeIP", u.t("✓ Previous network configuration restored", "✓ Предыдущая сетевая конфигурация восстановлена"), "")
	}
	return false, nil
}

func (u *UI) confirmNetworkChange(timeout time.Duration) bool {
	deadline := time.NewTimer(timeout)
	ticker := time.NewTicker(time.Second)
	defer deadline.Stop()
	defer ticker.Stop()
	remaining := timeout
	draw := func() {
		seconds := int((remaining + time.Second - 1) / time.Second)
		u.term.draw(fmt.Sprintf(
			"%s\n\n%s\n\n%s\n\n%s",
			u.title(),
			u.t("✓ Network change applied", "✓ Сетевые изменения применены"),
			fmt.Sprintf(u.t("Confirm that the server is reachable within %d seconds.", "Подтвердите доступность сервера в течение %d секунд."), seconds),
			u.gray(u.t("Enter keep changes   esc rollback", "Enter сохранить   esc откатить")),
		))
	}
	draw()
	for {
		select {
		case k, ok := <-u.term.keys:
			if !ok || k == keyInterrupt {
				u.quit = true
				return false
			}
			if k == keyEnter {
				return true
			}
			if k == keyEscape {
				return false
			}
		case <-ticker.C:
			remaining -= time.Second
			if remaining < 0 {
				remaining = 0
			}
			draw()
		case <-deadline.C:
			return false
		case <-u.resize:
			draw()
		case <-u.signals:
			u.quit = true
			return false
		}
	}
}

func (u *UI) review(p transaction.Plan) bool {
	var b strings.Builder
	previous := p.Before.OutboundSource.String()
	if !p.Before.OutboundSource.IsValid() {
		previous = u.t("current IP", "текущий IP")
	}
	fmt.Fprintf(&b, "%s\n\n%s  →  %s\n\n", u.title(), previous, p.Target.OutboundSource)
	fmt.Fprintf(&b, "%-15s%s\n%-15s/%d\n%-15s%s", u.t("Connection", "Подключение"), p.Target.Interface, u.t("Prefix", "Префикс"), targetPrefix(p).Bits(), u.t("Gateway", "Шлюз"), p.Target.DefaultRoute.Gateway)
	fmt.Fprintf(&b, "\n\n%s\n\n", u.t("What ChangeIP will do", "Что сделает ChangeIP"))
	fmt.Fprintln(&b, u.t("  ✓ Existing addresses preserved", "  ✓ Существующие адреса будут сохранены"))
	if p.AddressToAdd != nil {
		fmt.Fprintf(&b, u.t("  • Address %s will be added\n", "  • Будет добавлен адрес %s\n"), p.AddressToAdd)
	}
	if p.Before.DefaultRoute.Interface == "" {
		fmt.Fprintln(&b, u.t("  • Configure this connection for internet access", "  • Настроит это подключение для выхода в интернет"))
	} else if p.Before.DefaultRoute.Gateway == p.Target.DefaultRoute.Gateway {
		fmt.Fprintln(&b, u.t("  ✓ Gateway unchanged", "  ✓ Шлюз не изменится"))
	} else {
		fmt.Fprintf(&b, "\n%s\n"+u.t("  Gateway will change: %s → %s\n  An incorrect gateway can disconnect this server.\n", "  Шлюз изменится: %s → %s\n  Неверный шлюз может отключить сервер от сети.\n"), u.yellow(u.t("Warning", "Предупреждение")), p.Before.DefaultRoute.Gateway, p.Target.DefaultRoute.Gateway)
	}
	if p.HostRouteToAdd != nil {
		fmt.Fprintln(&b, u.t("  • Configure access to the provider gateway", "  • Настроит доступ к шлюзу провайдера"))
	}
	if targetPrefix(p).Bits() == 32 {
		fmt.Fprintln(&b, u.t("  ✓ Provider /32 address is supported", "  ✓ Адрес провайдера с /32 поддерживается"))
	}
	if p.Before.OutboundSource != p.Target.OutboundSource {
		fmt.Fprintln(&b, u.t("  • Change the public outbound IP", "  • Изменит публичный исходящий IP"))
	} else {
		fmt.Fprintln(&b, u.t("  ✓ This outbound IP is already selected", "  ✓ Этот исходящий IP уже выбран"))
	}
	if len(p.Target.ManagedRules) > 0 {
		fmt.Fprintln(&b, u.t("  ✓ Keep every IP reachable through its own connection", "  ✓ Сохранит доступность каждого IP через его подключение"))
	}
	fmt.Fprintln(&b, u.t("  • Persistence will be updated", "  • Автозагрузка будет обновлена"))
	choice, ok := u.choose(b.String(), []string{u.t("Apply", "Применить"), u.t("Cancel", "Отмена")}, u.t("↑↓ navigate   enter select   esc cancel", "↑↓ навигация   enter выбрать   esc отмена"))
	return ok && choice == 0
}

func (u *UI) renderProgress(p transaction.Plan, complete map[string]bool) string {
	mark := func(stage string) string {
		if complete[stage] {
			return "✓"
		}
		return "•"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n%s\n\n", u.title(), u.t("Applying configuration", "Применение конфигурации"))
	if p.AddressToRemove != nil {
		fmt.Fprintf(&b, "%s %s %s\n", mark(app.ProgressAddress), u.t("Remove address", "Удалить адрес"), p.AddressToRemove)
	} else if len(p.AddedAddresses()) > 0 {
		for _, prefix := range p.AddedAddresses() {
			fmt.Fprintf(&b, "%s %s %s\n", mark(app.ProgressAddress), u.t("Address", "Адрес"), prefix)
		}
	} else {
		fmt.Fprintln(&b, u.t("– Address already exists", "– Адрес уже существует"))
	}
	if p.HostRouteToAdd != nil {
		fmt.Fprintf(&b, "%s %s\n", mark(app.ProgressGateway), u.t("Gateway route", "Маршрут до шлюза"))
	}
	if p.ReplaceDefault {
		fmt.Fprintf(&b, "%s %s\n", mark(app.ProgressDefault), u.t("Main connection", "Основное подключение"))
	}
	fmt.Fprintf(&b, "%s %s\n%s %s\n", mark(app.ProgressPersistence), u.t("Persistence", "Автозагрузка"), mark(app.ProgressVerify), u.t("Verification", "Проверка"))
	return b.String()
}

func (u *UI) detail(s diagnostics.Status, doctor bool) {
	var b strings.Builder
	if doctor {
		fmt.Fprintf(&b, "ChangeIP %s\n\n", u.t("doctor", "диагностика"))
		problems := u.problems(s)
		checks := []struct {
			name    string
			matches []string
		}{
			{u.t("Address", "Адрес"), []string{"target IP"}},
			{u.t("Outbound IP", "Исходящий IP"), []string{"outbound source"}},
			{u.t("Gateway", "Шлюз"), []string{"gateway"}},
			{u.t("IP connections", "Подключения IP"), []string{"default route", "return path", "multiple interfaces"}},
			{u.t("Persistence", "Автозагрузка"), []string{"persistence", "apply configuration", "unfinished transaction"}},
			{"systemd", []string{"unit"}},
		}
		for _, check := range checks {
			mark := "✓"
			for _, problem := range problems {
				for _, match := range check.matches {
					if strings.Contains(problem, match) {
						mark = "✕"
					}
				}
			}
			fmt.Fprintf(&b, "%s %s\n", mark, check.name)
		}
		if len(problems) == 0 {
			fmt.Fprintln(&b, "\n"+u.t("No problems found.", "Проблем не обнаружено."))
		} else {
			fmt.Fprintf(&b, "\n%s\n\n", u.t("Problems", "Проблемы"))
			for i, problem := range problems {
				fmt.Fprintf(&b, "%d. %s\n", i+1, u.localizeProblem(problem))
			}
		}
	} else {
		fmt.Fprintf(&b, "ChangeIP %s\n\n%s\n\n", u.t("status", "статус"), u.t("Network", "Сеть"))
		u.writeNetwork(&b, s.State)
		fmt.Fprintf(&b, "\n%s\n\n", u.t("IPv4 addresses", "IPv4-адреса"))
		u.writeAddresses(&b, s.State)
		fmt.Fprintf(&b, "\n%s\n\n", u.t("Persistence", "Автозагрузка"))
		desired := u.t("not configured", "не настроена")
		if s.Desired != nil {
			desired = s.Desired.OutboundSource.String()
		}
		fmt.Fprintf(&b, "  %-15s%s\n  %-15s%s · %s\n", u.t("Desired IP", "Желаемый IP"), desired, u.t("Unit", "Unit systemd"), u.localizeState(s.UnitEnabled), u.localizeState(s.UnitActive))
	}
	u.waitBack(b.String())
}

func (u *UI) rollback(current diagnostics.Status) {
	dirs, err := u.app.Backups()
	if err != nil || len(dirs) == 0 {
		u.message(u.t("Rollback", "Откат"), u.t("No backups found.", "Резервные копии не найдены."), "")
		return
	}
	labels := make([]string, 0, len(dirs))
	manifests := make([]backup.Manifest, 0, len(dirs))
	validDirs := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		m, readErr := backup.Read(filepath.Join(dir, "manifest.json"))
		if readErr != nil {
			continue
		}
		labels = append(labels, fmt.Sprintf("%s   %s   %s", m.Created.Local().Format("2006-01-02 15:04"), m.Interface, m.Before.OutboundSource))
		manifests = append(manifests, m)
		validDirs = append(validDirs, dir)
	}
	selected, ok := u.choose(u.t("Rollback\n\nSelect backup", "Откат\n\nВыберите резервную копию"), labels, u.t("↑↓ navigate   enter select   esc back", "↑↓ навигация   enter выбрать   esc назад"))
	if !ok || len(labels) == 0 {
		return
	}
	m := manifests[selected]
	header := fmt.Sprintf(u.t("Rollback\n\nCurrent\n%s\n\nRestore\n%s\n\nInterface\n%s", "Откат\n\nТекущий\n%s\n\nВосстановить\n%s\n\nИнтерфейс\n%s"), current.State.OutboundSource, m.Before.OutboundSource, m.Interface)
	choice, ok := u.choose(header, []string{u.t("Restore", "Восстановить"), u.t("Cancel", "Отмена")}, u.t("↑↓ navigate   enter select   esc cancel", "↑↓ навигация   enter выбрать   esc отмена"))
	if !ok || choice != 0 {
		return
	}
	u.term.draw(u.t("Rollback\n\nRestoring configuration...\n", "Откат\n\nВосстановление конфигурации...\n"))
	if err := u.app.Rollback(validDirs[selected]); err != nil {
		u.message(u.t("Rollback\n\n✕ incomplete", "Откат\n\n✕ выполнен не полностью"), err.Error(), "")
		return
	}
	u.message(u.t("Rollback", "Откат"), u.t("✓ completed\n\nNetwork configuration was restored.", "✓ выполнен\n\nСетевая конфигурация восстановлена."), "")
}

func (u *UI) choose(header string, items []string, footer string) (int, bool) {
	selected := 0
	for {
		var b strings.Builder
		fmt.Fprintln(&b, header+"\n")
		writeMenu(&b, items, selected, u)
		fmt.Fprintln(&b, "\n"+u.gray(footer))
		u.term.draw(b.String())
		k, quit := u.event()
		if quit || k == keyEscape {
			return 0, false
		}
		switch k {
		case keyUp:
			selected = previous(selected, len(items))
		case keyDown:
			selected = next(selected, len(items))
		case keyEnter:
			return selected, true
		}
	}
}

func (u *UI) input(title, label, initial string) (string, bool) {
	value := initial
	for {
		u.term.draw(fmt.Sprintf("%s\n\n%s\n› %s_\n\n%s", title, label, value, u.gray(u.t("Enter continue   esc cancel", "Enter продолжить   esc отмена"))))
		k, quit := u.event()
		if quit || k == keyEscape {
			return "", false
		}
		switch k {
		case keyEnter:
			return strings.TrimSpace(value), true
		case keyBackspace:
			if len(value) > 0 {
				value = value[:len(value)-1]
			}
		default:
			if r, ok := typedRune(k); ok && len(value) < 64 && r >= 32 && r < 127 {
				value += string(r)
			}
		}
	}
}

func (u *UI) message(title, body, extra string) {
	text := title + "\n\n" + body
	if extra != "" {
		text += "\n\n" + extra
	}
	u.waitBack(text)
}

func (u *UI) waitBack(content string) {
	for {
		u.term.draw(content + "\n\n" + u.gray(u.t("Press Enter or esc to return", "Нажмите Enter или esc, чтобы вернуться")))
		k, quit := u.event()
		if quit || k == keyEnter || k == keyEscape {
			return
		}
	}
}

func (u *UI) event() (key, bool) {
	for {
		select {
		case k, ok := <-u.term.keys:
			if !ok || k == keyInterrupt {
				u.quit = true
				return keyQuit, true
			}
			return k, false
		case <-u.resize:
			return keyUnknown, false
		case <-u.signals:
			u.quit = true
			return keyQuit, true
		}
	}
}

func (u *UI) problems(s diagnostics.Status) []string {
	problems := diagnostics.Problems(s)
	dirs, err := u.app.Backups()
	if err != nil {
		return problems
	}
	for _, dir := range dirs {
		manifest, readErr := backup.Read(filepath.Join(dir, "manifest.json"))
		if readErr == nil && manifest.Status == "pending" {
			problems = append(problems, "unfinished transaction: "+filepath.Base(dir))
		}
	}
	return problems
}

func (u *UI) title() string          { return fmt.Sprintf("ChangeIP %s", u.version) }
func (u *UI) gray(s string) string   { return u.paint("\x1b[90m", s) }
func (u *UI) green(s string) string  { return u.paint("\x1b[32m", s) }
func (u *UI) yellow(s string) string { return u.paint("\x1b[33m", s) }
func (u *UI) accent(s string) string { return u.paint("\x1b[36m", s) }
func (u *UI) paint(code, s string) string {
	if !u.color {
		return s
	}
	return code + s + "\x1b[0m"
}

func writeMenu(b *strings.Builder, items []string, selected int, u *UI) {
	for i, item := range items {
		if i == selected {
			fmt.Fprintf(b, "%s %s\n", u.accent("›"), u.accent(item))
		} else {
			fmt.Fprintf(b, "  %s\n", item)
		}
	}
}

func (u *UI) writeNetwork(b *strings.Builder, s network.State) {
	gateway := s.DefaultRoute.Gateway.String()
	if !s.DefaultRoute.Gateway.IsValid() {
		gateway = u.t("not configured", "не настроен")
	}
	outbound := s.OutboundSource.String()
	if !s.OutboundSource.IsValid() {
		outbound = u.t("not selected", "не выбран")
	}
	fmt.Fprintf(b, "  %-15s%s\n  %-15s%s\n  %-15s%s\n", u.t("Connection", "Подключение"), s.Interface, u.t("Outbound IP", "Исходящий IP"), outbound, u.t("Gateway", "Шлюз"), gateway)
}

func (u *UI) writeAddresses(b *strings.Builder, s network.State) {
	for _, address := range s.Addresses {
		mark, suffix := " ", ""
		if address.Prefix.Addr() == s.OutboundSource {
			mark, suffix = "●", u.t("    current outbound", "    текущий исходящий")
		}
		if address.Dynamic {
			suffix += u.t(" · dynamic", " · динамический")
		}
		fmt.Fprintf(b, "  %s %-18s%s\n", mark, address.Prefix, suffix)
	}
}

func routeLabel(r network.Route) string {
	table := "table " + strconv.Itoa(r.Table)
	if r.Table == 254 {
		table = "main"
	}
	label := fmt.Sprintf("%s · metric %d", table, r.Metric)
	if r.OnLink {
		label += " · on-link"
	}
	return label
}

func (u *UI) routeLabel(r network.Route) string {
	if u.language != russian {
		return routeLabel(r)
	}
	table := "таблица " + strconv.Itoa(r.Table)
	if r.Table == 254 {
		table = "main"
	}
	label := fmt.Sprintf("%s · метрика %d", table, r.Metric)
	if r.OnLink {
		label += " · on-link"
	}
	return label
}

func targetPrefix(p transaction.Plan) netip.Prefix {
	if p.AddressToAdd != nil {
		return *p.AddressToAdd
	}
	for _, address := range p.Target.Addresses {
		if address.Prefix.Addr() == p.Target.OutboundSource {
			return address.Prefix
		}
	}
	return netip.PrefixFrom(p.Target.OutboundSource, 32)
}

func previous(i, size int) int {
	if size == 0 {
		return 0
	}
	return (i + size - 1) % size
}
func next(i, size int) int {
	if size == 0 {
		return 0
	}
	return (i + 1) % size
}
