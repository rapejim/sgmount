package stream

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/model"
)

// La precarga descarga a la vez tantos chunks como indica el paralelismo.
func TestPrefetchRunsInParallel(t *testing.T) {
	const chunk = 64
	f := &recordingFetcher{delay: 20 * time.Millisecond}
	file := &model.FileItem{ID: 50, FileName: "p.mkv", FileSize: chunk * 40}
	reader := NewFileReader(file, chunk, 16, cache.NewMemoryChunkCache(1), f.fetch, func() int { return 4 })
	limiter := NewLimiter(8)
	reader.SetLimiter(limiter)
	var acc Access
	for off := int64(0); off < file.FileSize; off += chunk {
		if _, err := reader.ReadAtAccess(context.Background(), make([]byte, chunk), off, &acc); err != nil {
			t.Fatalf("ReadAtAccess(%d) error = %v", off, err)
		}
	}
	waitFor(t, func() bool { return limiter.prefetches.Load() == 0 })
	if got := f.maxActive.Load(); got < 4 || got > 5 { // 4 de precarga y la lectura
		t.Fatalf("descargas simultáneas = %d, se esperaban 4 o 5", got)
	}
	if got := len(f.fetched()); got != 40 {
		t.Fatalf("descargas = %d, se esperaban 40 (una por chunk)", got)
	}
}

// Si falla un chunk de la precarga, los que ya se están descargando terminan:
// una lectura puede estar esperándolos.
func TestPrefetchFailureKeepsRunningDownloads(t *testing.T) {
	const chunk = 64
	started, failed := make(chan struct{}), make(chan struct{})
	c := cache.NewMemoryChunkCache(1)
	file := &model.FileItem{ID: 51, FileName: "q.mkv", FileSize: chunk * 10}
	reader := NewFileReader(file, chunk, 2, c, func(ctx context.Context, _ *model.FileItem, part, size int) ([]byte, error) {
		if part == 0 {
			<-started
			defer close(failed)
			return nil, errors.New("fallo de prueba")
		}
		close(started)
		<-failed
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(30 * time.Millisecond):
			return make([]byte, size), nil
		}
	}, func() int { return 2 })
	reader.prefetchNextChunks(0, 2)
	if _, ok := c.Get(file.ID, 1); !ok {
		t.Fatal("el fallo de un chunk canceló la descarga de otro")
	}
}
