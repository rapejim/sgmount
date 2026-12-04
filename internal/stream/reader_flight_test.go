package stream

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/model"
)

// Si el líder de una descarga compartida entra en pánico, el seguidor no debe
// recibir (0 bytes, nil): sería un fichero truncado sin ningún error. Debe recibir
// el error de descarga abortada o, si llegó tarde, descargar por su cuenta.
//
// El margen de 50 ms es para que el seguidor se enganche al líder. Si llegara
// después, descargaría él mismo y también leería los 10 bytes: el test no falla
// en falso, solo dejaría de ejercitar el camino del seguidor.
func TestSharedChunkFollowerNeverGetsEmptyResultWhenLeaderPanics(t *testing.T) {
	file := &model.FileItem{ID: 8, FileName: "d.mkv", FileSize: 100}
	c := cache.NewMemoryChunkCache(1)
	var calls int32
	leaderStarted := make(chan struct{})
	release := make(chan struct{})
	reader := NewFileReader(file, 64, 0, c, func(ctx context.Context, _ *model.FileItem, _ int, size int) ([]byte, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			close(leaderStarted)
			<-release
			panic("fallo simulado en el líder")
		}
		return make([]byte, size), nil
	})

	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		defer func() { _ = recover() }() // el borde FUSE real recupera aquí
		_, _ = reader.ReadAtContext(context.Background(), make([]byte, 10), 0)
	}()
	<-leaderStarted

	type readResult struct {
		n   int
		err error
	}
	followerResult := make(chan readResult, 1)
	go func() {
		n, err := reader.ReadAtContext(context.Background(), make([]byte, 10), 0)
		followerResult <- readResult{n, err}
	}()
	time.Sleep(50 * time.Millisecond)
	close(release)

	select {
	case res := <-followerResult:
		if res.err == nil && res.n != 10 {
			t.Fatalf("el seguidor leyó %d bytes sin error; se esperaban 10 o un error", res.n)
		}
		if res.err != nil && !errors.Is(res.err, errFetchAborted) {
			t.Fatalf("el seguidor devolvió %v, se esperaba errFetchAborted", res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("el seguidor no volvió tras el pánico del líder")
	}
	select {
	case <-leaderDone:
	case <-time.After(2 * time.Second):
		t.Fatal("la lectura del líder no terminó")
	}

	// El flight se liberó: una lectura posterior vuelve a descargar con normalidad.
	if n, err := reader.ReadAtContext(context.Background(), make([]byte, 10), 0); err != nil || n != 10 {
		t.Fatalf("lectura posterior = (%d, %v), se esperaba (10, nil)", n, err)
	}
}

// Un vencimiento (DeadlineExceeded) del líder puede ser un timeout real de la
// descarga: el seguidor debe heredar el error, no reintentar.
func TestFollowerDoesNotRetryWhenLeaderDeadlineExceeded(t *testing.T) {
	file := &model.FileItem{ID: 9, FileName: "e.mkv", FileSize: 100}
	c := cache.NewMemoryChunkCache(1)
	var calls int32
	reader := NewFileReader(file, 64, 0, c, func(ctx context.Context, _ *model.FileItem, _ int, size int) ([]byte, error) {
		atomic.AddInt32(&calls, 1)
		return make([]byte, size), nil
	})

	// Flight ya terminado por un líder cuyo fetcher venció.
	done := make(chan struct{})
	close(done)
	reader.inflight[0] = &inFlightChunk{done: done, err: context.DeadlineExceeded}

	_, err := reader.getOrFetchChunk(context.Background(), 0)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("getOrFetchChunk() = %v, se esperaba context.DeadlineExceeded", err)
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("el seguidor invocó el fetcher %d veces; no debía reintentar", got)
	}
}

// El seguidor recibe los datos del propio flight aunque la caché no los tenga
// (p. ej. porque los expulsó): nunca depende de volver a encontrarlos en ella.
func TestFollowerUsesFlightDataWhenCacheMisses(t *testing.T) {
	file := &model.FileItem{ID: 10, FileName: "f.mkv", FileSize: 100}
	c := cache.NewMemoryChunkCache(1)
	var calls int32
	reader := NewFileReader(file, 64, 0, c, func(ctx context.Context, _ *model.FileItem, _ int, size int) ([]byte, error) {
		atomic.AddInt32(&calls, 1)
		return nil, errors.New("no debería descargarse de nuevo")
	})

	done := make(chan struct{})
	close(done)
	reader.inflight[0] = &inFlightChunk{done: done, data: make([]byte, 64)}

	data, err := reader.getOrFetchChunk(context.Background(), 0)
	if err != nil || len(data) != 64 {
		t.Fatalf("getOrFetchChunk() = (%d bytes, %v), se esperaban 64 bytes y nil", len(data), err)
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("se invocó el fetcher %d veces; los datos estaban en el flight", got)
	}
}
