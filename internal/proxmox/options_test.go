package proxmox

import (
	"encoding/json"
	"testing"
)

func TestOptionsBandwidthLimits(t *testing.T) {
	cases := []struct {
		name      string
		json      string
		want      map[string]bool // Vorgang -> greift eine Grenze
		wantCount int
	}{
		{"keine Einstellung", `{}`, map[string]bool{"clone": false}, 0},
		{"null", `{"bwlimit": null}`, map[string]bool{"restore": false}, 0},
		// So liefert Proxmox VE 9 den Wert (pvesh get /cluster/options).
		{"Zeichenkette nur default", `{"bwlimit": "default=153600"}`, map[string]bool{"clone": true, "restore": true}, 1},
		{"Zeichenkette mehrere", `{"bwlimit": "restore=51200,migration=102400"}`, map[string]bool{"restore": true, "migration": true, "clone": false}, 2},
		{"Zeichenkette mit Leerzeichen", `{"bwlimit": "clone=1000, move=2000"}`, map[string]bool{"clone": true, "move": true, "restore": false}, 2},
		{"Objekt mit Zahl", `{"bwlimit": {"default": 153600}}`, map[string]bool{"migration": true}, 1},
		{"Objekt mit Zeichenkette", `{"bwlimit": {"restore": "51200"}}`, map[string]bool{"restore": true, "clone": false}, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var o Options
			if err := json.Unmarshal([]byte(c.json), &o); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if len(o.BandwidthLimits) != c.wantCount {
				t.Fatalf("anzahl grenzen = %d, erwartet %d (%v)", len(o.BandwidthLimits), c.wantCount, o.BandwidthLimits)
			}
			for op, want := range c.want {
				if got := o.HasBandwidthLimit(op); got != want {
					t.Errorf("HasBandwidthLimit(%q) = %v, erwartet %v", op, got, want)
				}
			}
		})
	}
}

func TestOptionsBandwidthLimitsKaputt(t *testing.T) {
	for _, text := range []string{`{"bwlimit": "default"}`, `{"bwlimit": "=5"}`, `{"bwlimit": 5}`} {
		var o Options
		if err := json.Unmarshal([]byte(text), &o); err == nil {
			t.Errorf("%s: fehler erwartet, bekam %v", text, o.BandwidthLimits)
		}
	}
}
