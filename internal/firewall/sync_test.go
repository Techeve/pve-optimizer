package firewall

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"testing"

	"pve-optimizer/internal/mode"
	"pve-optimizer/internal/proxmox"
)

type fakeFirewallClient struct {
	guests       []proxmox.Guest
	configs      map[int]map[string]string
	options      map[int]proxmox.FirewallOptions
	rules        map[int][]proxmox.FirewallRule
	actions      []string
	configWrites int
	optWrites    int
	ruleAdds     int
	ruleDeletes  int
}

func newFakeClient(guests ...proxmox.Guest) *fakeFirewallClient {
	return &fakeFirewallClient{
		guests:  guests,
		configs: map[int]map[string]string{},
		options: map[int]proxmox.FirewallOptions{},
		rules:   map[int][]proxmox.FirewallRule{},
	}
}

func (f *fakeFirewallClient) ListGuests(context.Context) ([]proxmox.Guest, error) {
	return f.guests, nil
}

func (f *fakeFirewallClient) GuestConfig(_ context.Context, _ string, _ proxmox.Kind, vmid int) (map[string]string, error) {
	cfg := map[string]string{}
	for k, v := range f.configs[vmid] {
		cfg[k] = v
	}
	return cfg, nil
}

func (f *fakeFirewallClient) UpdateGuestConfig(_ context.Context, _ string, _ proxmox.Kind, vmid int, fields map[string]string) error {
	f.configWrites++
	f.actions = append(f.actions, "cfg")
	if f.configs[vmid] == nil {
		f.configs[vmid] = map[string]string{}
	}
	for k, v := range fields {
		f.configs[vmid][k] = v
	}
	return nil
}

func (f *fakeFirewallClient) GuestFirewallOptions(_ context.Context, _ string, _ proxmox.Kind, vmid int) (proxmox.FirewallOptions, error) {
	return f.options[vmid], nil
}

func (f *fakeFirewallClient) UpdateGuestFirewallOptions(_ context.Context, _ string, _ proxmox.Kind, vmid int, fields map[string]string) error {
	f.optWrites++
	f.actions = append(f.actions, "opts")
	opt := f.options[vmid]
	if v, ok := fields["enable"]; ok {
		n, _ := strconv.Atoi(v)
		opt.Enable = &n
	}
	if v, ok := fields["policy_in"]; ok {
		opt.PolicyIn = v
	}
	if v, ok := fields["policy_out"]; ok {
		opt.PolicyOut = v
	}
	if v, ok := fields["macfilter"]; ok {
		n, _ := strconv.Atoi(v)
		opt.MACFilter = &n
	}
	if v, ok := fields["ipfilter"]; ok {
		n, _ := strconv.Atoi(v)
		opt.IPFilter = &n
	}
	f.options[vmid] = opt
	return nil
}

func (f *fakeFirewallClient) GuestFirewallRules(_ context.Context, _ string, _ proxmox.Kind, vmid int) ([]proxmox.FirewallRule, error) {
	out := make([]proxmox.FirewallRule, len(f.rules[vmid]))
	copy(out, f.rules[vmid])
	return out, nil
}

func (f *fakeFirewallClient) AddGuestFirewallRule(_ context.Context, _ string, _ proxmox.Kind, vmid int, fields map[string]string) error {
	f.ruleAdds++
	f.actions = append(f.actions, "add:"+fields["action"])
	r := proxmox.FirewallRule{
		Type:    fields["type"],
		Action:  fields["action"],
		Enable:  1,
		Comment: fields["comment"],
	}
	// Entspricht exakt Proxmox POST /firewall/rules: fügt immer an Position 0 ein.
	list := append([]proxmox.FirewallRule{r}, f.rules[vmid]...)
	for i := range list {
		list[i].Pos = i
	}
	f.rules[vmid] = list
	return nil
}

func (f *fakeFirewallClient) MoveGuestFirewallRule(_ context.Context, _ string, _ proxmox.Kind, vmid int, pos, moveto int) error {
	f.actions = append(f.actions, "move:"+strconv.Itoa(pos)+"->"+strconv.Itoa(moveto))
	list := f.rules[vmid]
	rule := list[pos]
	var next []proxmox.FirewallRule
	for i, r := range list {
		if i == pos {
			continue
		}
		if i == moveto {
			next = append(next, rule)
		}
		next = append(next, r)
	}
	if moveto >= len(list) {
		next = append(next, rule)
	}
	for i := range next {
		next[i].Pos = i
	}
	f.rules[vmid] = next
	return nil
}

func (f *fakeFirewallClient) DeleteGuestFirewallRule(_ context.Context, _ string, _ proxmox.Kind, vmid int, pos int) error {
	f.ruleDeletes++
	f.actions = append(f.actions, "del:"+strconv.Itoa(pos))
	list := f.rules[vmid]
	list = append(list[:pos], list[pos+1:]...)
	for i := range list {
		list[i].Pos = i
	}
	f.rules[vmid] = list
	return nil
}

func boolPtr(v bool) *bool { return &v }
func discardLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestSettingsCheck(t *testing.T) {
	tests := []struct {
		name    string
		s       Settings
		wantErr bool
	}{
		{
			name: "off ohne tags erlaubt",
			s:    DefaultSettings(),
		},
		{
			name:    "enforce ohne tags abgelehnt",
			s:       Settings{Mode: mode.Enforce},
			wantErr: true,
		},
		{
			name: "mehrere tags gültig und kleingeschrieben",
			s: Settings{
				Mode: mode.Enforce,
				Tags: map[string]TagProfile{
					"VM-Isoliert": {Group: "vmnetz-isoliert", PolicyIn: "drop"},
					"iso-hetzner": {Group: "iso-hetz-voll", PolicyIn: "DROP", PolicyOut: "DROP"},
				},
			},
		},
		{
			name: "ungültiger gruppenname abgelehnt",
			s: Settings{
				Mode: mode.Enforce,
				Tags: map[string]TagProfile{"isoliert": {Group: "123-ungueltig"}},
			},
			wantErr: true,
		},
		{
			name: "ungültige policy abgelehnt",
			s: Settings{
				Mode: mode.Enforce,
				Tags: map[string]TagProfile{"isoliert": {Group: "vmnetz-isoliert", PolicyIn: "BLOCK"}},
			},
			wantErr: true,
		},
		{
			name: "doppelter tag nach kleinschreibung abgelehnt",
			s: Settings{
				Mode: mode.Enforce,
				Tags: map[string]TagProfile{
					"Isoliert": {Group: "a"},
					"isoliert": {Group: "b"},
				},
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.s
			err := s.Check()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Check() err=%v, wantErr=%v", err, tc.wantErr)
			}
		})
	}
}

func TestSyncMultiTagAndManualOverrides(t *testing.T) {
	settings := Settings{
		Mode:           mode.Enforce,
		RemoveUntagged: true,
		Tags: map[string]TagProfile{
			"vm-isoliert": {Group: "vmnetz-isoliert", PolicyIn: "DROP", MACFilter: boolPtr(true)},
			"iso-hetzner": {Group: "iso-hetz-voll", PolicyIn: "DROP", PolicyOut: "DROP", MACFilter: boolPtr(true), IPFilter: boolPtr(true)},
		},
	}
	if err := settings.Check(); err != nil {
		t.Fatal(err)
	}

	client := newFakeClient(
		proxmox.Guest{VMID: 1001, Node: "vmh03", Name: "demo", Kind: proxmox.KindQemu, Tags: "iso-hetzner;produktion"},
		proxmox.Guest{VMID: 5000, Node: "vmh03", Name: "app", Kind: proxmox.KindLXC, Tags: "vm-isoliert"},
		proxmox.Guest{VMID: 5001, Node: "vmh03", Name: "konflikt", Kind: proxmox.KindQemu, Tags: "vm-isoliert;iso-hetzner"},
		proxmox.Guest{VMID: 9000, Node: "vmh03", Name: "tpl", Kind: proxmox.KindQemu, Template: 1, Tags: "vm-isoliert"},
	)
	client.configs[1001] = map[string]string{"net0": "virtio=AA:BB:CC:DD:EE:FF,bridge=isohetz,mtu=1370"}
	client.configs[5000] = map[string]string{"net0": "name=eth0,bridge=vmnetz,firewall=0,ip=dhcp"}
	// Handgeschriebene Ausnahme in Gast 5000 muss oberhalb der Gruppe bleiben!
	client.rules[5000] = []proxmox.FirewallRule{
		{Pos: 0, Type: "out", Action: "ACCEPT", Enable: 1, Comment: "zugriff aufs nas"},
	}

	syncer := New(settings, func(n string) bool { return n == "vmh03" }, client, discardLog())
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}

	// Gast 1001: NIC firewall=1, Optionen gesetzt, Gruppe iso-hetz-voll
	if got := client.configs[1001]["net0"]; got != "virtio=AA:BB:CC:DD:EE:FF,bridge=isohetz,mtu=1370,firewall=1" {
		t.Fatalf("1001 net0 = %q", got)
	}
	if len(client.rules[1001]) != 1 || client.rules[1001][0].Action != "iso-hetz-voll" {
		t.Fatalf("1001 rules = %+v", client.rules[1001])
	}

	// Gast 5000: Manuelle Regel bleibt auf Pos 0, Gruppe hängt auf Pos 1
	if got := client.configs[5000]["net0"]; got != "name=eth0,bridge=vmnetz,firewall=1,ip=dhcp" {
		t.Fatalf("5000 net0 = %q", got)
	}
	if len(client.rules[5000]) != 2 || client.rules[5000][0].Comment != "zugriff aufs nas" || client.rules[5000][1].Action != "vmnetz-isoliert" {
		t.Fatalf("5000 rules = %+v", client.rules[5000])
	}

	// Konflikt-Gast 5001 (2 Firewall-Tags) und Template 9000 dürfen nicht angefasst werden.
	if len(client.rules[5001]) != 0 || len(client.rules[9000]) != 0 {
		t.Fatalf("konflikt/template angefasst: 5001=%+v 9000=%+v", client.rules[5001], client.rules[9000])
	}

	// Zweiter Lauf ohne Änderungen muss komplett idempotent sein (0 Schreibzugriffe).
	prevAdds, prevOpts, prevCfg := client.ruleAdds, client.optWrites, client.configWrites
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("zweiter SyncOnce: %v", err)
	}
	if client.ruleAdds != prevAdds || client.optWrites != prevOpts || client.configWrites != prevCfg {
		t.Fatalf("zweiter lauf war nicht idempotent")
	}
}

func TestSyncTagSwitchAndRemoval(t *testing.T) {
	settings := Settings{
		Mode:           mode.Enforce,
		RemoveUntagged: true,
		Tags: map[string]TagProfile{
			"vm-isoliert": {Group: "vmnetz-isoliert", PolicyIn: "DROP"},
			"vm-web":      {Group: "vmnetz-web", PolicyIn: "DROP"},
		},
	}
	_ = settings.Check()

	client := newFakeClient(
		proxmox.Guest{VMID: 5000, Node: "vmh04", Name: "web", Kind: proxmox.KindQemu, Tags: "vm-isoliert"},
	)
	client.configs[5000] = map[string]string{"net0": "virtio=AA:BB:CC:DD:EE:FF,bridge=vmnetz,firewall=1"}
	client.rules[5000] = []proxmox.FirewallRule{
		{Pos: 0, Type: "in", Action: "ACCEPT", Enable: 1, Comment: "manuelle regel"},
	}

	syncer := New(settings, nil, client, discardLog())
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Tag-Wechsel: erst neue Gruppe anlegen + ans Ende schieben, dann alte löschen.
	client.actions = nil
	client.guests[0].Tags = "vm-web"
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(client.actions) != 3 || client.actions[0] != "add:vmnetz-web" || client.actions[1] != "move:0->3" || client.actions[2] != "del:1" {
		t.Fatalf("reihenfolge beim tag-wechsel = %v, erwartet [add:vmnetz-web move:0->3 del:1]", client.actions)
	}
	if len(client.rules[5000]) != 2 || client.rules[5000][0].Comment != "manuelle regel" || client.rules[5000][1].Action != "vmnetz-web" {
		t.Fatalf("regeln nach wechsel = %+v", client.rules[5000])
	}

	// Tag entfernen: nur verwaltete Regel verschwindet, manuelle bleibt stehen.
	client.guests[0].Tags = ""
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(client.rules[5000]) != 1 || client.rules[5000][0].Comment != "manuelle regel" {
		t.Fatalf("regeln nach tag-entfernung = %+v", client.rules[5000])
	}
}

func TestSyncReportModeMakesNoWrites(t *testing.T) {
	settings := Settings{
		Mode:           mode.Report,
		RemoveUntagged: true,
		Tags: map[string]TagProfile{
			"vm-isoliert": {Group: "vmnetz-isoliert", PolicyIn: "DROP"},
		},
	}
	_ = settings.Check()

	client := newFakeClient(
		proxmox.Guest{VMID: 5000, Node: "vmh04", Name: "web", Kind: proxmox.KindQemu, Tags: "vm-isoliert"},
	)
	client.configs[5000] = map[string]string{"net0": "virtio=AA:BB:CC:DD:EE:FF,bridge=vmnetz"}

	syncer := New(settings, nil, client, discardLog())
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if client.configWrites != 0 || client.optWrites != 0 || client.ruleAdds != 0 || client.ruleDeletes != 0 {
		t.Fatalf("report-modus hat geschrieben: cfg=%d opt=%d add=%d del=%d",
			client.configWrites, client.optWrites, client.ruleAdds, client.ruleDeletes)
	}
}
