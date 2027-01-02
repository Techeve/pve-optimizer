// Package atomicfile schreibt Dateien über eine eindeutige temporäre Datei
// im Zielverzeichnis, synchronisiert sie auf die Platte und übernimmt sie
// atomar per Rename. So hinterlässt ein Absturz oder ein paralleler Aufruf
// (etwa -sweep neben dem Dienst) nie eine halbe Zustandsdatei.
package atomicfile

import (
	"fmt"
	"os"
	"path/filepath"
)

// Write legt fehlende Verzeichnisse an und schreibt data atomar nach path.
func Write(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("verzeichnis anlegen: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("temporäre datei anlegen: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("schreiben: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("rechte setzen: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("synchronisieren: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("schließen: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("übernehmen: %w", err)
	}
	cleanup = false
	return nil
}
