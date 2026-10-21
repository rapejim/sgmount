package cache

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/model"
)

func TestLRUChunkCache(t *testing.T) {
	// 1 MB cache
	cache := NewMemoryChunkCache(1)

	// Crear 2 chunks de 600 KB cada uno
	chunk1 := make([]byte, 600*1024)
	chunk2 := make([]byte, 600*1024)
	chunk1[0] = 0xAA
	chunk2[0] = 0xBB

	cache.Put(100, 0, chunk1)
	val, ok := cache.Get(100, 0)
	if !ok || val[0] != 0xAA {
		t.Fatal("no se recuperó chunk1")
	}

	// Insertar chunk2 (debe desalojar chunk1 porque 600KB + 600KB > 1MB)
	cache.Put(100, 1, chunk2)

	_, ok = cache.Get(100, 0)
	if ok {
		t.Error("chunk1 debería haber sido desalojado por exceder límite de tamaño")
	}

	val2, ok := cache.Get(100, 1)
	if !ok || val2[0] != 0xBB {
		t.Fatal("no se recuperó chunk2")
	}
}

func TestMetadataStorePersistence(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "sgmount-cache-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	store := NewMetadataStore(tmpDir)

	topics := []*model.Topic{
		{ID: 1, Title: "Peliculas 4K", CreatedAt: time.Now()},
		{ID: 2, Title: "Series", CreatedAt: time.Now()},
	}
	store.SetTopics(topics)

	files := []*model.FileItem{
		{ID: 999, MessageID: 10, TopicID: 1, FileName: "Avatar.mkv", FileSize: 1048576},
	}
	store.SetFilesForTopic(1, files)

	// Guardar a disco
	if err := store.SaveToDisk(); err != nil {
		t.Fatalf("error guardando metadatos: %v", err)
	}

	if _, err := os.Stat(filepath.Join(tmpDir, "metadata.json")); err != nil {
		t.Fatalf("archivo metadata.json no existe tras guardar: %v", err)
	}

	// Cargar en un nuevo store
	store2 := NewMetadataStore(tmpDir)
	if err := store2.LoadFromDisk(); err != nil {
		t.Fatalf("error cargando metadatos: %v", err)
	}

	tList := store2.GetTopics()
	if len(tList) != 2 {
		t.Fatalf("se esperaban 2 temas recuperados, obtenidos %d", len(tList))
	}

	f, ok := store2.GetFileByNameInTopic(1, "Avatar.mkv")
	if !ok || f.FileSize != 1048576 {
		t.Fatalf("no se recuperó archivo correctamente desde disco")
	}
}
