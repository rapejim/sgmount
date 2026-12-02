package stream

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/model"
)

// La precarga corre en goroutines propias: un pánico en el fetcher no puede
// tumbar el proceso. Si el recover faltara, el binario de tests entero abortaría.
func TestPrefetchPanicIsRecovered(t *testing.T) {
	file := &model.FileItem{ID: 7, FileName: "p.mkv", FileSize: 128}
	c := cache.NewMemoryChunkCache(1)
	var prefetchPanicked atomic.Bool

	fetcher := func(ctx context.Context, _ *model.FileItem, partIndex int, size int) ([]byte, error) {
		if partIndex == 1 {
			prefetchPanicked.Store(true)
			panic("fallo simulado en la precarga")
		}
		return make([]byte, size), nil
	}
	reader := NewFileReader(file, 64, 1, c, fetcher)

	buf := make([]byte, 10)
	if _, err := reader.ReadAt(buf, 0); err != nil {
		t.Fatalf("ReadAt() = %v, la lectura del chunk 0 no debería fallar", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for !prefetchPanicked.Load() {
		if time.Now().After(deadline) {
			t.Fatal("la precarga del chunk 1 no llegó a ejecutarse")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Margen para que el defer con recover termine antes de acabar el test.
	time.Sleep(50 * time.Millisecond)
}
