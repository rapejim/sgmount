package stream

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/floodwait"
	"github.com/rapejim/sgmount/internal/model"
)

// La precarga no debe esperar FLOOD_WAIT; la lectura en primer plano sí puede.
// Se comprueba en los dos modos de precarga: secuencial y con varios workers.
func TestPrefetchContextForbidsFloodWaitWaits(t *testing.T) {
	for _, workers := range []int{1, 3} {
		file := &model.FileItem{ID: 10, FileName: "p.mkv", FileSize: 64 * 6}
		var mu sync.Mutex
		allowed := make(map[int]bool)
		var fetched sync.WaitGroup
		fetched.Add(6) // chunks 0-2 en primer plano + 3 precargados
		reader := NewFileReader(file, 64, 3, cache.NewMemoryChunkCache(1), func(ctx context.Context, _ *model.FileItem, part int, size int) ([]byte, error) {
			mu.Lock()
			allowed[part] = floodwait.WaitAllowed(ctx)
			mu.Unlock()
			fetched.Done()
			return make([]byte, size), nil
		}, func() int { return workers })

		// Lectura secuencial de 3 chunks: dispara la precarga (SGM-016).
		if _, err := reader.ReadAtContext(context.Background(), make([]byte, 64*3), 0); err != nil {
			t.Fatalf("workers=%d: ReadAtContext() error = %v", workers, err)
		}
		waitGroupWithTimeout(t, &fetched, 2*time.Second)

		mu.Lock()
		for part := 0; part <= 2; part++ {
			if !allowed[part] {
				t.Errorf("workers=%d: la lectura en primer plano del chunk %d debe poder esperar FLOOD_WAIT", workers, part)
			}
		}
		for part := 3; part <= 5; part++ {
			if allowed[part] {
				t.Errorf("workers=%d: la precarga del chunk %d no debe esperar FLOOD_WAIT", workers, part)
			}
		}
		mu.Unlock()
	}
}

func TestReadAtContextRecordsReadStart(t *testing.T) {
	file := &model.FileItem{ID: 11, FileName: "s.mkv", FileSize: 100}
	var hasStart atomic.Bool
	reader := NewFileReader(file, 64, 0, cache.NewMemoryChunkCache(1), func(ctx context.Context, _ *model.FileItem, _ int, size int) ([]byte, error) {
		_, ok := floodwait.Start(ctx)
		hasStart.Store(ok)
		return make([]byte, size), nil
	})
	if _, err := reader.ReadAtContext(context.Background(), make([]byte, 10), 0); err != nil {
		t.Fatalf("ReadAtContext() error = %v", err)
	}
	if !hasStart.Load() {
		t.Fatal("el fetcher no recibió el inicio de la lectura: el tope de FLOOD_WAIT se contaría por chunk")
	}
}

// Si la precarga lidera la descarga de un chunk y la abandona por FLOOD_WAIT,
// la lectura en primer plano que la esperaba reintenta en lugar de recibir EIO.
func TestForegroundReadRetriesAfterPrefetchSkipsFloodWait(t *testing.T) {
	file := &model.FileItem{ID: 12, FileName: "f.mkv", FileSize: 100}
	var calls atomic.Int32
	leaderStarted := make(chan struct{})
	release := make(chan struct{})
	reader := NewFileReader(file, 64, 0, cache.NewMemoryChunkCache(1), func(ctx context.Context, _ *model.FileItem, _ int, size int) ([]byte, error) {
		if calls.Add(1) == 1 {
			close(leaderStarted)
			<-release
			return nil, &floodwait.Error{Wait: time.Minute, Skipped: true}
		}
		return make([]byte, size), nil
	})

	var wg sync.WaitGroup
	var leaderErr, followerErr error
	var followerRead int
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, leaderErr = reader.getOrFetchChunk(prefetchContext(context.Background()), 0)
	}()
	<-leaderStarted

	wg.Add(1)
	go func() {
		defer wg.Done()
		followerRead, followerErr = reader.ReadAtContext(context.Background(), make([]byte, 10), 0)
	}()
	// Margen para que la lectura se enganche a la descarga de la precarga.
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	if !floodwait.IsSkipped(leaderErr) {
		t.Fatalf("la precarga devolvió %v, se esperaba una espera omitida", leaderErr)
	}
	if followerErr != nil || followerRead != 10 {
		t.Fatalf("la lectura devolvió (%d, %v), se esperaba (10, nil): no debe heredar el fallo de la precarga", followerRead, followerErr)
	}
	if got := calls.Load(); got < 2 {
		t.Fatalf("el fetcher se invocó %d veces, se esperaban al menos 2", got)
	}
}

// Otra precarga que se encuentre la misma situación no reintenta: tampoco
// puede esperar, así que hereda el fallo y la precarga se abandona.
func TestPrefetchFollowerDoesNotRetrySkippedFloodWait(t *testing.T) {
	file := &model.FileItem{ID: 13, FileName: "g.mkv", FileSize: 100}
	var calls atomic.Int32
	leaderStarted := make(chan struct{})
	release := make(chan struct{})
	reader := NewFileReader(file, 64, 0, cache.NewMemoryChunkCache(1), func(ctx context.Context, _ *model.FileItem, _ int, size int) ([]byte, error) {
		if calls.Add(1) == 1 {
			close(leaderStarted)
			<-release
		}
		return nil, &floodwait.Error{Wait: time.Minute, Skipped: true}
	})

	var wg sync.WaitGroup
	var followerErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = reader.getOrFetchChunk(prefetchContext(context.Background()), 0)
	}()
	<-leaderStarted
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, followerErr = reader.getOrFetchChunk(prefetchContext(context.Background()), 0)
	}()
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	if !floodwait.IsSkipped(followerErr) {
		t.Fatalf("la segunda precarga devolvió %v, se esperaba el fallo heredado", followerErr)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("el fetcher se invocó %d veces, se esperaba 1", got)
	}
}

func waitGroupWithTimeout(t *testing.T, wg *sync.WaitGroup, timeout time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatal("tiempo de espera agotado esperando las descargas")
	}
}
