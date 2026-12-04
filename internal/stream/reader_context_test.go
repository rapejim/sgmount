package stream

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/model"
)

func TestReadAtContextReturnsContextErrorWhenCancelled(t *testing.T) {
	file := &model.FileItem{ID: 1, FileName: "a.mkv", FileSize: 100}
	c := cache.NewMemoryChunkCache(1)
	started := make(chan struct{})
	reader := NewFileReader(file, 64, 0, c, func(ctx context.Context, _ *model.FileItem, _ int, _ int) ([]byte, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := reader.ReadAtContext(ctx, make([]byte, 10), 0)
		result <- err
	}()
	<-started
	cancel()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ReadAtContext() = %v, se esperaba context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadAtContext() no volvió tras cancelar el contexto")
	}
}

func TestReadAtContextCancelledWhileWaitingForSharedChunk(t *testing.T) {
	file := &model.FileItem{ID: 2, FileName: "b.mkv", FileSize: 100}
	c := cache.NewMemoryChunkCache(1)
	leaderStarted := make(chan struct{})
	release := make(chan struct{})
	reader := NewFileReader(file, 64, 0, c, func(ctx context.Context, _ *model.FileItem, _ int, size int) ([]byte, error) {
		close(leaderStarted)
		<-release
		return make([]byte, size), nil
	})

	leaderDone := make(chan error, 1)
	go func() {
		_, err := reader.ReadAtContext(context.Background(), make([]byte, 10), 0)
		leaderDone <- err
	}()
	<-leaderStarted

	// El seguidor espera la descarga compartida y se cancela mientras tanto.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := reader.ReadAtContext(ctx, make([]byte, 10), 0)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ReadAtContext() del seguidor = %v, se esperaba context.DeadlineExceeded", err)
	}

	close(release)
	if err := <-leaderDone; err != nil {
		t.Fatalf("la lectura del líder falló: %v", err)
	}
}

// Si quien lidera una descarga compartida se cancela, un seguidor con contexto
// vivo no debe heredar context.Canceled: reintenta y obtiene los datos.
func TestSharedChunkFollowerRetriesWhenLeaderIsCancelled(t *testing.T) {
	file := &model.FileItem{ID: 3, FileName: "c.mkv", FileSize: 100}
	c := cache.NewMemoryChunkCache(1)
	var calls int32
	leaderStarted := make(chan struct{})
	reader := NewFileReader(file, 64, 0, c, func(ctx context.Context, _ *model.FileItem, _ int, size int) ([]byte, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			close(leaderStarted)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return make([]byte, size), nil
	})

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	defer cancelLeader()

	var wg sync.WaitGroup
	var leaderErr, followerErr error
	var followerRead int

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, leaderErr = reader.ReadAtContext(leaderCtx, make([]byte, 10), 0)
	}()
	<-leaderStarted

	wg.Add(1)
	go func() {
		defer wg.Done()
		followerRead, followerErr = reader.ReadAtContext(context.Background(), make([]byte, 10), 0)
	}()
	// Margen para que el seguidor se enganche a la descarga del líder. Si llegara
	// después, descargaría por su cuenta y el resultado esperado sería el mismo.
	time.Sleep(50 * time.Millisecond)
	cancelLeader()
	wg.Wait()

	if !errors.Is(leaderErr, context.Canceled) {
		t.Fatalf("el líder devolvió %v, se esperaba context.Canceled", leaderErr)
	}
	if followerErr != nil {
		t.Fatalf("el seguidor devolvió %v, no debería heredar la cancelación del líder", followerErr)
	}
	if followerRead != 10 {
		t.Fatalf("el seguidor leyó %d bytes, se esperaban 10", followerRead)
	}
	if got := atomic.LoadInt32(&calls); got < 2 {
		t.Fatalf("el fetcher se invocó %d veces, se esperaban al menos 2 (líder y reintento)", got)
	}
}
