package proxmox

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// APIClient spricht über HTTPS mit der Proxmox-Cluster-API und sieht damit
// alle Nodes auf einmal.
type APIClient struct {
	baseURL string
	token   string
	http    *http.Client
}

// NewAPIClient erzeugt den Client. tokenID hat die Form "user@realm!name".
func NewAPIClient(baseURL, tokenID, tokenSecret string, insecureSkipVerify bool) *APIClient {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if insecureSkipVerify {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // bewusst konfigurierbar für selbstsignierte Proxmox-Zertifikate
	}

	return &APIClient{
		baseURL: strings.TrimSuffix(baseURL, "/") + "/api2/json",
		token:   fmt.Sprintf("PVEAPIToken=%s=%s", tokenID, tokenSecret),
		http:    &http.Client{Timeout: 30 * time.Second, Transport: transport},
	}
}

func (c *APIClient) RecentTasks(ctx context.Context) ([]Task, error) {
	var tasks []Task
	if err := c.request(ctx, http.MethodGet, "/cluster/tasks", nil, &tasks); err != nil {
		return nil, fmt.Errorf("aufgaben abrufen: %w", err)
	}
	return tasks, nil
}

func (c *APIClient) ListGuests(ctx context.Context) ([]Guest, error) {
	// Die Ressourcenart "vm" umfasst bei Proxmox beides, VMs und Container.
	var all []Guest
	if err := c.request(ctx, http.MethodGet, "/cluster/resources?type=vm", nil, &all); err != nil {
		return nil, fmt.Errorf("gastliste abrufen: %w", err)
	}
	return onlyKnownKinds(all), nil
}

func (c *APIClient) GuestConfig(ctx context.Context, node string, kind Kind, vmid int) (map[string]string, error) {
	var raw map[string]json.RawMessage
	if err := c.request(ctx, http.MethodGet, guestPath(node, kind, vmid), nil, &raw); err != nil {
		return nil, fmt.Errorf("konfiguration von %s %d abrufen: %w", kind, vmid, err)
	}
	return decodeConfig(raw), nil
}

const maxResponseBytes = 16 << 20 // 16 MiB Obergrenze gegen unbegrenztes Lesen

func (c *APIClient) UpdateGuestConfig(ctx context.Context, node string, kind Kind, vmid int, fields map[string]string) error {
	form := url.Values{}
	for key, value := range fields {
		form.Set(key, value)
	}
	if err := c.request(ctx, http.MethodPut, guestPath(node, kind, vmid), strings.NewReader(form.Encode()), nil); err != nil {
		return fmt.Errorf("konfiguration von %s %d schreiben: %w", kind, vmid, err)
	}
	return nil
}

func (c *APIClient) GuestFirewallOptions(ctx context.Context, node string, kind Kind, vmid int) (FirewallOptions, error) {
	var opts FirewallOptions
	if err := c.request(ctx, http.MethodGet, guestFirewallOptionsPath(node, kind, vmid), nil, &opts); err != nil {
		return FirewallOptions{}, fmt.Errorf("firewall-optionen von %s %d abrufen: %w", kind, vmid, err)
	}
	return opts, nil
}

func (c *APIClient) UpdateGuestFirewallOptions(ctx context.Context, node string, kind Kind, vmid int, fields map[string]string) error {
	form := url.Values{}
	for key, value := range fields {
		form.Set(key, value)
	}
	if err := c.request(ctx, http.MethodPut, guestFirewallOptionsPath(node, kind, vmid), strings.NewReader(form.Encode()), nil); err != nil {
		return fmt.Errorf("firewall-optionen von %s %d schreiben: %w", kind, vmid, err)
	}
	return nil
}

func (c *APIClient) GuestFirewallRules(ctx context.Context, node string, kind Kind, vmid int) ([]FirewallRule, error) {
	var rules []FirewallRule
	if err := c.request(ctx, http.MethodGet, guestFirewallRulesPath(node, kind, vmid), nil, &rules); err != nil {
		return nil, fmt.Errorf("firewall-regeln von %s %d abrufen: %w", kind, vmid, err)
	}
	return rules, nil
}

func (c *APIClient) AddGuestFirewallRule(ctx context.Context, node string, kind Kind, vmid int, fields map[string]string) error {
	form := url.Values{}
	for key, value := range fields {
		form.Set(key, value)
	}
	if err := c.request(ctx, http.MethodPost, guestFirewallRulesPath(node, kind, vmid), strings.NewReader(form.Encode()), nil); err != nil {
		return fmt.Errorf("firewall-regel an %s %d anlegen: %w", kind, vmid, err)
	}
	return nil
}

func (c *APIClient) MoveGuestFirewallRule(ctx context.Context, node string, kind Kind, vmid int, pos, moveto int) error {
	form := url.Values{}
	form.Set("moveto", fmt.Sprintf("%d", moveto))
	if err := c.request(ctx, http.MethodPut, guestFirewallRulePath(node, kind, vmid, pos), strings.NewReader(form.Encode()), nil); err != nil {
		return fmt.Errorf("firewall-regel %d an %s %d nach %d verschieben: %w", pos, kind, vmid, moveto, err)
	}
	return nil
}

func (c *APIClient) DeleteGuestFirewallRule(ctx context.Context, node string, kind Kind, vmid int, pos int) error {
	if err := c.request(ctx, http.MethodDelete, guestFirewallRulePath(node, kind, vmid, pos), nil, nil); err != nil {
		return fmt.Errorf("firewall-regel %d an %s %d löschen: %w", pos, kind, vmid, err)
	}
	return nil
}

// request führt den Aufruf aus und entpackt das "data"-Feld der Antwort.
// Ist out nil, wird der Rumpf verworfen.
func (c *APIClient) request(ctx context.Context, method, path string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return fmt.Errorf("anfrage bauen: %w", err)
	}
	req.Header.Set("Authorization", c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("anfrage senden: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("antwort lesen: %w", err)
	}
	if len(payload) > maxResponseBytes {
		return fmt.Errorf("proxmox-antwort überschreitet %d bytes", maxResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("proxmox antwortete mit %s: %s", resp.Status, strings.TrimSpace(string(payload)))
	}
	if out == nil {
		return nil
	}

	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return fmt.Errorf("antwort auswerten: %w", err)
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		return fmt.Errorf("nutzdaten auswerten: %w", err)
	}
	return nil
}

func (c *APIClient) NotBackedUp(ctx context.Context) ([]Guest, error) {
	// Proxmox beantwortet die Frage selbst — mitsamt der Feinheiten von
	// "all", "pool" und "exclude" in den Sicherungsaufträgen.
	var guests []Guest
	if err := c.request(ctx, http.MethodGet, "/cluster/backup-info/not-backed-up", nil, &guests); err != nil {
		return nil, fmt.Errorf("ungesicherte gäste abrufen: %w", err)
	}
	return guests, nil
}

func (c *APIClient) Options(ctx context.Context) (Options, error) {
	var options Options
	if err := c.request(ctx, http.MethodGet, "/cluster/options", nil, &options); err != nil {
		return Options{}, fmt.Errorf("rechenzentrums-einstellungen abrufen: %w", err)
	}
	return options, nil
}

func (c *APIClient) ReplicationJobs(ctx context.Context) ([]ReplicationJob, error) {
	var jobs []ReplicationJob
	if err := c.request(ctx, http.MethodGet, "/cluster/replication", nil, &jobs); err != nil {
		return nil, fmt.Errorf("replikationsaufträge abrufen: %w", err)
	}
	return jobs, nil
}

func (c *APIClient) Storages(ctx context.Context) ([]Storage, error) {
	var storages []Storage
	if err := c.request(ctx, http.MethodGet, "/storage", nil, &storages); err != nil {
		return nil, fmt.Errorf("speicher abrufen: %w", err)
	}
	return storages, nil
}

func (c *APIClient) Nodes(ctx context.Context) ([]Node, error) {
	var nodes []Node
	if err := c.request(ctx, http.MethodGet, "/nodes", nil, &nodes); err != nil {
		return nil, fmt.Errorf("nodes abrufen: %w", err)
	}
	return nodes, nil
}

func (c *APIClient) ZFSPools(ctx context.Context, node string) ([]ZFSPool, error) {
	var pools []ZFSPool
	if err := c.request(ctx, http.MethodGet, "/nodes/"+url.PathEscape(node)+"/disks/zfs", nil, &pools); err != nil {
		return nil, fmt.Errorf("zfs-pools von %s abrufen: %w", node, err)
	}
	return pools, nil
}

func (c *APIClient) ZFSPoolStatus(ctx context.Context, node, pool string) (ZFSStatus, error) {
	var status ZFSStatus
	if err := c.request(ctx, http.MethodGet, "/nodes/"+url.PathEscape(node)+"/disks/zfs/"+url.PathEscape(pool), nil, &status); err != nil {
		return ZFSStatus{}, fmt.Errorf("zustand von %s auf %s abrufen: %w", pool, node, err)
	}
	return status, nil
}
