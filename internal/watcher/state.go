package watcher

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"pve-optimizer/internal/atomicfile"
)

// State merkt sich, bis wohin die Aufgabenliste bereits abgearbeitet ist.
// Ohne diesen Stand würde der Dienst nach einem Neustart alle noch in der
// Historie stehenden Aufgaben erneut bearbeiten.
type State struct {
	LastEndTime int64 `json:"last_end_time"`
}

// LoadState liest den Stand. Fehlt die Datei, beginnt der Dienst bei der
// aktuellen Zeit — bereits erledigte Aufgaben aus der Vergangenheit sollen
// beim ersten Start nicht nachträglich abgearbeitet werden.
func LoadState(path string) (*State, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &State{LastEndTime: time.Now().Unix()}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stand lesen: %w", err)
	}

	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("stand auswerten: %w", err)
	}
	return &state, nil
}

// Save schreibt den Stand atomar über eine temporäre Datei, damit ein Absturz
// mitten im Schreiben keine halbe Datei hinterlässt.
func (s *State) Save(path string) error {
	data, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("stand kodieren: %w", err)
	}
	if err := atomicfile.Write(path, data, 0o640); err != nil {
		return fmt.Errorf("stand speichern: %w", err)
	}
	return nil
}
