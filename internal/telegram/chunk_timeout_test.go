package telegram

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/floodwait"
)

// shortChunkTimeout acorta el tiempo máximo de upload.getFile en el test.
func shortChunkTimeout(t *testing.T) {
	t.Helper()
	prevTimeout, prevSlow := chunkRequestTimeout, chunkRequestSlow
	chunkRequestTimeout, chunkRequestSlow = 100*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { chunkRequestTimeout, chunkRequestSlow = prevTimeout, prevSlow })
}

// hangFirst simula un upload.getFile que no responde en la primera llamada.
func hangFirst() *fakeUploadInvoker {
	return &fakeUploadInvoker{respond: func(ctx context.Context, call int) ([]byte, error) {
		if call == 1 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return make([]byte, 1024), nil
	}}
}

// Una petición sin respuesta se cancela al agotar el tiempo máximo.
func TestGetFileTimesOut(t *testing.T) {
	shortChunkTimeout(t)
	client := newFloodTestClient(time.Minute, hangFirst())
	started := time.Now()
	_, err := client.fetchChunkAt(context.Background(), testFile, 0, 1024, &helperLocation{id: testFile.ID})
	if !errors.Is(err, errChunkTimeout) {
		t.Fatalf("fetchChunkAt() error = %v, se esperaba errChunkTimeout", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("tardó %s: debía cortar al agotar el tiempo máximo", elapsed)
	}
	if !isTransientChunkError(err) {
		t.Fatal("un tiempo máximo agotado debe reintentarse como error temporal")
	}
}

// Con el Userbot solo, el chunk se reintenta tras agotar el tiempo máximo.
func TestUserbotRetriesAfterTimeout(t *testing.T) {
	shortChunkTimeout(t)
	client := newFloodTestClient(time.Minute, hangFirst())
	ctx := floodwait.WithStart(context.Background(), time.Now())
	data, err := client.fetchChunkWithUserRetry(ctx, testFile, 0, 1024)
	if err != nil || len(data) != 1024 {
		t.Fatalf("fetchChunkWithUserRetry() = %d bytes, %v; se esperaba el chunk", len(data), err)
	}
}

// Un bot que no responde se pausa y el chunk lo descarga otro bot con copia,
// sin reenviar el fichero.
func TestHelperTimeoutPausesBotAndRetries(t *testing.T) {
	shortChunkTimeout(t)
	api := newFakeHelperAPI()
	client, bots, sends := newMultiBotClient(api, 2, 0)
	client.cfg.ReadFloodWaitMax = time.Minute
	client.cfg.BotHelperErrorPause = time.Hour
	client.cfg.BotHelperScaleInterval = time.Hour
	defer stopHelperTimers(client)
	withCopies(t, client, bots[0], bots[1])
	before := sends()
	botsWithInvoker(bots, hangFirst())

	ctx := floodwait.WithStart(context.Background(), time.Now())
	data, err := client.fetchChunkWithHelper(ctx, helperTestFile, 0, 1024)
	if err != nil || len(data) != 1024 {
		t.Fatalf("fetchChunkWithHelper() = %d bytes, %v; se esperaba el chunk", len(data), err)
	}
	paused := 0
	for _, bot := range bots {
		if !bot.helperAvailable(time.Now()) {
			paused++
		}
	}
	if paused != 1 {
		t.Fatalf("bots en pausa = %d, se esperaba 1 (el que no respondió)", paused)
	}
	client.helperForwardWG.Wait()
	if n := sends() - before; n != 0 {
		t.Fatalf("reenvíos tras el tiempo máximo = %d, se esperaban 0", n)
	}
}
