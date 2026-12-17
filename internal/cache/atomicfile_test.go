package cache

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rapejim/sgmount/internal/model"
)

func perm(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

// SGM-011: carpeta 0700, ficheros 0600, permisos antiguos corregidos y
// temporales eliminados.
func TestCachePermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, metadataFileName)
	if err := os.WriteFile(old, []byte(`{"topics":[],"files":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{metadataFileName + ".tmp", metadataFileName + ".123.tmp"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	store := NewMetadataStore(dir)
	if got := perm(t, dir); got != 0o700 {
		t.Fatalf("carpeta = %#o, quiero 0700", got)
	}
	if got := perm(t, old); got != 0o600 {
		t.Fatalf("metadata.json existente = %#o, quiero 0600", got)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(left) != 0 {
		t.Fatalf("quedan temporales: %v", left)
	}

	store.SyncState([]*model.Topic{{ID: 1, Title: "T"}}, map[int][]*model.FileItem{1: {{ID: 9, MessageID: 1, TopicID: 1, FileName: "a.mkv", FileSize: 1}}})
	if err := store.SaveToDisk(); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSearchCheckpoint(&SearchCheckpoint{Version: 2}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{metadataFileName, searchCheckpointName} {
		if got := perm(t, filepath.Join(dir, name)); got != 0o600 {
			t.Fatalf("%s = %#o, quiero 0600", name, got)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(left) != 0 {
		t.Fatalf("quedan temporales tras guardar: %v", left)
	}

	reloaded := NewMetadataStore(dir)
	if err := reloaded.LoadFromDisk(); err != nil {
		t.Fatal(err)
	}
	if _, ok := reloaded.GetFileByID(9); !ok {
		t.Fatal("no se recargó el fichero guardado")
	}
}

func TestReadCacheFileLimit(t *testing.T) {
	old := maxCacheFileSize
	maxCacheFileSize = 1024
	t.Cleanup(func() { maxCacheFileSize = old })
	path := filepath.Join(t.TempDir(), "grande.json")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxCacheFileSize + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := readCacheFile(path); err == nil {
		t.Fatal("se esperaba error por tamaño")
	}
}

// Un metadata.json truncado (p. ej. tras un corte de luz con versiones
// anteriores) da error al cargar y no deja datos a medias.
func TestLoadTruncatedMetadata(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, metadataFileName), []byte(`{"topics":[{"id":1`), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewMetadataStore(dir)
	if err := store.LoadFromDisk(); err == nil {
		t.Fatal("se esperaba error con JSON truncado")
	}
	if len(store.GetTopics()) != 0 {
		t.Fatal("no debe quedar estado a medias")
	}
}
