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

	// Solo asociamos archivo al tema 1 (el tema 2 no tiene archivos)
	files := []*model.FileItem{
		{ID: 999, MessageID: 10, TopicID: 1, FileName: "Avatar.mkv", FileSize: 1048576},
	}
	store.SetFilesForTopic(1, files)

	// El tema 2 sin archivos NO debe aparecer en GetTopics
	tListInitial := store.GetTopics()
	if len(tListInitial) != 1 || tListInitial[0].Title != "Peliculas 4K" {
		t.Fatalf("se esperaba solo 1 tema con contenido, obtenidos %d", len(tListInitial))
	}

	if _, ok := store.GetTopicByName("Series"); ok {
		t.Fatal("el tema 'Series' sin archivos no debería ser accesible por nombre")
	}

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

	// Solo debe recuperar el tema que tenía archivos
	tList := store2.GetTopics()
	if len(tList) != 1 {
		t.Fatalf("se esperaba 1 tema recuperado con contenido, obtenidos %d", len(tList))
	}

	f, ok := store2.GetFileByNameInTopic(1, "Avatar.mkv")
	if !ok || f.FileSize != 1048576 {
		t.Fatalf("no se recuperó archivo correctamente desde disco")
	}
}

func TestMetadataStoreSyncStateAndPruning(t *testing.T) {
	store := NewMetadataStore("")

	t1 := &model.Topic{ID: 1, Title: "Pelis"}
	t2 := &model.Topic{ID: 2, Title: "Vacio"}

	f1 := &model.FileItem{ID: 101, TopicID: 1, FileName: "Matrix.mkv", FileSize: 2048}

	// Sincronización inicial: t1 tiene archivos, t2 no tiene
	filesMap := map[int][]*model.FileItem{
		1: {f1},
		2: {},
	}
	store.SyncState([]*model.Topic{t1, t2}, filesMap)

	if len(store.GetTopics()) != 1 {
		t.Fatalf("se esperaba solo 1 tema activo, obtenidos %d", len(store.GetTopics()))
	}
	if _, ok := store.GetTopicByName("Vacio"); ok {
		t.Fatal("tema 'Vacio' no debería existir")
	}

	// Siguiente sincronización: ahora t1 se queda sin archivos
	filesMapEmpty := map[int][]*model.FileItem{
		1: {},
	}
	store.SyncState([]*model.Topic{t1}, filesMapEmpty)

	if len(store.GetTopics()) != 0 {
		t.Fatalf("el tema debía haberse eliminado al quedarse sin archivos, quedan %d", len(store.GetTopics()))
	}
	if _, ok := store.GetTopicByName("Pelis"); ok {
		t.Fatal("el tema 'Pelis' no debería ser accesible tras vaciarse")
	}
}
