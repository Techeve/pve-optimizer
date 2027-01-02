package report

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"pve-optimizer/internal/atomicfile"
)

// state merkt sich, wann der letzte Bericht hinausging. Auf der Platte,
// damit ein Update des Dienstes den Rhythmus nicht von vorn beginnen lässt
// — sonst käme nach jedem Paketwechsel eine Mail.
type state struct {
	path     string
	LastSent int64 `json:"last_sent"`
}

func loadState(path string) (*state, error) {
	loaded := &state{path: path}

	data, err := os.ReadFile(path) //nolint:gosec // der Pfad kommt aus der Konfiguration
	if errors.Is(err, fs.ErrNotExist) {
		return loaded, nil
	}
	if err != nil {
		return nil, fmt.Errorf("zeitpunkt des berichts lesen: %w", err)
	}
	if err := json.Unmarshal(data, loaded); err != nil {
		return nil, fmt.Errorf("zeitpunkt des berichts auswerten: %w", err)
	}
	return loaded, nil
}

func (s *state) lastSent() time.Time {
	if s.LastSent == 0 {
		return time.Time{}
	}
	return time.Unix(s.LastSent, 0)
}

func (s *state) setLastSent(when time.Time) { s.LastSent = when.Unix() }

// save schreibt atomar über eine temporäre Datei, damit ein Absturz mitten im
// Schreiben keinen halben Stand hinterlässt.
func (s *state) save() error {
	data, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("zeitpunkt des berichts kodieren: %w", err)
	}
	if err := atomicfile.Write(s.path, data, 0o640); err != nil {
		return fmt.Errorf("zeitpunkt des berichts speichern: %w", err)
	}
	return nil
}
