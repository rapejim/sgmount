package stream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/model"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Una lectura atascada se avisa mientras sigue en curso y, si se cancela,
// también al terminar.
func TestStuckReadIsLogged(t *testing.T) {
	prev := slowReadThreshold
	slowReadThreshold = 50 * time.Millisecond
	t.Cleanup(func() { slowReadThreshold = prev })
	logs := &syncBuffer{}
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	file := &model.FileItem{ID: 7, FileName: "atascada.mkv", FileSize: 4096}
	fetcher := func(ctx context.Context, _ *model.FileItem, _, _ int) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	reader := NewFileReader(file, 1024, 0, cache.NewMemoryChunkCache(1), fetcher)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = reader.ReadAtContext(ctx, make([]byte, 100), 2048)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logs.String(), "Lectura atascada") {
		if time.Now().After(deadline) {
			t.Fatalf("no se avisó de la lectura atascada; logs: %s", logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), "chunk=2") {
		t.Fatalf("el aviso debe indicar el chunk que espera; logs: %s", logs.String())
	}
	cancel()
	<-done
	if !strings.Contains(logs.String(), "cancelada") {
		t.Fatalf("no se registró la lectura cancelada; logs: %s", logs.String())
	}
}

// Una lectura lenta del último chunk termina con io.EOF, pero los datos
// llegaron bien: no se avisa como error, sino como lectura lenta.
func TestSlowReadAtEOFIsNotAnError(t *testing.T) {
	prev := slowReadThreshold
	slowReadThreshold = 50 * time.Millisecond
	t.Cleanup(func() { slowReadThreshold = prev })
	logs := &syncBuffer{}
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	file := &model.FileItem{ID: 8, FileName: "final.mkv", FileSize: 4000}
	fetcher := func(ctx context.Context, f *model.FileItem, part, chunkSize int) ([]byte, error) {
		time.Sleep(100 * time.Millisecond)
		return make([]byte, f.ChunkLen(part, chunkSize)), nil
	}
	reader := NewFileReader(file, 1024, 0, cache.NewMemoryChunkCache(1), fetcher)
	n, err := reader.ReadAtContext(context.Background(), make([]byte, 200), 3900)
	if n != 100 || !errors.Is(err, io.EOF) {
		t.Fatalf("lectura = %d, %v; quiero 100, io.EOF", n, err)
	}
	if strings.Contains(logs.String(), "cancelada") {
		t.Fatalf("EOF no debe avisarse como error; logs: %s", logs.String())
	}
	if !strings.Contains(logs.String(), "Telegram tardó") {
		t.Fatalf("falta el aviso de lectura lenta; logs: %s", logs.String())
	}
}
