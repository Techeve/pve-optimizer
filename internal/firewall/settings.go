// Package firewall weist VMs und Containern anhand von Proxmox-Tags
// automatisch zentrale Sicherheitsgruppen (Security Groups) und passende
// Firewall-Optionen zu.
//
// Pro Cluster oder Node können beliebig viele Firewall-Tags gepflegt werden,
// die jeweils auf eine andere Sicherheitsgruppe zeigen. Ein einzelner Gast
// darf höchstens einen dieser Firewall-Tags tragen; bei mehreren bricht der
// Dienst für diesen Gast mit einer Warnung ab, statt still zu raten.
//
// Von Hand angelegte Ausnahmen am Gast (etwa Port 80/443 hinein oder NAS
// hinaus) bleiben immer erhalten: Die verwaltete Gruppe wird am Ende der
// Regelliste angehängt und trägt den Kommentar "pve-optimizer:tag=<tag>".
package firewall

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"pve-optimizer/internal/mode"
)

// groupNamePattern entspricht der Namensregel von Proxmox VE für
// Sicherheitsgruppen ([A-Za-z][A-Za-z0-9_-]+).
var groupNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]+$`)

var validPolicies = map[string]bool{
	"ACCEPT": true,
	"DROP":   true,
	"REJECT": true,
}

// Settings ist die Konfiguration des Firewall-Tag-Abgleichs.
type Settings struct {
	// Mode bestimmt, wie weit der Abgleich geht: off, report oder enforce.
	Mode mode.Mode `yaml:"mode"`
	// RemoveUntagged entfernt von pve-optimizer gesetzte Gruppen wieder,
	// sobald der Gast keinen passenden Firewall-Tag mehr trägt.
	RemoveUntagged bool `yaml:"remove_untagged"`
	// Tags ordnet jedem Proxmox-Tag (Kleinschreibung) eine Sicherheitsgruppe
	// samt Firewall-Optionen zu.
	Tags map[string]TagProfile `yaml:"tags"`
}

// TagProfile beschreibt, welche Sicherheitsgruppe und Gast-Optionen ein
// einzelner Proxmox-Tag erzwingt.
type TagProfile struct {
	// Group ist der Name der Proxmox-Sicherheitsgruppe im Rechenzentrum.
	Group string `yaml:"group"`
	// PolicyIn und PolicyOut setzen bei Bedarf policy_in / policy_out
	// (ACCEPT, DROP oder REJECT). Leer lässt den vorhandenen Wert stehen.
	PolicyIn  string `yaml:"policy_in"`
	PolicyOut string `yaml:"policy_out"`
	// Optionale boolesche Gast-Firewall-Optionen. nil heißt: unverändert lassen.
	MACFilter *bool `yaml:"macfilter"`
	IPFilter  *bool `yaml:"ipfilter"`
	DHCP      *bool `yaml:"dhcp"`
	NDP       *bool `yaml:"ndp"`
	RADV      *bool `yaml:"radv"`
	// EnsureNICFirewall sorgt dafür, dass alle Netzwerkkarten (net0, ...)
	// des Gastes firewall=1 tragen. Vorgabe ist true, weil die Proxmox-
	// Gastfirewall ohne dieses Flag an der Karte wirkungslos bleibt.
	EnsureNICFirewall *bool `yaml:"ensure_nic_firewall"`
}

// DefaultSettings liefert die sicheren Vorgaben (ausgeschaltet, solange nicht
// ausdrücklich aktiviert).
func DefaultSettings() Settings {
	return Settings{
		Mode:           mode.Off,
		RemoveUntagged: true,
		Tags:           map[string]TagProfile{},
	}
}

// EnsureNIC meldet, ob firewall=1 auf den Netzwerkkarten sichergestellt wird.
func (p TagProfile) EnsureNIC() bool {
	return p.EnsureNICFirewall == nil || *p.EnsureNICFirewall
}

// Check prüft und normalisiert die Konfiguration.
func (s *Settings) Check() error {
	if s.Mode == mode.Off {
		return nil
	}
	if len(s.Tags) == 0 {
		return errors.New("tags fehlt: ohne mindestens einen firewall-tag hätte der abgleich nichts zu tun")
	}

	normalized := make(map[string]TagProfile, len(s.Tags))
	for rawTag, profile := range s.Tags {
		tag := strings.ToLower(strings.TrimSpace(rawTag))
		if tag == "" {
			return errors.New("tags enthält einen leeren tag-namen")
		}
		if strings.ContainsAny(tag, "; \t\r\n") {
			return fmt.Errorf("tags.%s: tag-name darf weder semikolon noch leerzeichen enthalten", rawTag)
		}
		if _, dup := normalized[tag]; dup {
			return fmt.Errorf("tags.%s: doppelter tag (groß-/kleinschreibung wird ignoriert)", rawTag)
		}
		if err := profile.check(tag); err != nil {
			return err
		}
		normalized[tag] = profile
	}
	s.Tags = normalized
	return nil
}

func (p *TagProfile) check(tag string) error {
	if !groupNamePattern.MatchString(p.Group) {
		return fmt.Errorf("tags.%s.group %q ist kein gültiger proxmox-gruppenname", tag, p.Group)
	}
	if p.PolicyIn != "" {
		p.PolicyIn = strings.ToUpper(p.PolicyIn)
		if !validPolicies[p.PolicyIn] {
			return fmt.Errorf("tags.%s.policy_in %q muss ACCEPT, DROP oder REJECT sein", tag, p.PolicyIn)
		}
	}
	if p.PolicyOut != "" {
		p.PolicyOut = strings.ToUpper(p.PolicyOut)
		if !validPolicies[p.PolicyOut] {
			return fmt.Errorf("tags.%s.policy_out %q muss ACCEPT, DROP oder REJECT sein", tag, p.PolicyOut)
		}
	}
	return nil
}

// SortedTags liefert alle konfigurierten Tag-Namen sortiert fürs Protokoll.
func (s Settings) SortedTags() []string {
	tags := make([]string, 0, len(s.Tags))
	for tag := range s.Tags {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	return tags
}
