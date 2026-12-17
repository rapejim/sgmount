package stream

import (
	"context"
	"io"
	"sync/atomic"
	"testing"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/model"
)

func TestFileReaderChunkBoundary(t *testing.T) {
	chunkSize := 1024 // 1 KB chunks para el test
	totalSize := int64(3500)

	file := &model.FileItem{
		ID:       555,
		FileName: "movie.mkv",
		FileSize: totalSize,
	}

	c := cache.NewMemoryChunkCache(10)
	var fetchCount int32

	mockFetcher := func(ctx context.Context, f *model.FileItem, partIndex int, size int) ([]byte, error) {
		atomic.AddInt32(&fetchCount, 1)
		// Llenar chunk con bytes calculados según el índice
		chunk := make([]byte, f.ChunkLen(partIndex, size)) // el último es más corto, como en Telegram
		for i := range chunk {
			chunk[i] = byte((partIndex*size + i) % 256)
		}
		return chunk, nil
	}

	reader := NewFileReader(file, chunkSize, 0, c, mockFetcher)

	// 1. Leer 500 bytes desde offset 900 (cruza el límite entre chunk 0 [0..1023] y chunk 1 [1024..2047])
	buf := make([]byte, 500)
	n, err := reader.ReadAt(buf, 900)
	if err != nil {
		t.Fatalf("error leyendo a través de límites de chunk: %v", err)
	}
	if n != 500 {
		t.Fatalf("se esperaban 500 bytes leídos, obtenidos %d", n)
	}

	for i := 0; i < 500; i++ {
		expected := byte((900 + i) % 256)
		if buf[i] != expected {
			t.Fatalf("byte en posición %d incorrecto: esperado %d, obtenido %d", i, expected, buf[i])
		}
	}

	// Debió haber solicitado 2 chunks (chunk 0 y chunk 1)
	if atomic.LoadInt32(&fetchCount) != 2 {
		t.Fatalf("se esperaban 2 peticiones a mockFetcher, obtenidas %d", atomic.LoadInt32(&fetchCount))
	}

	// 2. Leer de nuevo la misma zona (debe venir directamente de la caché, sin incrementar fetchCount)
	n2, err := reader.ReadAt(buf, 900)
	if err != nil || n2 != 500 {
		t.Fatalf("fallo en lectura desde caché: %v, n=%d", err, n2)
	}
	if atomic.LoadInt32(&fetchCount) != 2 {
		t.Fatalf("la caché debió evitar nuevas descargas, fetchCount es %d", atomic.LoadInt32(&fetchCount))
	}

	// 3. Probar lectura que llega hasta el final del archivo
	endBuf := make([]byte, 1000)
	nEnd, err := reader.ReadAt(endBuf, 3000)
	if err != nil && err != io.EOF {
		t.Fatalf("error inesperado leyendo final de archivo: %v", err)
	}
	if nEnd != 500 { // 3500 - 3000 = 500 bytes restantes
		t.Fatalf("se esperaban 500 bytes al final del archivo, obtenidos %d", nEnd)
	}
}

func TestFileReaderEOF(t *testing.T) {
	file := &model.FileItem{
		ID:       1,
		FileName: "test.mkv",
		FileSize: 100,
	}
	c := cache.NewMemoryChunkCache(1)
	reader := NewFileReader(file, 64, 0, c, func(ctx context.Context, f *model.FileItem, partIndex int, size int) ([]byte, error) {
		return make([]byte, size), nil
	})

	buf := make([]byte, 10)
	_, err := reader.ReadAt(buf, 100)
	if err != io.EOF {
		t.Fatalf("se esperaba io.EOF al leer desde el final exacto, obtenido %v", err)
	}

	_, err = reader.ReadAt(buf, 150)
	if err != io.EOF {
		t.Fatalf("se esperaba io.EOF al leer más allá del final, obtenido %v", err)
	}
}
