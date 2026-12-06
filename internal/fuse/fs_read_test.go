package fuse

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/model"
)

// Montaje y lectura reales a través del kernel: el contenido leído por FUSE
// (secuencial, con saltos y a caballo entre chunks) coincide con el que sirve
// el fetcher. Cubre el camino Open/Read de go-fuse tras actualizarlo (SGM-005).
func TestMountReadsFileContent(t *testing.T) {
	const chunkSize = 4096
	const size = 3*chunkSize + 123 // último chunk parcial
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i*7 + i/chunkSize)
	}
	fetcher := func(_ context.Context, file *model.FileItem, part, chunk int) ([]byte, error) {
		start := part * chunk
		if start >= len(content) {
			return nil, io.EOF
		}
		end := min(start+chunk, len(content))
		return append([]byte(nil), content[start:end]...), nil
	}

	store := cache.NewMetadataStore("")
	topic := &model.Topic{ID: 1, Title: "Serie"}
	file := &model.FileItem{ID: 10, MessageID: 100, TopicID: 1, FileName: "capitulo.mkv", FileSize: size, Date: time.Unix(1_700_000_000, 0)}
	store.SyncState([]*model.Topic{topic}, map[int][]*model.FileItem{1: {file}})
	mountPoint := mountForTest(t, NewRootNode(store, cache.NewMemoryChunkCache(1), chunkSize, 2, fetcher, false))
	path := filepath.Join(mountPoint, "Serie", "capitulo.mkv")

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("contenido leído distinto: %d bytes, se esperaban %d", len(got), len(content))
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer f.Close()
	for _, tc := range []struct{ off, n int }{
		{chunkSize - 10, 20},    // entre dos chunks
		{2*chunkSize + 5, 1000}, // salto hacia delante
		{17, 100},               // salto hacia atrás
		{size - 50, 50},         // final exacto
		{3 * chunkSize, 123},    // último chunk parcial
	} {
		buf := make([]byte, tc.n)
		n, err := f.ReadAt(buf, int64(tc.off))
		if err != nil && err != io.EOF {
			t.Fatalf("ReadAt(%d, %d) error = %v", tc.off, tc.n, err)
		}
		if n != tc.n || !bytes.Equal(buf[:n], content[tc.off:tc.off+tc.n]) {
			t.Fatalf("ReadAt(%d, %d) = %d bytes distintos de los esperados", tc.off, tc.n, n)
		}
	}
}
