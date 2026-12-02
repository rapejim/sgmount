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

func TestFetchChunkReturnsStartupErrorWithoutCallingTelegramAPI(t *testing.T) {
	client := NewClient(&config.Config{})
	startupErr := errors.New("Telegram authentication failed")
	client.markReady(startupErr)

	_, err := client.FetchChunk(context.Background(), &model.FileItem{ID: 1}, 0, 1024)
	if !errors.Is(err, startupErr) {
		t.Fatalf("FetchChunk() error = %v, want wrapped startup error", err)
	}
}

func TestHelperParallelismWaitsForReadyPublication(t *testing.T) {
	client := NewClient(&config.Config{})
	client.botHelpers = true
	client.helperBots = []*Client{{}, {}}

	if got := client.HelperParallelism(); got != 1 {
		t.Fatalf("HelperParallelism() before ready = %d, want 1", got)
	}

	client.markReady(nil)
	if got := client.HelperParallelism(); got != 2 {
		t.Fatalf("HelperParallelism() after ready = %d, want 2", got)
	}
}

func TestConcurrentHelperParallelismAndReadyPublication(t *testing.T) {
	client := NewClient(&config.Config{})
	client.botHelpers = true
	client.helperBots = []*Client{{}, {}}

	done := make(chan struct{})
	go func() {
		client.markReady(nil)
		close(done)
	}()

	for i := 0; i < 1000; i++ {
		got := client.HelperParallelism()
		if got != 1 && got != 2 {
			t.Fatalf("HelperParallelism() = %d, want 1 before readiness or 2 after", got)
		}
	}
	<-done
	if got := client.HelperParallelism(); got != 2 {
		t.Fatalf("HelperParallelism() after publication = %d, want 2", got)
	}
}
