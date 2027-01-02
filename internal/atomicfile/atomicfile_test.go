package atomicfile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteReplacesAtomically(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "sub", "state.json")

	if err := Write(target, []byte(`{"a":1}`), 0o640); err != nil {
		t.Fatalf("erster schreibvorgang: %v", err)
	}
	if err := Write(target, []byte(`{"a":2}`), 0o640); err != nil {
		t.Fatalf("zweiter schreibvorgang: %v", err)
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("lesen: %v", err)
	}
	if string(got) != `{"a":2}` {
		t.Fatalf("inhalt = %q, erwartet %q", got, `{"a":2}`)
	}

	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil {
		t.Fatalf("verzeichnis lesen: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("unerwartete temporäre dateien übrig: %d", len(entries))
	}
}
