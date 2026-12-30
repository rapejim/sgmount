package fuse

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/model"
)

// Si el mensaje de un documento se borra y el mismo documento queda en otro, el
// montaje debe leer con los datos del mensaje vigente, aunque el kernel ya
// conociera el fichero.
func TestMountReadsFromCurrentMessage(t *testing.T) {
	const size = 8192
	want := bytes.Repeat([]byte{7}, size)
	current := 100
	fetch := func(_ context.Context, file *model.FileItem, part, chunk int) ([]byte, error) {
		if file.MessageID != current {
			return nil, errors.New("mensaje borrado")
		}
		return bytes.Clone(want[part*chunk : min((part+1)*chunk, size)]), nil
	}
	publish := func(store *cache.MetadataStore, message int) {
		store.SyncState([]*model.Topic{{ID: 1, Title: "Peli"}}, map[int][]*model.FileItem{1: {
			{ID: 10, MessageID: message, TopicID: 1, FileName: "Peli.mkv", FileSize: size, Date: time.Unix(1_700_000_000, 0)},
		}})
	}
	store := cache.NewMetadataStore("")
	publish(store, 100)
	mountPoint := mountForTest(t, NewRootNode(store, cache.NewMemoryChunkCache(1), 4096, 0, fetch, false))
	path := filepath.Join(mountPoint, "Peli", "Peli.mkv")
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}

	current = 200
	publish(store, 200)
	time.Sleep(1200 * time.Millisecond) // caduca la entrada en el kernel
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no se puede leer tras cambiar de mensaje: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("contenido distinto")
	}
}
