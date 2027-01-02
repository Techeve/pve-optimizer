// Package config lädt die Konfiguration des Dienstes und löst auf, welches
// Drosselungsprofil für einen Speicherpool gilt.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"pve-optimizer/internal/advice"
	"pve-optimizer/internal/firewall"
	"pve-optimizer/internal/limits"
	"pve-optimizer/internal/mail"
	"pve-optimizer/internal/mode"
	"pve-optimizer/internal/report"
	"pve-optimizer/internal/rules"
	"pve-optimizer/internal/services"
)

// Mode bestimmt, wie der Dienst mit Proxmox spricht.
type Mode string

const (
	// ModeAPI spricht über HTTPS mit der Cluster-API und sieht damit alle
	// Nodes. Braucht einen API-Token.
	ModeAPI Mode = "api"
	// ModeLocal ruft pvesh auf dem Node auf, auf dem der Dienst läuft.
	// Braucht keinen Token, muss aber auf jedem Node laufen.
	ModeLocal Mode = "local"
)

// Umgebungsvariablen für die Geheimnisse. Die gehören nicht in eine
// Konfigurationsdatei, die neben dem Binary liegt.
const (
	tokenSecretEnv  = "PVE_OPTIMIZER_TOKEN_SECRET"
	smtpPasswordEnv = "PVE_OPTIMIZER_SMTP_PASSWORD"
)

type Config struct {
	Mode         Mode          `yaml:"mode"`
	PollInterval time.Duration `yaml:"poll_interval"`
	DryRun       bool          `yaml:"dry_run"`
	StateFile    string        `yaml:"state_file"`

	// OnlyOwnNode beschränkt den Dienst auf die VMs des Nodes, auf dem er
	// läuft. Nötig, wenn er auf jedem Node läuft: Auch im local-Modus
	// greift pvesh clusterweit zu, ohne diese Grenze würden sich mehrere
	// Instanzen dieselben VMs vornehmen.
	OnlyOwnNode *bool `yaml:"only_own_node"`
	// Node überschreibt den eigenen Node-Namen. Leer bedeutet: der
	// Hostname, unter dem der Node im Cluster geführt wird.
	Node string `yaml:"node"`
	// Host ist der Rechner, auf dem der Dienst tatsächlich läuft. Im
	// local-Modus derselbe wie Node; im api-Modus kann der Dienst
	// anderswo stehen. Der Dienst-Monitor braucht ihn, weil er nur die
	// eigene Maschine sieht. Wird ermittelt, nicht eingestellt.
	Host string `yaml:"-"`

	API      API                       `yaml:"api"`
	Defaults limits.Profile            `yaml:"defaults"`
	Pools    map[string]limits.Profile `yaml:"pools"`

	// Rules sind die Regeln, die clusterweit gelten. Ausgewertet werden
	// sie im Paket rules — jede Regel kennt ihre eigenen Optionen.
	Rules map[string]yaml.Node `yaml:"rules"`
	// Mail ist der Zugang zum Mailserver. Er gilt für den ganzen Dienst —
	// Dienst-Monitor und Bericht teilen ihn sich.
	Mail yaml.Node `yaml:"mail"`

	// Services ist der Dienst-Monitor, der abgestürzte systemd-Dienste
	// des Nodes wieder hochholt.
	Services yaml.Node `yaml:"services"`

	// Advice sind die Prüfungen, die auf ungünstige Einstellungen
	// hinweisen, ohne etwas zu ändern.
	Advice map[string]yaml.Node `yaml:"advice"`

	// Report verschickt in festem Abstand, was die Prüfungen gefunden
	// haben.
	Report yaml.Node `yaml:"report"`

	// FirewallTags weist Gästen anhand von Proxmox-Tags automatisch
	// Sicherheitsgruppen und Firewall-Optionen zu.
	FirewallTags yaml.Node `yaml:"firewall_tags"`

	// Nodes weicht davon ab, je Node. Genannt wird nur, was anders ist.
	Nodes map[string]NodeSettings `yaml:"nodes"`
}

// Node ist die Abweichung eines einzelnen Nodes. Alles, was hier fehlt,
// gilt so, wie es clusterweit eingestellt ist.
type NodeSettings struct {
	Rules        map[string]yaml.Node      `yaml:"rules"`
	Defaults     limits.Profile            `yaml:"defaults"`
	Pools        map[string]limits.Profile `yaml:"pools"`
	Services     yaml.Node                 `yaml:"services"`
	Advice       map[string]yaml.Node      `yaml:"advice"`
	Mail         yaml.Node                 `yaml:"mail"`
	Report       yaml.Node                 `yaml:"report"`
	FirewallTags yaml.Node                 `yaml:"firewall_tags"`
}

type API struct {
	URL                string `yaml:"url"`
	TokenID            string `yaml:"token_id"`
	TokenSecret        string `yaml:"token_secret"`
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify"`
}

// Load liest die Konfigurationsdatei, füllt Vorgabewerte und prüft sie.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("konfiguration lesen: %w", err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("konfiguration auswerten: %w", err)
	}

	if err := applyDefaults(&cfg); err != nil {
		return nil, err
	}

	if secret := os.Getenv(tokenSecretEnv); secret != "" {
		cfg.API.TokenSecret = secret
	}

	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func applyDefaults(cfg *Config) error {
	if cfg.Mode == "" {
		cfg.Mode = ModeLocal
	}
	if cfg.PollInterval == 0 {
		cfg.PollInterval = 30 * time.Second
	}
	if cfg.StateFile == "" {
		cfg.StateFile = "/var/lib/pve-optimizer/state.json"
	}
	if cfg.Pools == nil {
		cfg.Pools = map[string]limits.Profile{}
	}

	// Wer lokal läuft, läuft typischerweise auf jedem Node — dann muss sich
	// jede Instanz auf ihren eigenen beschränken. Über die Cluster-API
	// genügt dagegen eine Installation für alle.
	if cfg.OnlyOwnNode == nil {
		restrict := cfg.Mode == ModeLocal
		cfg.OnlyOwnNode = &restrict
	}

	hostname, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("eigenen node-namen ermitteln: %w", err)
	}
	cfg.Host = hostname
	if *cfg.OnlyOwnNode && cfg.Node == "" {
		cfg.Node = hostname
	}
	return nil
}

func (c *Config) validate() error {
	if c.Mode != ModeAPI && c.Mode != ModeLocal {
		return fmt.Errorf("mode muss %q oder %q sein, ist %q", ModeAPI, ModeLocal, c.Mode)
	}
	if c.PollInterval < time.Second {
		return fmt.Errorf("poll_interval muss mindestens 1s sein, ist %s", c.PollInterval)
	}
	if len(c.Defaults) == 0 {
		return fmt.Errorf("defaults fehlt: ohne Standardprofil bliebe ein unbekannter pool ungedrosselt")
	}
	if err := validateProfile("defaults", c.Defaults); err != nil {
		return err
	}
	for name, profile := range c.Pools {
		if strings.Contains(name, ":") {
			return fmt.Errorf("pools.%s: profile je node stehen unter nodes.<node>.pools.<pool>", name)
		}
		if err := validateProfile("pools."+name, profile); err != nil {
			return err
		}
	}
	if err := c.validateNodes(); err != nil {
		return err
	}
	if err := c.validateRules(); err != nil {
		return err
	}
	if err := c.validateServices(); err != nil {
		return err
	}
	if err := c.validateAdvice(); err != nil {
		return err
	}
	if err := c.validateMail(); err != nil {
		return err
	}
	if err := c.validateReport(); err != nil {
		return err
	}
	if err := c.validateFirewallTags(); err != nil {
		return err
	}
	if c.Mode == ModeAPI {
		return c.validateAPI()
	}
	return nil
}

func (c *Config) validateNodes() error {
	for node, settings := range c.Nodes {
		context := "nodes." + node
		if len(settings.Defaults) > 0 {
			if err := validateProfile(context+".defaults", settings.Defaults); err != nil {
				return err
			}
		}
		for name, profile := range settings.Pools {
			if err := validateProfile(context+".pools."+name, profile); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateRules baut die Regeln einmal für jeden genannten Node durch.
// Ein Tippfehler in einem Regelnamen oder einer Option soll den Dienst
// beim Start abbrechen lassen und nicht erst dann auffallen, wenn die
// gemeinte Regel monatelang stillschweigend aus war.
func (c *Config) validateRules() error {
	if _, err := c.RulesFor(""); err != nil {
		return err
	}
	for node := range c.Nodes {
		if _, err := c.RulesFor(node); err != nil {
			return fmt.Errorf("nodes.%s: %w", node, err)
		}
	}
	return nil
}

// validateServices baut den Monitor einmal für jeden genannten Node
// durch — aus demselben Grund wie validateRules.
func (c *Config) validateServices() error {
	if _, err := c.ServicesFor(""); err != nil {
		return err
	}
	for node := range c.Nodes {
		if _, err := c.ServicesFor(node); err != nil {
			return fmt.Errorf("nodes.%s: %w", node, err)
		}
	}
	return nil
}

// validateAdvice baut die Prüfungen einmal für jeden genannten Node durch
// — aus demselben Grund wie validateRules.
func (c *Config) validateAdvice() error {
	if _, err := c.AdviceFor(""); err != nil {
		return err
	}
	for node := range c.Nodes {
		if _, err := c.AdviceFor(node); err != nil {
			return fmt.Errorf("nodes.%s: %w", node, err)
		}
	}
	return nil
}

// validateMail baut den Zugang einmal für jeden genannten Node durch.
func (c *Config) validateMail() error {
	if _, err := c.MailFor(""); err != nil {
		return err
	}
	for node := range c.Nodes {
		if _, err := c.MailFor(node); err != nil {
			return fmt.Errorf("nodes.%s: %w", node, err)
		}
	}
	return nil
}

// validateReport baut den Bericht einmal für jeden genannten Node durch.
func (c *Config) validateReport() error {
	if _, err := c.ReportFor(""); err != nil {
		return err
	}
	for node := range c.Nodes {
		if _, err := c.ReportFor(node); err != nil {
			return fmt.Errorf("nodes.%s: %w", node, err)
		}
	}
	return nil
}

// validateFirewallTags baut den Firewall-Tag-Abgleich einmal für jeden
// genannten Node durch.
func (c *Config) validateFirewallTags() error {
	if _, err := c.FirewallTagsFor(""); err != nil {
		return err
	}
	for node := range c.Nodes {
		if _, err := c.FirewallTagsFor(node); err != nil {
			return fmt.Errorf("nodes.%s: %w", node, err)
		}
	}
	return nil
}

func (c *Config) validateAPI() error {
	switch {
	case c.API.URL == "":
		return fmt.Errorf("api.url fehlt, wird für mode %q gebraucht", ModeAPI)
	case c.API.TokenID == "":
		return fmt.Errorf("api.token_id fehlt, wird für mode %q gebraucht", ModeAPI)
	case c.API.TokenSecret == "":
		return fmt.Errorf("api-token-secret fehlt: in der konfiguration oder über %s setzen", tokenSecretEnv)
	}
	return nil
}

// validateProfile weist unbekannte Schlüssel ab. Ein Tippfehler wie
// "mpbs_rd" würde sonst stillschweigend ignoriert und die Platte bliebe
// ungedrosselt.
func validateProfile(context string, profile limits.Profile) error {
	known := map[string]bool{}
	for _, key := range limits.Keys {
		known[key] = true
	}
	for key, value := range profile {
		if !known[key] {
			return fmt.Errorf("%s: unbekannter schlüssel %q", context, key)
		}
		if value < 0 {
			return fmt.Errorf("%s.%s: wert darf nicht negativ sein", context, key)
		}
	}
	if err := limits.CheckProfile(profile); err != nil {
		return fmt.Errorf("%s: %w", context, err)
	}
	return nil
}

// ProfileFor liefert das Profil für einen Speicherpool auf einem Node.
// Gesucht wird von speziell nach allgemein:
//
//	nodes.<node>.pools.<pool>   dieser Pool auf diesem Node
//	pools.<pool>                dieser Pool auf allen Nodes
//	nodes.<node>.defaults       alles Übrige auf diesem Node
//	defaults                    alles Übrige
//
// Die erste Stufe ist nötig, weil gleichnamige Pools auf verschiedenen
// Nodes auf völlig unterschiedlicher Hardware liegen können. Der zweite
// Rückgabewert nennt die Fundstelle — nützlich fürs Protokoll.
func (c *Config) ProfileFor(node, storage string) (limits.Profile, string) {
	settings := c.Nodes[node]

	if profile, found := settings.Pools[storage]; found {
		return profile, "nodes." + node + ".pools." + storage
	}
	if profile, found := c.Pools[storage]; found {
		return profile, "pools." + storage
	}
	if len(settings.Defaults) > 0 {
		return settings.Defaults, "nodes." + node + ".defaults"
	}
	return c.Defaults, "defaults"
}

// RulesFor baut die Regeln für einen Node: die clusterweiten Einstellungen,
// darüber die Abweichung dieses Nodes.
//
// Ein Probelauf wirkt hier und nicht in den Regeln selbst: dry_run senkt
// jede scharfe Regel auf "report" ab, protokolliert wird also alles,
// geschrieben nichts.
func (c *Config) RulesFor(node string) (rules.Set, error) {
	set, err := rules.Build(c.Rules, c.Nodes[node].Rules)
	if err != nil {
		return nil, err
	}
	if c.DryRun {
		return set.ReportOnly(), nil
	}
	return set, nil
}

// RestrictedToOwnNode meldet, ob sich der Dienst auf den eigenen Node
// beschränkt.
func (c *Config) RestrictedToOwnNode() bool {
	return c.OnlyOwnNode != nil && *c.OnlyOwnNode
}

// ServicesFor baut den Dienst-Monitor für einen Node: die clusterweiten
// Einstellungen, darüber die Abweichung dieses Nodes. Überschrieben wird
// nur, was der Node tatsächlich nennt.
//
// Ein Probelauf wirkt hier genauso wie bei den Regeln: dry_run senkt den
// Monitor auf "report" ab, er meldet den Absturz dann nur ins Protokoll
// und startet nichts neu.
func (c *Config) ServicesFor(node string) (services.Settings, error) {
	settings := services.DefaultSettings()
	for _, layer := range []yaml.Node{c.Services, c.Nodes[node].Services} {
		if layer.IsZero() {
			continue
		}
		// Bis v0.5.x stand der Mailzugang hier. Ihn stillschweigend zu
		// überlesen hieße: Der Dienst läuft, und die Warnung, für die er
		// da ist, kommt nie an.
		if hasKey(layer, "mail") {
			return services.Settings{}, errors.New(
				"services.mail gibt es nicht mehr — der mailzugang steht jetzt unter \"mail:\" auf oberster ebene," +
					" weil ihn auch der bericht braucht")
		}
		if err := decodeStrict(layer, &settings); err != nil {
			return services.Settings{}, fmt.Errorf("services: %w", err)
		}
	}

	if c.DryRun && settings.Mode == mode.Enforce {
		settings.Mode = mode.Report
	}
	if err := settings.Check(); err != nil {
		return services.Settings{}, fmt.Errorf("services: %w", err)
	}
	return settings, nil
}

// AdviceFor baut die Prüfungen für einen Node: die clusterweiten
// Einstellungen, darüber die Abweichung dieses Nodes.
//
// dry_run wirkt hier bewusst nicht: Eine Empfehlung ändert ohnehin nichts,
// ein Probelauf hätte nichts abzuschwächen.
func (c *Config) AdviceFor(node string) (advice.Set, error) {
	return advice.Build(c.Advice, c.Nodes[node].Advice)
}

// MonitoredNode ist der Name, unter dem der Dienst-Monitor arbeitet.
// Üblicherweise der eigene Node; bleibt der im api-Modus offen, der
// Rechner selbst — der Monitor sieht ohnehin nur die eigene Maschine.
func (c *Config) MonitoredNode() string {
	if c.Node != "" {
		return c.Node
	}
	return c.Host
}

// ReportFor baut den Bericht für einen Node: die clusterweite
// Einstellung, darüber die Abweichung dieses Nodes.
//
// Ein Probelauf wirkt hier wie überall: dry_run senkt den Bericht auf
// "report" ab — die Befunde stehen dann im Protokoll, verschickt wird
// nichts.
func (c *Config) ReportFor(node string) (report.Settings, error) {
	settings := report.DefaultSettings()
	for _, layer := range []yaml.Node{c.Report, c.Nodes[node].Report} {
		if layer.IsZero() {
			continue
		}
		if err := decodeStrict(layer, &settings); err != nil {
			return report.Settings{}, fmt.Errorf("report: %w", err)
		}
	}

	if c.DryRun && settings.Mode == mode.Enforce {
		settings.Mode = mode.Report
	}
	if err := settings.Check(); err != nil {
		return report.Settings{}, fmt.Errorf("report: %w", err)
	}
	return settings, nil
}

// FirewallTagsFor baut den Firewall-Tag-Abgleich für einen Node: die
// clusterweite Einstellung, darüber die Abweichung dieses Nodes.
//
// Ein Probelauf (dry_run) senkt den Abgleich wie alle anderen Regeln auf
// "report" ab.
func (c *Config) FirewallTagsFor(node string) (firewall.Settings, error) {
	settings := firewall.DefaultSettings()
	for _, layer := range []yaml.Node{c.FirewallTags, c.Nodes[node].FirewallTags} {
		if layer.IsZero() {
			continue
		}
		if err := decodeStrict(layer, &settings); err != nil {
			return firewall.Settings{}, fmt.Errorf("firewall_tags: %w", err)
		}
	}

	if c.DryRun && settings.Mode == mode.Enforce {
		settings.Mode = mode.Report
	}
	if err := settings.Check(); err != nil {
		return firewall.Settings{}, fmt.Errorf("firewall_tags: %w", err)
	}
	return settings, nil
}

// MailFor baut den Mailzugang für einen Node: die clusterweite
// Einstellung, darüber die Abweichung dieses Nodes.
//
// Das Passwort kommt aus der Umgebung und nie aus der Datei — die liegt
// neben dem Binary und wird mitkopiert.
func (c *Config) MailFor(node string) (mail.Settings, error) {
	var settings mail.Settings
	for _, layer := range []yaml.Node{c.Mail, c.Nodes[node].Mail} {
		if layer.IsZero() {
			continue
		}
		if err := decodeStrict(layer, &settings); err != nil {
			return mail.Settings{}, fmt.Errorf("mail: %w", err)
		}
	}

	settings.Password = os.Getenv(smtpPasswordEnv)
	if err := settings.Check(c.Host); err != nil {
		return mail.Settings{}, fmt.Errorf("mail: %w", err)
	}
	return settings, nil
}

// Sender ist der Versandweg dieses Nodes — oder einer, der nur
// protokolliert, wenn kein Mailserver eingerichtet ist.
func (c *Config) Sender(node string) (mail.Sender, error) {
	settings, err := c.MailFor(node)
	if err != nil {
		return nil, err
	}
	return mail.NewSender(settings, c.Host), nil
}

// hasKey meldet, ob eine Zuordnung den Schlüssel trägt.
func hasKey(node yaml.Node, name string) bool {
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == name {
			return true
		}
	}
	return false
}

// ServiceStateFile liegt neben dem Stand der Aufgabenliste. Ein eigener
// Schlüssel dafür wäre ein Knopf, an dem niemand je drehen will.
func (c *Config) ServiceStateFile() string {
	return filepath.Join(filepath.Dir(c.StateFile), "services.json")
}

// ReportStateFile liegt aus demselben Grund daneben.
func (c *Config) ReportStateFile() string {
	return filepath.Join(filepath.Dir(c.StateFile), "report.json")
}

// decodeStrict liest einen Abschnitt und weist unbekannte Schlüssel ab,
// auch in Unterabschnitten. Der kurze Weg über yaml.Node.Decode kennt
// kein KnownFields — ein Tippfehler wie "restart_limt" bliebe damit
// unbemerkt und die eingestellte Grenze stillschweigend die Vorgabe.
func decodeStrict(node yaml.Node, target any) error {
	raw, err := yaml.Marshal(&node)
	if err != nil {
		return fmt.Errorf("abschnitt lesen: %w", err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(target); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}
