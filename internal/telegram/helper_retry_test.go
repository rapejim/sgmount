package telegram

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/rapejim/sgmount/internal/floodwait"
)

// botsWithInvoker da a cada bot del cliente un upload.getFile simulado común.
func botsWithInvoker(bots []*Client, invoker *fakeUploadInvoker) {
	for _, bot := range bots {
		bot.isHelper = true
		bot.rawAPI = tg.NewClient(invoker)
	}
}

func timeoutErr() error { return tgerr.New(-503, "Timeout") }

func TestIsTransientChunkError(t *testing.T) {
	if !isTransientChunkError(timeoutErr()) {
		t.Fatal("-503 Timeout debe ser un error temporal")
	}
	if isTransientChunkError(floodErr("3")) || isTransientChunkError(errors.New("otro")) {
		t.Fatal("FLOOD_WAIT u otros errores no son errores temporales del chunk")
	}
}

// Un -503 con una parte se reintenta tras una espera, sin pausar el bot ni
// reenviar el fichero a otro.
func TestHelperTransientErrorRetriesWithoutPause(t *testing.T) {
	api := newFakeHelperAPI()
	client, bots, sends := newMultiBotClient(api, 3, 0)
	client.cfg.ReadFloodWaitMax = time.Minute
	client.cfg.BotHelperErrorPause = time.Hour
	client.cfg.BotHelperScaleInterval = time.Hour
	defer stopHelperTimers(client)
	withCopies(t, client, bots[0])
	before := sends()
	invoker := &fakeUploadInvoker{respond: func(_ context.Context, call int) ([]byte, error) {
		if call == 1 {
			return nil, timeoutErr()
		}
		return make([]byte, 1024), nil
	}}
	botsWithInvoker(bots, invoker)

	ctx := floodwait.WithStart(context.Background(), time.Now())
	started := time.Now()
	data, err := client.fetchChunkWithHelper(ctx, helperTestFile, 0, 1024)
	if err != nil || len(data) != 1024 {
		t.Fatalf("fetchChunkWithHelper() = %d bytes, %v; se esperaba el chunk", len(data), err)
	}
	if elapsed := time.Since(started); elapsed < time.Second {
		t.Fatalf("el reintento llegó a los %s: debe esperar antes de repetir", elapsed)
	}
	for _, bot := range bots {
		if !bot.helperAvailable(time.Now()) {
			t.Fatalf("%s quedó en pausa por un error temporal del chunk", bot.botUsername)
		}
	}
	client.helperForwardWG.Wait()
	if n := sends() - before; n != 0 {
		t.Fatalf("reenvíos tras un -503 = %d, se esperaban 0", n)
	}
}

// Una precarga no reintenta un -503: lo cede, y una lectura que comparta la
// descarga debe reintentarla por su cuenta.
func TestHelperTransientErrorPrefetchDefers(t *testing.T) {
	api := newFakeHelperAPI()
	client, bots, _ := newMultiBotClient(api, 1, 0)
	client.cfg.ReadFloodWaitMax = time.Minute
	defer stopHelperTimers(client)
	withCopies(t, client, bots[0])
	invoker := &fakeUploadInvoker{respond: func(context.Context, int) ([]byte, error) { return nil, timeoutErr() }}
	botsWithInvoker(bots, invoker)

	started := time.Now()
	_, err := client.fetchChunkWithHelper(floodwait.WithoutWait(context.Background()), helperTestFile, 0, 1024)
	if err == nil || !floodwait.IsSkipped(err) {
		t.Fatalf("error = %v, se esperaba un error cedido (floodwait.IsSkipped)", err)
	}
	if !floodwait.RetryableBy(context.Background(), err) {
		t.Fatal("una lectura que puede esperar debe reintentar la descarga cedida")
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("la precarga tardó %s: no debe esperar para reintentar", elapsed)
	}
}

// Un FLOOD_WAIT corto de un bot lo pausa solo lo que dura la espera y el chunk
// lo descarga otro bot con copia, sin reenvíos.
func TestHelperFloodWaitPausesOnlyForTheWait(t *testing.T) {
	api := newFakeHelperAPI()
	client, bots, sends := newMultiBotClient(api, 2, 0)
	client.cfg.ReadFloodWaitMax = time.Minute
	client.cfg.BotHelperErrorPause = time.Hour
	client.cfg.BotHelperScaleInterval = time.Hour
	defer stopHelperTimers(client)
	withCopies(t, client, bots[0], bots[1])
	before := sends()
	invoker := &fakeUploadInvoker{respond: func(_ context.Context, call int) ([]byte, error) {
		if call == 1 {
			return nil, floodErr("2")
		}
		return make([]byte, 1024), nil
	}}
	botsWithInvoker(bots, invoker)

	ctx := floodwait.WithStart(context.Background(), time.Now())
	if _, err := client.fetchChunkWithHelper(ctx, helperTestFile, 0, 1024); err != nil {
		t.Fatalf("fetchChunkWithHelper() error = %v", err)
	}
	paused := 0
	for _, bot := range bots {
		if until := time.Unix(0, bot.helperPausedUntil.Load()); time.Until(until) > 0 {
			paused++
			if time.Until(until) > 3*time.Second {
				t.Fatalf("%s en pausa %s: debe durar solo el FLOOD_WAIT", bot.botUsername, time.Until(until))
			}
		}
	}
	if paused != 1 {
		t.Fatalf("bots en pausa = %d, se esperaba 1", paused)
	}
	client.helperForwardWG.Wait()
	if n := sends() - before; n != 0 {
		t.Fatalf("reenvíos tras un FLOOD_WAIT de bot = %d, se esperaban 0", n)
	}
}

// Tras fallos reales seguidos solo se hace un reenvío urgente por fichero en
// cada BOT_HELPER_SCALE_INTERVAL_SECONDS.
func TestHelperUrgentForwardsAreCapped(t *testing.T) {
	api := newFakeHelperAPI()
	client, bots, sends := newMultiBotClient(api, 3, 0)
	client.cfg.BotHelperScaleInterval = time.Hour
	defer stopHelperTimers(client)
	state := withCopies(t, client)
	before := sends()
	owner := firstCopy(client, state)
	if owner == nil {
		t.Fatal("el primer bot no recibió la copia")
	}

	// Un bot con copia ocupado y otro que falla: hay reenvío urgente.
	busy, releaseBusy := pick(client)
	defer releaseBusy()
	if busy != owner {
		t.Fatalf("lo descarga %v, se esperaba el bot con copia", busy)
	}
	client.helperMu.Lock()
	state.busy[owner]++ // simula una segunda descarga en curso con el mismo bot
	client.helperMu.Unlock()
	next, _ := client.retryHelper(helperTestFile, state, owner, true)
	client.releaseHelper(helperTestFile.ID, state, next)
	client.helperForwardWG.Wait()
	if n := sends() - before; n != 1 {
		t.Fatalf("reenvíos tras el primer fallo = %d, se esperaba 1", n)
	}

	// Segundo fallo en el mismo intervalo: no hay otro reenvío urgente.
	client.helperMu.Lock()
	state.busy[owner]++
	client.helperMu.Unlock()
	next, _ = client.retryHelper(helperTestFile, state, owner, true)
	client.releaseHelper(helperTestFile.ID, state, next)
	client.helperForwardWG.Wait()
	if n := sends() - before; n != 1 {
		t.Fatalf("reenvíos tras dos fallos seguidos = %d, se esperaba 1", n)
	}
	_ = bots
}

func firstCopy(client *Client, state *helperFileState) *Client {
	client.helperMu.Lock()
	defer client.helperMu.Unlock()
	for bot := range state.locations {
		return bot
	}
	return nil
}

// Las lecturas pasan por delante de la precarga en el turno de un bot.
func TestHelperSlotReadsFirst(t *testing.T) {
	var slot helperSlot
	if err := slot.acquire(context.Background(), true, 1); err != nil {
		t.Fatal(err)
	}
	order := make(chan string, 2)
	prefetchQueued := make(chan struct{})
	go func() {
		close(prefetchQueued)
		if slot.acquire(context.Background(), false, 1) == nil {
			order <- "precarga"
			slot.release(1)
		}
	}()
	<-prefetchQueued
	waitQueued(t, &slot, 1)
	go func() {
		if slot.acquire(context.Background(), true, 1) == nil {
			order <- "lectura"
			slot.release(1)
		}
	}()
	waitQueued(t, &slot, 2)
	slot.release(1)
	if first := <-order; first != "lectura" {
		t.Fatalf("primero entró %q, se esperaba la lectura", first)
	}
	<-order
}

// Una espera cancelada no se queda con el turno.
func TestHelperSlotCancel(t *testing.T) {
	var slot helperSlot
	_ = slot.acquire(context.Background(), true, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- slot.acquire(ctx, false, 1) }()
	waitQueued(t, &slot, 1)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire() = %v, se esperaba context.Canceled", err)
	}
	slot.release(1)
	if err := slot.acquire(context.Background(), true, 1); err != nil {
		t.Fatalf("el turno debía quedar libre: %v", err)
	}
}

func waitQueued(t *testing.T, slot *helperSlot, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		slot.mu.Lock()
		queued := len(slot.reads) + len(slot.prefetch)
		slot.mu.Unlock()
		if queued >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("no llegaron %d esperas al turno", n)
}

// Con un FLOOD_WAIT largo del Userbot (10 s o más), una lectura no lo espera:
// se reenvía el fichero a un bot, aunque no se haya llegado al mínimo de
// chunks, y el chunk lo descarga ese bot.
func TestUserbotLongFloodWaitForwardsToHelper(t *testing.T) {
	api := newFakeHelperAPI()
	client, bots, sends := newMultiBotClient(api, 2, 16)
	client.cfg.ReadFloodWaitMax = time.Minute
	client.cfg.BotHelperScaleInterval = time.Hour
	defer stopHelperTimers(client)
	invoker := &fakeUploadInvoker{respond: func(context.Context, int) ([]byte, error) { return make([]byte, 1024), nil }}
	botsWithInvoker(bots, invoker)
	client.floodGate.Note(12 * time.Second)

	ctx := floodwait.WithStart(context.Background(), time.Now())
	started := time.Now()
	data, err := client.fetchChunkWithHelper(ctx, helperTestFile, 0, 1024)
	if err != nil || len(data) != 1024 {
		t.Fatalf("fetchChunkWithHelper() = %d bytes, %v; se esperaba el chunk", len(data), err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("la lectura tardó %s: no debe esperar el FLOOD_WAIT del Userbot", elapsed)
	}
	client.helperForwardWG.Wait()
	if n := sends(); n != 1 {
		t.Fatalf("reenvíos = %d, se esperaba 1", n)
	}
	if invoker.calls.Load() != 1 {
		t.Fatalf("descargas del bot = %d, se esperaba 1", invoker.calls.Load())
	}
}

// Un FLOOD_WAIT corto del Userbot (menos de 10 s) se espera sin reenviar.
func TestUserbotShortFloodWaitWaits(t *testing.T) {
	api := newFakeHelperAPI()
	client, _, sends := newMultiBotClient(api, 2, 16)
	client.cfg.ReadFloodWaitMax = time.Minute
	defer stopHelperTimers(client)
	invoker := &fakeUploadInvoker{respond: func(context.Context, int) ([]byte, error) { return make([]byte, 1024), nil }}
	client.rawAPI = tg.NewClient(invoker)
	client.floodGate.Note(100 * time.Millisecond)

	ctx := floodwait.WithStart(context.Background(), time.Now())
	started := time.Now()
	if _, err := client.fetchChunkWithHelper(ctx, helperTestFile, 0, 1024); err != nil {
		t.Fatalf("fetchChunkWithHelper() error = %v", err)
	}
	if elapsed := time.Since(started); elapsed < 80*time.Millisecond {
		t.Fatalf("la lectura volvió en %s: debía esperar el FLOOD_WAIT corto", elapsed)
	}
	client.helperForwardWG.Wait()
	if n := sends(); n != 0 {
		t.Fatalf("reenvíos = %d con un FLOOD_WAIT corto, se esperaban 0", n)
	}
}
