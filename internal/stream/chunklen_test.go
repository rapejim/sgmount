package stream

import (
	"context"
	"errors"
	"testing"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/model"
)

// SGM-017: un chunk corto a mitad de fichero da error (EIO en FUSE) en lugar
// de una lectura parcial, y no se guarda en caché.
func TestShortChunkIsErrorAndNotCached(t *testing.T) {
	file := &model.FileItem{ID: 7, FileName: "corto.mkv", FileSize: 3000}
	c := cache.NewMemoryChunkCache(10)
	short := true
	fetcher := func(ctx context.Context, f *model.FileItem, part, size int) ([]byte, error) {
		n := f.ChunkLen(part, size)
		if short && part == 1 {
			n = 10
		}
		return make([]byte, n), nil
	}
	r := NewFileReader(file, 1024, 0, c, fetcher)

	buf := make([]byte, 2000)
	n, err := r.ReadAt(buf, 0)
	if !errors.Is(err, errBadChunkLen) {
		t.Fatalf("ReadAt = %d, %v; quiero errBadChunkLen", n, err)
	}
	if _, ok := c.Get(file.ID, 1); ok {
		t.Fatal("el chunk corto no debe quedar en caché")
	}

	short = false
	if n, err := r.ReadAt(buf, 0); err != nil || n != 2000 {
		t.Fatalf("tras corregirse: ReadAt = %d, %v", n, err)
	}
}
