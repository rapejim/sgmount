package telegram

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/config"
	"github.com/rapejim/sgmount/internal/model"
)

func TestFetchChunkBeforeTelegramReadyReturnsContextError(t *testing.T) {
	client := NewClient(&config.Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	_, err := client.FetchChunk(ctx, &model.FileItem{ID: 1}, 0, 1024)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("FetchChunk() error = %v, want context deadline exceeded", err)
	}
}

func TestFetchChunkReadinessTimeoutReturnsNotReady(t *testing.T) {
	client := NewClient(&config.Config{})
	client.ready.setTimeout(10 * time.Millisecond)

	// El contexto no vence: debe ser el timeout de readiness el que corte la espera.
	_, err := client.FetchChunk(context.Background(), &model.FileItem{ID: 1}, 0, 1024)
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("FetchChunk() error = %v, want ErrNotReady", err)
	}
}

func TestFetchChunkReturnsStartupErrorWithoutCallingTelegramAPI(t *testing.T) {
	client := NewClient(&config.Config{})
	startupErr := errors.New("Telegram authentication failed")
	client.markReady(startupErr)

	_, err := client.FetchChunk(context.Background(), &model.FileItem{ID: 1}, 0, 1024)
	if !errors.Is(err, startupErr) {
		t.Fatalf("FetchChunk() error = %v, want wrapped startup error", err)
	}
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("FetchChunk() error = %v, want ErrNotReady", err)
	}
}

// Start debe publicar el error aunque falle antes de conectar. Con una sesión
// que no es Base64 el fallo ocurre sin tocar la red.
func TestStartFailurePublishesErrorToReaders(t *testing.T) {
	client := NewClient(&config.Config{StringSession: "%%%no-es-base64%%%"})

	if err := client.Start(context.Background(), func(context.Context) error { return nil }); err == nil {
		t.Fatal("Start() = nil, se esperaba un error por sesión inválida")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := client.WaitReady(ctx)
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("WaitReady() = %v, se esperaba ErrNotReady con el error de arranque", err)
	}
	if _, err := client.FetchChunk(ctx, &model.FileItem{ID: 1}, 0, 1024); !errors.Is(err, ErrNotReady) {
		t.Fatalf("FetchChunk() error = %v, want ErrNotReady", err)
	}
}

func TestFinishStartWithoutErrorMarksPendingClientAsUnavailable(t *testing.T) {
	client := NewClient(&config.Config{})

	// Run devolvió nil sin haber llegado a estar listo: no debe dejar a los lectores esperando.
	client.finishStart(nil)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := client.WaitReady(ctx); !errors.Is(err, ErrNotReady) {
		t.Fatalf("WaitReady() = %v, se esperaba ErrNotReady", err)
	}
}

func TestFetchChunkAfterSessionEndsFailsFast(t *testing.T) {
	client := NewClient(&config.Config{})
	client.markReady(nil)
	client.finishStart(errors.New("conexión perdida"))

	// Si siguiera "listo", FetchChunk llegaría a rawAPI (nil en este test) y entraría en pánico.
	if _, err := client.FetchChunk(context.Background(), &model.FileItem{ID: 1}, 0, 1024); !errors.Is(err, ErrNotReady) {
		t.Fatalf("FetchChunk() error = %v, want ErrNotReady", err)
	}
}

func TestWaitReadyReturnsNilOnceReady(t *testing.T) {
	client := NewClient(&config.Config{})
	client.markReady(nil)

	if err := client.WaitReady(context.Background()); err != nil {
		t.Fatalf("WaitReady() = %v, se esperaba nil", err)
	}
}

func TestResetReadyAllowsAnotherStartupAttempt(t *testing.T) {
	client := NewClient(&config.Config{})
	client.markReady(errors.New("primer intento fallido"))

	client.resetReady()

	// Generación nueva: pendiente hasta que se publique.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := client.WaitReady(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitReady() tras reset = %v, se esperaba context.DeadlineExceeded", err)
	}

	client.markReady(nil)
	if err := client.WaitReady(context.Background()); err != nil {
		t.Fatalf("WaitReady() tras segundo arranque = %v, se esperaba nil", err)
	}
}

var parallelismTestFile = &model.FileItem{ID: 77, FileName: "p.mkv"}

// withTwoCopies registra que los dos bots de client tienen copia del fichero.
func withTwoCopies(client *Client, bots []*Client) {
	client.helperMu.Lock()
	defer client.helperMu.Unlock()
	client.helperFiles[parallelismTestFile.ID] = &helperFileState{locations: map[*Client]*helperLocation{bots[0]: {}, bots[1]: {}}}
}

func TestPrefetchParallelismWaitsForReadyPublication(t *testing.T) {
	client := NewClient(&config.Config{})
	client.botHelpers = true
	client.helperBots = []*Client{{}, {}}
	withTwoCopies(client, client.helperBots)

	if got := client.PrefetchParallelism(parallelismTestFile); got != 1 {
		t.Fatalf("PrefetchParallelism() before ready = %d, want 1", got)
	}

	client.markReady(nil)
	if got := client.PrefetchParallelism(parallelismTestFile); got != 2 {
		t.Fatalf("PrefetchParallelism() after ready = %d, want 2", got)
	}
}

// Sin copias del fichero en los bots (o con una sola) la precarga no va en
// paralelo: cada chunk lo descargaría el mismo bot o el Userbot.
func TestPrefetchParallelismCountsCopiesOfTheFile(t *testing.T) {
	client := NewClient(&config.Config{})
	client.botHelpers = true
	client.helperBots = []*Client{{}, {}, {}}
	client.markReady(nil)
	if got := client.PrefetchParallelism(parallelismTestFile); got != 1 {
		t.Fatalf("sin copias: PrefetchParallelism() = %d, want 1", got)
	}
	withTwoCopies(client, client.helperBots)
	if got := client.PrefetchParallelism(parallelismTestFile); got != 2 {
		t.Fatalf("con 2 copias: PrefetchParallelism() = %d, want 2", got)
	}
	if got := client.PrefetchParallelism(&model.FileItem{ID: 1}); got != 1 {
		t.Fatalf("otro fichero: PrefetchParallelism() = %d, want 1", got)
	}
}

func TestPrefetchParallelismIsOneAfterSessionEnds(t *testing.T) {
	client := NewClient(&config.Config{})
	client.botHelpers = true
	client.helperBots = []*Client{{}, {}}
	withTwoCopies(client, client.helperBots)
	client.markReady(nil)

	client.finishStart(nil)

	if got := client.PrefetchParallelism(parallelismTestFile); got != 1 {
		t.Fatalf("PrefetchParallelism() after session end = %d, want 1", got)
	}
}

// Reproduce lo que hace startHelpers: los campos se escriben en una goroutine y
// después se publica la readiness, mientras otra goroutine consulta el
// paralelismo. Sin la comprobación de readiness en PrefetchParallelism, `go test
// -race` detecta aquí la carrera sobre botHelpers y helperBots.
func TestConcurrentPrefetchParallelismAndReadyPublication(t *testing.T) {
	client := NewClient(&config.Config{})
	bots := []*Client{{}, {}}
	withTwoCopies(client, bots)

	done := make(chan struct{})
	go func() {
		defer close(done)
		client.helperBots = bots
		client.botHelpers = true
		client.markReady(nil)
	}()

	for i := 0; i < 1000; i++ {
		got := client.PrefetchParallelism(parallelismTestFile)
		if got != 1 && got != 2 {
			t.Fatalf("PrefetchParallelism() = %d, want 1 before readiness or 2 after", got)
		}
	}
	<-done
	if got := client.PrefetchParallelism(parallelismTestFile); got != 2 {
		t.Fatalf("PrefetchParallelism() after publication = %d, want 2", got)
	}
}
