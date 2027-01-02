package firewall

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"pve-optimizer/internal/mode"
	"pve-optimizer/internal/proxmox"
)

const commentPrefix = "pve-optimizer:tag="

var nicKeyPattern = regexp.MustCompile(`^net\d+$`)

// Client ist der Ausschnitt des Proxmox-Clients, den der Firewall-Abgleich braucht.
type Client interface {
	ListGuests(ctx context.Context) ([]proxmox.Guest, error)
	GuestConfig(ctx context.Context, node string, kind proxmox.Kind, vmid int) (map[string]string, error)
	UpdateGuestConfig(ctx context.Context, node string, kind proxmox.Kind, vmid int, fields map[string]string) error
	GuestFirewallOptions(ctx context.Context, node string, kind proxmox.Kind, vmid int) (proxmox.FirewallOptions, error)
	UpdateGuestFirewallOptions(ctx context.Context, node string, kind proxmox.Kind, vmid int, fields map[string]string) error
	GuestFirewallRules(ctx context.Context, node string, kind proxmox.Kind, vmid int) ([]proxmox.FirewallRule, error)
	AddGuestFirewallRule(ctx context.Context, node string, kind proxmox.Kind, vmid int, fields map[string]string) error
	MoveGuestFirewallRule(ctx context.Context, node string, kind proxmox.Kind, vmid int, pos, moveto int) error
	DeleteGuestFirewallRule(ctx context.Context, node string, kind proxmox.Kind, vmid int, pos int) error
}

type guestKey struct {
	node string
	kind proxmox.Kind
	vmid int
}

// Syncer gleicht Proxmox-Tags der Gäste regelmäßig mit ihren
// Firewall-Sicherheitsgruppen ab.
type Syncer struct {
	settings        Settings
	ownNode         func(string) bool
	client          Client
	log             *slog.Logger
	managed         map[guestKey]bool
	initialScanDone bool
}

// New erzeugt einen neuen Syncer. ownNode entscheidet, ob ein Node von dieser
// Instanz bearbeitet werden darf.
func New(settings Settings, ownNode func(string) bool, client Client, log *slog.Logger) *Syncer {
	if ownNode == nil {
		ownNode = func(string) bool { return true }
	}
	return &Syncer{
		settings: settings,
		ownNode:  ownNode,
		client:   client,
		log:      log,
		managed:  map[guestKey]bool{},
	}
}

// Run gleicht im Abstand interval ab, bis der Kontext abgebrochen wird.
func (s *Syncer) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	s.log.Info("firewall-tag-abgleich gestartet",
		"modus", s.settings.Mode, "tags", s.settings.SortedTags(),
		"entfernen_ohne_tag", s.settings.RemoveUntagged)

	for {
		if err := s.SyncOnce(ctx); err != nil {
			s.log.Error("firewall-tag-abgleich fehlgeschlagen", "fehler", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// SyncOnce prüft einmal alle zuständigen Gäste. Ein Fehler an einem einzelnen
// Gast bricht die übrigen nicht ab.
func (s *Syncer) SyncOnce(ctx context.Context) error {
	guests, err := s.client.ListGuests(ctx)
	if err != nil {
		return err
	}

	var failed int
	for _, guest := range guests {
		if guest.Template != 0 || !s.ownNode(guest.Node) {
			continue
		}
		if err := s.syncGuest(ctx, guest); err != nil {
			s.log.Error("firewall-tag-abgleich am gast fehlgeschlagen",
				"node", guest.Node, "art", guest.Kind, "vmid", guest.VMID, "name", guest.Name, "fehler", err)
			failed++
		}
	}

	if failed == 0 {
		s.initialScanDone = true
	}
	if failed > 0 {
		return fmt.Errorf("%d gäste konnten im firewall-abgleich nicht geprüft werden", failed)
	}
	return nil
}

func (s *Syncer) syncGuest(ctx context.Context, guest proxmox.Guest) error {
	key := guestKey{node: guest.Node, kind: guest.Kind, vmid: guest.VMID}
	log := s.log.With("node", guest.Node, "art", guest.Kind, "vmid", guest.VMID, "name", guest.Name)

	matches := s.matchingTags(guest)
	if len(matches) > 1 {
		log.Warn("gast trägt mehrere firewall-tags — übersprungen, bitte auf einen beschränken", "tags", matches)
		return nil
	}
	if len(matches) == 0 {
		if !s.settings.RemoveUntagged || (s.initialScanDone && !s.managed[key]) {
			return nil
		}
		if err := s.cleanupManagedRules(ctx, guest, log); err != nil {
			return err
		}
		delete(s.managed, key)
		return nil
	}

	tag := matches[0]
	profile := s.settings.Tags[tag]
	if err := s.applyProfile(ctx, guest, tag, profile, log); err != nil {
		return err
	}
	s.managed[key] = true
	return nil
}

func (s *Syncer) matchingTags(guest proxmox.Guest) []string {
	var found []string
	seen := map[string]bool{}
	for _, tag := range guest.TagList() {
		if _, ok := s.settings.Tags[tag]; ok && !seen[tag] {
			seen[tag] = true
			found = append(found, tag)
		}
	}
	sort.Strings(found)
	return found
}

func (s *Syncer) applyProfile(
	ctx context.Context, guest proxmox.Guest, tag string, profile TagProfile, log *slog.Logger,
) error {
	if profile.EnsureNIC() {
		if err := s.ensureNICFirewall(ctx, guest, tag, log); err != nil {
			return err
		}
	}
	if err := s.ensureOptions(ctx, guest, tag, profile, log); err != nil {
		return err
	}
	return s.ensureGroupRule(ctx, guest, tag, profile.Group, log)
}

func (s *Syncer) ensureNICFirewall(
	ctx context.Context, guest proxmox.Guest, tag string, log *slog.Logger,
) error {
	cfg, err := s.client.GuestConfig(ctx, guest.Node, guest.Kind, guest.VMID)
	if err != nil {
		return err
	}

	updates := map[string]string{}
	for key, val := range cfg {
		if !nicKeyPattern.MatchString(key) {
			continue
		}
		updated, changed := setNICFirewallEnabled(val)
		if changed {
			updates[key] = updated
		}
	}
	if len(updates) == 0 {
		return nil
	}

	if s.settings.Mode == mode.Report {
		log.Info("würde firewall=1 an netzwerkkarten setzen", "tag", tag, "karten", sortedKeys(updates))
		return nil
	}
	log.Info("setze firewall=1 an netzwerkkarten", "tag", tag, "karten", sortedKeys(updates))
	return s.client.UpdateGuestConfig(ctx, guest.Node, guest.Kind, guest.VMID, updates)
}

func (s *Syncer) ensureOptions(
	ctx context.Context, guest proxmox.Guest, tag string, profile TagProfile, log *slog.Logger,
) error {
	current, err := s.client.GuestFirewallOptions(ctx, guest.Node, guest.Kind, guest.VMID)
	if err != nil {
		return err
	}

	diff := diffFirewallOptions(current, profile)
	if len(diff) == 0 {
		return nil
	}

	if s.settings.Mode == mode.Report {
		log.Info("würde firewall-optionen anpassen", "tag", tag, "felder", diff)
		return nil
	}
	log.Info("passe firewall-optionen an", "tag", tag, "felder", diff)
	return s.client.UpdateGuestFirewallOptions(ctx, guest.Node, guest.Kind, guest.VMID, diff)
}

func (s *Syncer) ensureGroupRule(
	ctx context.Context, guest proxmox.Guest, tag, group string, log *slog.Logger,
) error {
	rules, err := s.client.GuestFirewallRules(ctx, guest.Node, guest.Kind, guest.VMID)
	if err != nil {
		return err
	}

	marker := commentPrefix + tag
	desiredPos := -1
	for _, r := range rules {
		if r.Type == "group" && r.Action == group && r.Enable == 1 && r.Comment == marker {
			desiredPos = r.Pos
			break
		}
	}

	// Neue Gruppe immer VOR dem Löschen einer alten anlegen, damit beim
	// Tag-Wechsel kein ungeschütztes Zeitfenster entsteht. Proxmox fügt neue
	// Regeln immer an Position 0 ein — deshalb direkt ans Ende verschieben,
	// damit manuelle Ausnahmen darüber Vorrang behalten.
	if desiredPos < 0 {
		if s.settings.Mode == mode.Report {
			log.Info("würde sicherheitsgruppe anhängen", "tag", tag, "gruppe", group)
			return s.deleteStaleManaged(ctx, guest, rules, marker, group, log)
		}
		log.Info("hänge sicherheitsgruppe an", "tag", tag, "gruppe", group)
		fields := map[string]string{
			"type":    "group",
			"action":  group,
			"enable":  "1",
			"comment": marker,
		}
		if err := s.client.AddGuestFirewallRule(ctx, guest.Node, guest.Kind, guest.VMID, fields); err != nil {
			return err
		}
		if len(rules) > 0 {
			// Nach dem Einfügen hat die Liste len(rules)+1 Einträge; moveto >= Länge
			// hängt die Regel in Proxmox sauber ans Ende an.
			if err := s.client.MoveGuestFirewallRule(ctx, guest.Node, guest.Kind, guest.VMID, 0, len(rules)+1); err != nil {
				return err
			}
		}
		// Live-Positionen neu laden, bevor alte verwaltete Regeln gelöscht werden.
		rules, err = s.client.GuestFirewallRules(ctx, guest.Node, guest.Kind, guest.VMID)
		if err != nil {
			return err
		}
	}

	if err := s.deleteStaleManaged(ctx, guest, rules, marker, group, log); err != nil {
		return err
	}

	// Sicherstellen, dass die gewünschte Gruppe auch nach manuellen Änderungen
	// am Ende der Liste steht.
	if s.settings.Mode == mode.Enforce && desiredPos >= 0 && desiredPos < len(rules)-1 {
		rules, err = s.client.GuestFirewallRules(ctx, guest.Node, guest.Kind, guest.VMID)
		if err != nil {
			return err
		}
		for _, r := range rules {
			if r.Type == "group" && r.Action == group && r.Enable == 1 && r.Comment == marker && r.Pos < len(rules)-1 {
				log.Info("verschiebe sicherheitsgruppe ans ende", "tag", tag, "gruppe", group, "von", r.Pos)
				return s.client.MoveGuestFirewallRule(ctx, guest.Node, guest.Kind, guest.VMID, r.Pos, len(rules))
			}
		}
	}
	return nil
}

func (s *Syncer) deleteStaleManaged(
	ctx context.Context, guest proxmox.Guest, rules []proxmox.FirewallRule,
	keepMarker, keepGroup string, log *slog.Logger,
) error {
	var keepSeen bool
	var stalePos []int
	for _, r := range rules {
		if r.Type == "group" && r.Action == keepGroup && r.Enable == 1 && r.Comment == keepMarker {
			if !keepSeen {
				keepSeen = true
				continue
			}
			stalePos = append(stalePos, r.Pos)
			continue
		}
		if strings.HasPrefix(r.Comment, commentPrefix) {
			stalePos = append(stalePos, r.Pos)
		}
	}
	return s.deletePositions(ctx, guest, stalePos, log)
}

func (s *Syncer) cleanupManagedRules(ctx context.Context, guest proxmox.Guest, log *slog.Logger) error {
	rules, err := s.client.GuestFirewallRules(ctx, guest.Node, guest.Kind, guest.VMID)
	if err != nil {
		return err
	}

	var positions []int
	for _, r := range rules {
		if strings.HasPrefix(r.Comment, commentPrefix) {
			positions = append(positions, r.Pos)
		}
	}
	return s.deletePositions(ctx, guest, positions, log)
}

// deletePositions löscht in absteigender Reihenfolge der Positionen, weil
// Proxmox nach jedem Löschen alle nachfolgenden Positionen um eins verschiebt.
func (s *Syncer) deletePositions(
	ctx context.Context, guest proxmox.Guest, positions []int, log *slog.Logger,
) error {
	if len(positions) == 0 {
		return nil
	}
	sort.Sort(sort.Reverse(sort.IntSlice(positions)))

	for _, pos := range positions {
		if s.settings.Mode == mode.Report {
			log.Info("würde verwaltete firewall-regel entfernen", "pos", pos)
			continue
		}
		log.Info("entferne verwaltete firewall-regel", "pos", pos)
		if err := s.client.DeleteGuestFirewallRule(ctx, guest.Node, guest.Kind, guest.VMID, pos); err != nil {
			return err
		}
	}
	return nil
}

func diffFirewallOptions(cur proxmox.FirewallOptions, p TagProfile) map[string]string {
	diff := map[string]string{}
	if cur.Enable == nil || *cur.Enable != 1 {
		diff["enable"] = "1"
	}
	if p.PolicyIn != "" && !strings.EqualFold(cur.PolicyIn, p.PolicyIn) {
		diff["policy_in"] = p.PolicyIn
	}
	if p.PolicyOut != "" && !strings.EqualFold(cur.PolicyOut, p.PolicyOut) {
		diff["policy_out"] = p.PolicyOut
	}
	diffBoolOpt(diff, "macfilter", cur.MACFilter, p.MACFilter)
	diffBoolOpt(diff, "ipfilter", cur.IPFilter, p.IPFilter)
	diffBoolOpt(diff, "dhcp", cur.DHCP, p.DHCP)
	diffBoolOpt(diff, "ndp", cur.NDP, p.NDP)
	diffBoolOpt(diff, "radv", cur.RADV, p.RADV)
	return diff
}

func diffBoolOpt(diff map[string]string, key string, cur *int, want *bool) {
	if want == nil {
		return
	}
	target := 0
	if *want {
		target = 1
	}
	if cur == nil || *cur != target {
		diff[key] = strconv.Itoa(target)
	}
}

// setNICFirewallEnabled ergänzt oder schaltet firewall=1 in einer Proxmox-
// Netzwerkkarten-Zeile ("virtio=...,bridge=vmnetz,mtu=1370") um.
func setNICFirewallEnabled(raw string) (string, bool) {
	parts := strings.Split(raw, ",")
	for i, part := range parts {
		k, v, ok := strings.Cut(part, "=")
		if !ok || strings.TrimSpace(k) != "firewall" {
			continue
		}
		if strings.TrimSpace(v) == "1" {
			return raw, false
		}
		parts[i] = "firewall=1"
		return strings.Join(parts, ","), true
	}
	if raw == "" {
		return "firewall=1", true
	}
	return raw + ",firewall=1", true
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
