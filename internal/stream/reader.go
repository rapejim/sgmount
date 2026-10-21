package stream

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/model"
)

// ChunkFetcherFunc es la función encargada de descargar un chunk específico desde Telegram vía MTProto.
type ChunkFetcherFunc func(ctx context.Context, file *model.FileItem, partIndex int, chunkSize int) ([]byte, error)

// FileReader implementa io.ReaderAt optimizado para reproducción multimedia y seeking sobre FUSE.
type FileReader struct {
	file           *model.FileItem
	chunkSize      int
	prefetchChunks int
	cache          *cache.MemoryChunkCache
	fetcher        ChunkFetcherFunc
	inflightMu     sync.Mutex
	inflight       map[int]chan struct{}
}

// NewFileReader inicializa un lector para un archivo específico de Telegram.
func NewFileReader(
	file *model.FileItem,
	chunkSize int,
	prefetchChunks int,
	c *cache.MemoryChunkCache,
	fetcher ChunkFetcherFunc,
) *FileReader {
	if chunkSize <= 0 {
		chunkSize = 1024 * 1024 // 1 MB por defecto
	}
	return &FileReader{
		file:           file,
		chunkSize:      chunkSize,
		prefetchChunks: prefetchChunks,
		cache:          c,
		fetcher:        fetcher,
		inflight:       make(map[int]chan struct{}),
	}
}

// ReadAt lee len(p) bytes desde el offset indicado sin modificar el cursor.
// Satisface la interfaz io.ReaderAt requerida por sistemas de archivos FUSE.
func (r *FileReader) ReadAt(p []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, fmt.Errorf("offset negativo inválido: %d", offset)
	}
	if offset >= r.file.FileSize {
		return 0, io.EOF
	}

	// Limitar lectura si sobrepasa el final del archivo
	bytesToRead := int64(len(p))
	if offset+bytesToRead > r.file.FileSize {
		bytesToRead = r.file.FileSize - offset
	}
	if bytesToRead == 0 {
		return 0, io.EOF
	}

	startChunk := int(offset / int64(r.chunkSize))
	endChunk := int((offset + bytesToRead - 1) / int64(r.chunkSize))

	var totalRead int
	ctx := context.Background()

	for chunkIdx := startChunk; chunkIdx <= endChunk; chunkIdx++ {
		chunkData, err := r.getOrFetchChunk(ctx, chunkIdx)
		if err != nil {
			return totalRead, fmt.Errorf("fallo descargando chunk %d: %w", chunkIdx, err)
		}

		chunkStartOffset := int64(chunkIdx) * int64(r.chunkSize)
		inChunkOffset := (offset + int64(totalRead)) - chunkStartOffset

		if inChunkOffset < 0 || inChunkOffset >= int64(len(chunkData)) {
			break
		}

		availableInChunk := int64(len(chunkData)) - inChunkOffset
		remainingToRead := bytesToRead - int64(totalRead)

		toCopy := availableInChunk
		if toCopy > remainingToRead {
			toCopy = remainingToRead
		}

		copy(p[totalRead:totalRead+int(toCopy)], chunkData[inChunkOffset:inChunkOffset+toCopy])
		totalRead += int(toCopy)
	}

	// Disparar prefetch en segundo plano de los siguientes chunks
	if r.prefetchChunks > 0 {
		go r.prefetchNextChunks(endChunk + 1)
	}

	if int64(totalRead) < int64(len(p)) && offset+int64(totalRead) >= r.file.FileSize {
		return totalRead, io.EOF
	}

	return totalRead, nil
}

func (r *FileReader) getOrFetchChunk(ctx context.Context, partIndex int) ([]byte, error) {
	// 1. Revisar caché
	if data, ok := r.cache.Get(r.file.ID, partIndex); ok {
		return data, nil
	}

	// 2. Control de concurrencia: Evitar que múltiples hilos descarguen el mismo chunk
	r.inflightMu.Lock()
	ch, exists := r.inflight[partIndex]
	if exists {
		r.inflightMu.Unlock()
		<-ch // Esperar a que la descarga en curso termine
		if data, ok := r.cache.Get(r.file.ID, partIndex); ok {
			return data, nil
		}
		return nil, fmt.Errorf("chunk %d no encontrado tras espera de descarga concurrente", partIndex)
	}

	ch = make(chan struct{})
	r.inflight[partIndex] = ch
	r.inflightMu.Unlock()

	defer func() {
		r.inflightMu.Lock()
		delete(r.inflight, partIndex)
		close(ch)
		r.inflightMu.Unlock()
	}()

	// 3. Descargar desde Telegram vía MTProto
	data, err := r.fetcher(ctx, r.file, partIndex, r.chunkSize)
	if err != nil {
		return nil, err
	}

	// 4. Guardar en caché LRU
	r.cache.Put(r.file.ID, partIndex, data)
	return data, nil
}

func (r *FileReader) prefetchNextChunks(startPart int) {
	totalParts := int((r.file.FileSize + int64(r.chunkSize) - 1) / int64(r.chunkSize))
	for i := 0; i < r.prefetchChunks; i++ {
		targetPart := startPart + i
		if targetPart >= totalParts {
			break
		}
		// Si ya está en caché, no hacer nada
		if _, ok := r.cache.Get(r.file.ID, targetPart); ok {
			continue
		}

		ctx := context.Background()
		_, err := r.getOrFetchChunk(ctx, targetPart)
		if err != nil {
			slog.Debug("Error durante prefetching de chunk", "file", r.file.FileName, "part", targetPart, "err", err)
			break
		}
	}
}
