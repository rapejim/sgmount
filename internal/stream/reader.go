package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/floodwait"
	"github.com/rapejim/sgmount/internal/logging"
	"github.com/rapejim/sgmount/internal/model"
)

// ChunkFetcherFunc es la función encargada de descargar un chunk específico desde Telegram vía MTProto.
type ChunkFetcherFunc func(ctx context.Context, file *model.FileItem, partIndex int, chunkSize int) ([]byte, error)

// errFetchAborted lo ven los seguidores de una descarga compartida cuando el
// líder terminó sin resultado (p. ej. porque el fetcher entró en pánico).
var errFetchAborted = errors.New("descarga de chunk abortada")

// errBadChunkLen indica un chunk cuya longitud no coincide con la esperada
// según el tamaño del fichero. No se guarda en caché.
var errBadChunkLen = errors.New("chunk de longitud inesperada")

// errPrefetchSkipped lo devuelve una precarga que no obtuvo hueco de descarga
// en el Limiter. Una lectura en primer plano que la seguía reintenta como líder.
var errPrefetchSkipped = errors.New("precarga omitida por el límite de descargas simultáneas")

// seqMinChunks es cuántos chunks seguidos debe haber leído un descriptor antes
// de que empiece la precarga. Así las lecturas aleatorias (ffprobe
// leyendo cabecera y cola) no disparan descargas de más.
const seqMinChunks = 2

// slowReadThreshold es a partir de cuánto se registra en WARN una lectura que
// sigue en curso o que tardó (p. ej. un atasco tras un salto), termine bien,
// con error o cancelada, para poder diagnosticarlo sin activar DEBUG.
var slowReadThreshold = 10 * time.Second

// Access guarda el patrón de acceso de un descriptor abierto para detectar
// lectura secuencial. El valor cero es válido. Cada FileHandle de FUSE tiene el
// suyo, de modo que dos lectores del mismo fichero no se estorban.
type Access struct {
	mu       sync.Mutex
	valid    bool
	runStart int64 // offset donde empezó la racha secuencial actual
	runEnd   int64 // offset siguiente al último byte leído en la racha
}

// observe registra la lectura [off, end) y devuelve cuántos chunks precargar:
// 0 si el acceso no es secuencial y, si lo es, tantos como chunks completos
// lleva la racha, hasta maxChunks (la ventana crece como el readahead del
// kernel). Se toleran lecturas algo desordenadas, como las asíncronas del
// kernel: una lectura cuenta como secuencial si empieza dentro de la racha o
// como mucho un chunk por delante de su final.
func (a *Access) observe(off, end int64, chunkSize, maxChunks int) int {
	if a == nil {
		return 0 // sin patrón de acceso no se precarga
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.valid && off >= a.runStart && off <= a.runEnd+int64(chunkSize) {
		if end > a.runEnd {
			a.runEnd = end
		}
	} else {
		a.valid, a.runStart, a.runEnd = true, off, end
	}
	run := int((a.runEnd - a.runStart) / int64(chunkSize))
	if run < seqMinChunks || maxChunks <= 0 {
		return 0
	}
	if run > maxChunks {
		run = maxChunks
	}
	return run
}

// prefetchReq es una petición de precarga de window chunks desde start.
type prefetchReq struct {
	start, window int
}

// inFlightChunk es una descarga compartida. data y err se escriben antes de
// cerrar done, por lo que los seguidores pueden leerlos tras observar el cierre.
type inFlightChunk struct {
	done chan struct{}
	data []byte
	err  error
}

// FileReader implementa io.ReaderAt optimizado para reproducción multimedia y seeking sobre FUSE.
type FileReader struct {
	file                *model.FileItem
	chunkSize           int
	prefetchChunks      int
	cache               *cache.MemoryChunkCache
	fetcher             ChunkFetcherFunc
	prefetchParallelism func() int
	inflightMu          sync.Mutex
	inflight            map[int]*inFlightChunk
	limiter             *Limiter

	// access es el patrón de acceso de ReadAt/ReadAtContext, que no llevan
	// descriptor propio.
	access Access

	// Un único prefetcher por fichero: mientras corre, las nuevas
	// peticiones solo sustituyen a la pendiente.
	prefetchMu      sync.Mutex
	prefetchRunning bool
	prefetchPending *prefetchReq
}

// SetLimiter fija el limitador global de descargas. Debe llamarse antes de la
// primera lectura. Sin limitador (nil) no hay tope.
func (r *FileReader) SetLimiter(l *Limiter) { r.limiter = l }

// NewFileReader inicializa un lector para un archivo específico de Telegram.
func NewFileReader(
	file *model.FileItem,
	chunkSize int,
	prefetchChunks int,
	c *cache.MemoryChunkCache,
	fetcher ChunkFetcherFunc,
	parallelism ...func() int,
) *FileReader {
	if chunkSize <= 0 {
		chunkSize = 1024 * 1024 // 1 MB por defecto
	}
	var getParallelism func() int
	if len(parallelism) > 0 {
		getParallelism = parallelism[0]
	}
	return &FileReader{
		file:                file,
		chunkSize:           chunkSize,
		prefetchChunks:      prefetchChunks,
		cache:               c,
		fetcher:             fetcher,
		prefetchParallelism: getParallelism,
		inflight:            make(map[int]*inFlightChunk),
	}
}

// isCancellation indica si err procede de la cancelación de un contexto. Un
// vencimiento (DeadlineExceeded) no cuenta: puede ser un timeout real de la
// descarga y reintentarlo multiplicaría la espera de los seguidores.
func isCancellation(err error) bool {
	return errors.Is(err, context.Canceled)
}

// ReadAt lee len(p) bytes desde el offset indicado sin modificar el cursor.
// Satisface la interfaz io.ReaderAt; no es cancelable. Los llamadores que
// disponen de un contexto (FUSE) deben usar ReadAtContext.
func (r *FileReader) ReadAt(p []byte, offset int64) (int, error) {
	return r.ReadAtContext(context.Background(), p, offset)
}

// ReadAtContext es como ReadAt, pero la lectura se interrumpe si ctx se cancela
// (p. ej. cuando el kernel interrumpe la petición FUSE). La precarga en segundo
// plano que dispara no hereda ctx: debe sobrevivir a la petición que la originó.
//
// El inicio de la lectura se registra en ctx (floodwait.WithStart) para que el
// tope de espera por FLOOD_WAIT cubra la lectura completa, aunque abarque
// varios chunks.
func (r *FileReader) ReadAtContext(ctx context.Context, p []byte, offset int64) (int, error) {
	return r.ReadAtAccess(ctx, p, offset, &r.access)
}

// ReadAtAccess es como ReadAtContext, pero detecta la lectura secuencial con el
// patrón de acceso acc, propio de cada descriptor abierto. Solo se precarga
// cuando el acceso es secuencial.
func (r *FileReader) ReadAtAccess(ctx context.Context, p []byte, offset int64, acc *Access) (int, error) {
	n, err := r.readAt(ctx, p, offset)
	if n > 0 && (err == nil || errors.Is(err, io.EOF)) {
		end := offset + int64(n)
		if window := acc.observe(offset, end, r.chunkSize, r.prefetchChunks); window > 0 {
			r.schedulePrefetch(prefetchReq{start: int((end-1)/int64(r.chunkSize)) + 1, window: window})
		}
	}
	return n, err
}

// readAt lee de la caché o de Telegram, sin precargar.
func (r *FileReader) readAt(ctx context.Context, p []byte, offset int64) (totalRead int, readErr error) {
	started := time.Now()
	ctx = floodwait.WithStart(ctx, started)
	logging.Verbose("Solicitud de lectura de archivo", "file_name", r.file.FileName, "file_id", r.file.ID, "offset", offset, "requested_bytes", len(p))
	// currentChunk es el chunk que espera la lectura, para los avisos.
	var currentChunk atomic.Int64
	currentChunk.Store(-1)
	// Si la lectura sigue en curso tras slowReadThreshold se avisa en el acto:
	// una lectura atascada que Plex acaba cancelando no llegaría a terminar.
	stuck := time.AfterFunc(slowReadThreshold, func() {
		slog.Warn("Lectura atascada: sigue esperando datos de Telegram", "file", r.file.FileName, "offset", offset, "chunk", currentChunk.Load(), "esperando", time.Since(started).Round(time.Second))
	})
	defer func() {
		stuck.Stop()
		duration := time.Since(started)
		logging.Verbose("Lectura de archivo completada", "file_name", r.file.FileName, "file_id", r.file.ID, "offset", offset, "requested_bytes", len(p), "read_bytes", totalRead, "duration", duration, "err", readErr)
		if duration >= slowReadThreshold {
			if errors.Is(readErr, floodwait.ErrExceeded) {
				// FUSE ya lo registra en WARN al responder EIO.
			} else if readErr != nil && !errors.Is(readErr, io.EOF) {
				// io.EOF solo indica que la lectura llegó al final del fichero
				// (último chunk): los datos llegaron bien.
				slog.Warn("Lectura lenta terminada con error o cancelada", "file", r.file.FileName, "offset", offset, "chunk", currentChunk.Load(), "duration", duration.Round(time.Millisecond), "err", readErr)
			} else {
				slog.Warn("Lectura lenta: Telegram tardó en servir los datos", "file", r.file.FileName, "offset", offset, "duration", duration.Round(time.Millisecond))
			}
		}
	}()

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

	for chunkIdx := startChunk; chunkIdx <= endChunk; chunkIdx++ {
		currentChunk.Store(int64(chunkIdx))
		chunkData, err := r.getOrFetchChunk(ctx, chunkIdx)
		if err != nil {
			return totalRead, fmt.Errorf("fallo descargando chunk %d: %w", chunkIdx, err)
		}

		chunkStartOffset := int64(chunkIdx) * int64(r.chunkSize)
		inChunkOffset := (offset + int64(totalRead)) - chunkStartOffset

		if inChunkOffset < 0 || inChunkOffset >= int64(len(chunkData)) {
			// No debería ocurrir: fetchAndStore valida la longitud. Una lectura
			// parcial sin error daría un vídeo truncado.
			return totalRead, fmt.Errorf("chunk %d: %w (%d bytes)", chunkIdx, errBadChunkLen, len(chunkData))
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

	if int64(totalRead) < int64(len(p)) && offset+int64(totalRead) >= r.file.FileSize {
		return totalRead, io.EOF
	}

	return totalRead, nil
}

// getOrFetchChunk devuelve el chunk desde la caché o lo descarga. Las peticiones
// concurrentes del mismo chunk comparten una descarga: si quien la lidera cancela
// su contexto pero el del seguidor sigue vivo, el seguidor reintenta en lugar de
// heredar un error de cancelación que no es suyo. Igual si quien la lidera es
// una precarga que no esperó un FLOOD_WAIT y el seguidor sí puede esperarlo.
//
// Nunca devuelve (nil, nil): un seguidor recibe los datos del propio flight (no
// depende de que la caché no los haya expulsado), el error del líder, o reintenta.
func (r *FileReader) getOrFetchChunk(ctx context.Context, partIndex int) ([]byte, error) {
	for {
		// 1. Revisar caché
		if data, ok := r.cache.Get(r.file.ID, partIndex); ok {
			logging.Verbose("Chunk servido desde caché", "file_name", r.file.FileName, "file_id", r.file.ID, "part_index", partIndex, "bytes", len(data))
			return data, nil
		}

		// 2. Control de concurrencia: Evitar que múltiples hilos descarguen el mismo chunk
		r.inflightMu.Lock()
		flight, exists := r.inflight[partIndex]
		if !exists {
			flight = &inFlightChunk{done: make(chan struct{})}
			r.inflight[partIndex] = flight
			r.inflightMu.Unlock()
			return r.fetchAndStore(ctx, partIndex, flight)
		}
		r.inflightMu.Unlock()

		logging.Verbose("Esperando descarga compartida de chunk", "file_name", r.file.FileName, "file_id", r.file.ID, "part_index", partIndex)
		select {
		case <-flight.done: // La descarga en curso terminó
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if data, ok := r.cache.Get(r.file.ID, partIndex); ok {
			logging.Verbose("Chunk compartido disponible en caché", "file_name", r.file.FileName, "file_id", r.file.ID, "part_index", partIndex, "bytes", len(data))
			return data, nil
		}
		if flight.err == nil {
			if flight.data != nil {
				logging.Verbose("Chunk compartido recibido del líder", "file_name", r.file.FileName, "file_id", r.file.ID, "part_index", partIndex, "bytes", len(flight.data))
				return flight.data, nil
			}
			// El líder terminó sin error pero sin datos utilizables: se reintenta
			// como líder en lugar de devolver un resultado vacío sin error.
			continue
		}
		if isCancellation(flight.err) && ctx.Err() == nil {
			logging.Verbose("El líder de la descarga compartida se canceló; se reintenta", "file_name", r.file.FileName, "file_id", r.file.ID, "part_index", partIndex)
			continue
		}
		if errors.Is(flight.err, errPrefetchSkipped) && !isPrefetch(ctx) {
			continue
		}
		if floodwait.RetryableBy(ctx, flight.err) {
			logging.Verbose("El líder de la descarga compartida era una precarga que no esperó un FLOOD_WAIT; se reintenta", "file_name", r.file.FileName, "file_id", r.file.ID, "part_index", partIndex)
			continue
		}
		return nil, flight.err
	}
}

// fetchAndStore descarga el chunk como líder de flight y lo guarda en caché.
//
// Si el fetcher entra en pánico, el pánico se propaga a quien llama (que lo
// recupera en el borde FUSE o en la precarga), pero el defer publica antes
// errFetchAborted: así los seguidores reciben un error en lugar de un resultado
// vacío sin error, y el flight siempre se libera.
func (r *FileReader) fetchAndStore(ctx context.Context, partIndex int, flight *inFlightChunk) ([]byte, error) {
	fetched := false // true en cuanto el fetcher vuelve (con datos o con error)
	defer func() {
		if !fetched && flight.err == nil {
			flight.err = errFetchAborted
		}
		r.inflightMu.Lock()
		delete(r.inflight, partIndex)
		close(flight.done)
		r.inflightMu.Unlock()
	}()

	// 3. Reservar hueco en el límite global de descargas. La
	// precarga no espera: si no hay hueco, se omite.
	prefetch := isPrefetch(ctx)
	waitStart := time.Now()
	ok, err := r.limiter.acquire(ctx, prefetch)
	if wait := time.Since(waitStart); !prefetch && wait > time.Second {
		slog.Debug("Lectura en espera de un hueco de descarga (MAX_CONCURRENT_DOWNLOADS)", "file_name", r.file.FileName, "part_index", partIndex, "espera", wait)
	}
	if err != nil || !ok {
		if err == nil {
			err = errPrefetchSkipped
		}
		fetched = true
		flight.err = err
		return nil, err
	}
	defer r.limiter.release()

	// 4. Descargar desde Telegram vía MTProto
	started := time.Now()
	logging.Verbose("Solicitando chunk a Telegram", "file_name", r.file.FileName, "file_id", r.file.ID, "part_index", partIndex, "chunk_size", r.chunkSize)
	data, err := r.fetcher(ctx, r.file, partIndex, r.chunkSize)
	fetched = true
	if err != nil {
		flight.err = err
		slog.Debug("Fallo al descargar chunk", "file_name", r.file.FileName, "file_id", r.file.ID, "part_index", partIndex, "duration", time.Since(started), "err", err)
		return nil, err
	}
	if want := r.file.ChunkLen(partIndex, r.chunkSize); len(data) != want {
		err := fmt.Errorf("chunk %d: %w: %d bytes, se esperaban %d", partIndex, errBadChunkLen, len(data), want)
		flight.err = err
		slog.Warn("Chunk con longitud inesperada; no se guarda en caché", "file_name", r.file.FileName, "part_index", partIndex, "err", err)
		return nil, err
	}
	flight.data = data
	r.limiter.recordDownload(prefetch, len(data))

	// 5. Guardar en caché LRU
	r.cache.Put(r.file.ID, partIndex, data)
	logging.Verbose("Chunk descargado y guardado en caché", "file_name", r.file.FileName, "file_id", r.file.ID, "part_index", partIndex, "bytes", len(data), "duration", time.Since(started))
	return data, nil
}

type prefetchKey struct{}

// prefetchContext marca ctx como precarga: sus descargas no esperan FLOOD_WAIT
// ni un hueco en el límite de descargas.
func prefetchContext(ctx context.Context) context.Context {
	return context.WithValue(floodwait.WithoutWait(ctx), prefetchKey{}, true)
}

// isPrefetch indica si ctx procede de prefetchContext.
func isPrefetch(ctx context.Context) bool {
	v, _ := ctx.Value(prefetchKey{}).(bool)
	return v
}

// schedulePrefetch lanza la precarga de req, o la deja pendiente si este
// fichero ya tiene un prefetcher en marcha. Si se alcanzó el máximo global de
// prefetchers, se omite.
func (r *FileReader) schedulePrefetch(req prefetchReq) {
	r.prefetchMu.Lock()
	defer r.prefetchMu.Unlock()
	if r.prefetchRunning {
		r.prefetchPending = &req
		return
	}
	if !r.limiter.startPrefetcher() {
		return
	}
	r.prefetchRunning = true
	go r.prefetchLoop(req)
}

// prefetchLoop es la única goroutine de precarga del fichero: atiende req y
// después la última petición que llegó mientras trabajaba.
func (r *FileReader) prefetchLoop(req prefetchReq) {
	defer r.limiter.stopPrefetcher()
	for {
		r.prefetchNextChunks(req.start, req.window)
		r.prefetchMu.Lock()
		if r.prefetchPending == nil {
			r.prefetchRunning = false
			r.prefetchMu.Unlock()
			return
		}
		req = *r.prefetchPending
		r.prefetchPending = nil
		r.prefetchMu.Unlock()
	}
}

// logPrefetchPanic registra con su stack un pánico recuperado en la precarga.
func (r *FileReader) logPrefetchPanic(recovered any) {
	slog.Error("Pánico recuperado durante la precarga de chunks", "file_name", r.file.FileName, "file_id", r.file.ID, "panic", recovered, "stack", string(debug.Stack()))
}

// prefetchNextChunks corre en goroutines fuera de cualquier handler FUSE, así que
// un pánico aquí tumbaría el proceso: se recupera y se registra. La precarga es
// solo una optimización, de modo que abandonarla no afecta a la lectura.
//
// La precarga nunca espera un FLOOD_WAIT (floodwait.WithoutWait): si Telegram
// limita las descargas, se abandona en el acto y libera la descarga compartida
// para que una lectura en primer plano pueda reintentarla con su propio tope.
func (r *FileReader) prefetchNextChunks(startPart, window int) {
	defer func() {
		if recovered := recover(); recovered != nil {
			r.logPrefetchPanic(recovered)
		}
	}()
	logging.Verbose("Iniciando precarga de chunks", "file_name", r.file.FileName, "file_id", r.file.ID, "start_part", startPart, "prefetch_chunks", window)
	totalParts := int((r.file.FileSize + int64(r.chunkSize) - 1) / int64(r.chunkSize))
	var targets []int
	for i := 0; i < window; i++ {
		targetPart := startPart + i
		if targetPart >= totalParts {
			break
		}
		// Si ya está en caché, no hacer nada
		if _, ok := r.cache.Get(r.file.ID, targetPart); ok {
			continue
		}

		targets = append(targets, targetPart)
	}
	workers := 1
	if r.prefetchParallelism != nil && len(targets) > 1 {
		workers = r.prefetchParallelism()
		if workers < 1 {
			workers = 1
		}
		if workers > len(targets) {
			workers = len(targets)
		}
		workers = r.limiter.prefetchWorkers(workers)
	}
	if workers == 1 {
		for _, targetPart := range targets {
			if _, err := r.getOrFetchChunk(prefetchContext(context.Background()), targetPart); err != nil {
				logging.Verbose("Error durante prefetching de chunk", "file", r.file.FileName, "part", targetPart, "err", err)
				break
			}
		}
		return
	}
	// Un fallo deja de lanzar chunks, pero no cancela los que ya se están
	// descargando: una lectura puede estar esperándolos.
	ctx := prefetchContext(context.Background())
	stop, cancel := context.WithCancel(context.Background())
	defer cancel()
	targetChan := make(chan int)
	var workersWG sync.WaitGroup
	for i := 0; i < workers; i++ {
		workersWG.Add(1)
		go func() {
			defer workersWG.Done()
			// Si un worker entra en pánico se avisa al productor para que
			// no se quede bloqueado enviando objetivos.
			defer func() {
				if recovered := recover(); recovered != nil {
					r.logPrefetchPanic(recovered)
					cancel()
				}
			}()
			for targetPart := range targetChan {
				if _, err := r.getOrFetchChunk(ctx, targetPart); err != nil {
					logging.Verbose("Error durante prefetching de chunk", "file", r.file.FileName, "part", targetPart, "err", err)
					cancel()
					return
				}
			}
		}()
	}
	for _, targetPart := range targets {
		select {
		case targetChan <- targetPart:
		case <-stop.Done():
			close(targetChan)
			workersWG.Wait()
			return
		}
	}
	close(targetChan)
	workersWG.Wait()
}
