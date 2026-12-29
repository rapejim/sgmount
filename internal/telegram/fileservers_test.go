package telegram

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gotd/td/rpc"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/rapejim/sgmount/internal/model"
)

var dcTestFile = &model.FileItem{ID: 43, FileName: "disco.flac", FileSize: 4096, DCID: 4}

func okChunk(context.Context, int) ([]byte, error) { return make([]byte, 1024), nil }

// newFileServersClient devuelve un cliente con servidores de ficheros y
// normales simulados, sin esperas entre reenvíos.
func newFileServersClient(t *testing.T, files, regular *fakeUploadInvoker) *Client {
	t.Helper()
	prev := connResendPause
	connResendPause = time.Millisecond
	t.Cleanup(func() { connResendPause = prev })
	client := newFloodTestClient(time.Minute, regular)
	client.files.open = func(_ context.Context, dc int) (tg.Invoker, error) {
		if dc != dcTestFile.DCID {
			return nil, fmt.Errorf("DC inesperado: %d", dc)
		}
		return files, nil
	}
	client.files.available = func(dc int) bool { return dc == dcTestFile.DCID }
	return client
}

func fetchDCTestChunk(t *testing.T, client *Client) {
	t.Helper()
	data, err := client.FetchChunk(context.Background(), dcTestFile, 0, 1024)
	if err != nil || len(data) != 1024 {
		t.Fatalf("FetchChunk() = %d bytes, %v; se esperaba el chunk", len(data), err)
	}
}

func assertCalls(t *testing.T, files, regular *fakeUploadInvoker, wantFiles, wantRegular int32) {
	t.Helper()
	if f, r := files.calls.Load(), regular.calls.Load(); f != wantFiles || r != wantRegular {
		t.Fatalf("peticiones (ficheros, normales) = (%d, %d), se esperaban (%d, %d)", f, r, wantFiles, wantRegular)
	}
}

func TestFileServersServeChunks(t *testing.T) {
	files, regular := &fakeUploadInvoker{respond: okChunk}, &fakeUploadInvoker{respond: okChunk}
	client := newFileServersClient(t, files, regular)
	fetchDCTestChunk(t, client)
	assertCalls(t, files, regular, 1, 0)
}

// Sin activar, o sin conocer el centro de datos, se usa la conexión principal.
func TestFileServersInactive(t *testing.T) {
	files, regular := &fakeUploadInvoker{respond: okChunk}, &fakeUploadInvoker{respond: okChunk}
	client := newFileServersClient(t, files, regular)
	if _, err := client.FetchChunk(context.Background(), testFile, 0, 1024); err != nil {
		t.Fatal(err)
	}
	client.files.open = nil
	fetchDCTestChunk(t, client)
	assertCalls(t, files, regular, 0, 2)
}

func TestFileServersResendWhenConnCloses(t *testing.T) {
	files := &fakeUploadInvoker{respond: func(ctx context.Context, call int) ([]byte, error) {
		if call <= 2 {
			return nil, fmt.Errorf("invoke pool: %w", rpc.ErrResultLost)
		}
		return okChunk(ctx, call)
	}}
	regular := &fakeUploadInvoker{respond: okChunk}
	client := newFileServersClient(t, files, regular)
	fetchDCTestChunk(t, client)
	assertCalls(t, files, regular, 3, 0)
}

// Si las conexiones se cierran una y otra vez, el chunk se pide por los
// servidores normales y los siguientes también, hasta que acaba la pausa.
func TestFileServersFallBackWhenConnKeepsClosing(t *testing.T) {
	files := &fakeUploadInvoker{respond: func(context.Context, int) ([]byte, error) { return nil, rpc.ErrEngineClosed }}
	regular := &fakeUploadInvoker{respond: okChunk}
	client := newFileServersClient(t, files, regular)
	fetchDCTestChunk(t, client)
	fetchDCTestChunk(t, client)
	assertCalls(t, files, regular, maxConnResends+1, 2)

	client.files.pausedUntil = time.Now()
	files.respond = okChunk
	fetchDCTestChunk(t, client)
	assertCalls(t, files, regular, maxConnResends+2, 2)
}

// Un FLOOD_WAIT al abrir la conexión no limita las descargas normales.
func TestFileServersFallBackWhenOpenFails(t *testing.T) {
	files, regular := &fakeUploadInvoker{respond: okChunk}, &fakeUploadInvoker{respond: okChunk}
	client := newFileServersClient(t, files, regular)
	client.files.open = func(context.Context, int) (tg.Invoker, error) {
		return nil, tgerr.New(420, "FLOOD_WAIT_3600")
	}
	fetchDCTestChunk(t, client)
	assertCalls(t, files, regular, 0, 1)
	if wait := client.floodGate.Remaining(); wait != 0 {
		t.Fatalf("FLOOD_WAIT de descargas = %s, se esperaba ninguno", wait)
	}
}

// Los errores de Telegram los trata quien llama, sin cambiar de servidor.
func TestFileServersReturnRPCErrors(t *testing.T) {
	files := &fakeUploadInvoker{respond: func(context.Context, int) ([]byte, error) { return nil, tgerr.New(400, "LOCATION_INVALID") }}
	regular := &fakeUploadInvoker{respond: okChunk}
	client := newFileServersClient(t, files, regular)
	_, err := client.fetchChunkAt(context.Background(), dcTestFile, 0, 1024, &helperLocation{id: dcTestFile.ID})
	if !tgerr.Is(err, "LOCATION_INVALID") {
		t.Fatalf("error = %v, se esperaba LOCATION_INVALID", err)
	}
	assertCalls(t, files, regular, 1, 0)
}

// Si no responden a tiempo, el reintento va por los normales.
func TestFileServersTimeoutFallsBack(t *testing.T) {
	shortChunkTimeout(t)
	files, regular := &fakeUploadInvoker{respond: func(ctx context.Context, _ int) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}, &fakeUploadInvoker{respond: okChunk}
	client := newFileServersClient(t, files, regular)
	fetchDCTestChunk(t, client)
	assertCalls(t, files, regular, 1, 1)
}

// Una lectura cancelada no pausa los servidores de ficheros.
func TestFileServersCancelDoesNotPause(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	files, regular := &fakeUploadInvoker{respond: func(context.Context, int) ([]byte, error) {
		cancel()
		return nil, context.Canceled
	}}, &fakeUploadInvoker{respond: okChunk}
	client := newFileServersClient(t, files, regular)
	if _, err := client.uploadGetFile(ctx, dcTestFile.DCID, &tg.UploadGetFileRequest{Location: &tg.InputDocumentFileLocation{}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, se esperaba context.Canceled", err)
	}
	if !client.files.active(dcTestFile.DCID) {
		t.Fatal("cancelar una lectura no debe pausar los servidores de ficheros")
	}
	assertCalls(t, files, regular, 1, 0)
}

func TestFileServersPauseGrows(t *testing.T) {
	var f fileServers
	for i, want := range []time.Duration{1, 2, 4, 8, 16, 32, 60, 60} {
		if got := f.fail(); got != want*time.Minute {
			t.Fatalf("pausa %d = %s, se esperaba %d min", i+1, got, want)
		}
		if got := f.fail(); got != 0 {
			t.Fatalf("un fallo durante la pausa devolvió %s, se esperaba 0", got)
		}
		f.pausedUntil = time.Time{}
	}
	f.succeed(4)
	if got := f.fail(); got != time.Minute {
		t.Fatalf("pausa tras una descarga correcta = %s, se esperaba 1 min", got)
	}
}

// Por los servidores de ficheros se descargan varios chunks a la vez; por los
// normales, en pausa o con un FLOOD_WAIT activo, uno.
func TestDownloadParallelism(t *testing.T) {
	client := newFileServersClient(t, &fakeUploadInvoker{respond: okChunk}, &fakeUploadInvoker{respond: okChunk})
	if got := client.PrefetchParallelism(dcTestFile); got != fileServersParallelism {
		t.Fatalf("con servidores de ficheros: %d, se esperaban %d", got, fileServersParallelism)
	}
	if got := client.PrefetchParallelism(&model.FileItem{ID: 1, DCID: 3}); got != 1 {
		t.Fatalf("en un DC sin servidores de ficheros: %d, se esperaba 1", got)
	}
	client.floodGate.Note(time.Minute)
	if got := client.PrefetchParallelism(dcTestFile); got != 1 {
		t.Fatalf("con FLOOD_WAIT: %d, se esperaba 1", got)
	}
	client = newFileServersClient(t, &fakeUploadInvoker{respond: okChunk}, &fakeUploadInvoker{respond: okChunk})
	client.files.fail()
	if got := client.PrefetchParallelism(dcTestFile); got != 1 {
		t.Fatalf("con los servidores de ficheros en pausa: %d, se esperaba 1", got)
	}
}

// Un bot con servidores de ficheros admite varios chunks a la vez del mismo
// fichero antes de que se reenvíe a otro bot.
func TestHelperServesSeveralChunksBeforeScaling(t *testing.T) {
	client, bots, sends := newMultiBotClient(newFakeHelperAPI(), 2, 0)
	defer stopHelperTimers(client)
	withCopies(t, client, bots[0])
	bots[0].files.open = func(context.Context, int) (tg.Invoker, error) { return nil, errors.New("sin usar") }
	bots[0].files.available = func(int) bool { return true }
	file := *helperTestFile
	file.DCID = 4
	client.markReady(nil)
	if got := client.PrefetchParallelism(&file); got != fileServersParallelism {
		t.Fatalf("PrefetchParallelism() = %d, se esperaban %d", got, fileServersParallelism)
	}
	tag, err := client.helperTag(&file)
	if err != nil {
		t.Fatal(err)
	}
	before := sends()
	for i := 0; i < fileServersParallelism; i++ {
		state, bot, _ := client.pickHelper(&file, tag)
		defer client.releaseHelper(file.ID, state, bot)
		if bot != bots[0] {
			t.Fatalf("chunk %d: lo descarga %s, se esperaba el bot con copia", i, helperName(bot))
		}
	}
	client.helperForwardWG.Wait()
	if n := sends() - before; n != 0 {
		t.Fatalf("reenvíos = %d, se esperaban 0", n)
	}
	// Uno más ya no cabe: se añade el otro bot.
	state, bot, _ := client.pickHelper(&file, tag)
	defer client.releaseHelper(file.ID, state, bot)
	client.helperForwardWG.Wait()
	if n := sends() - before; n != 1 {
		t.Fatalf("reenvíos con el bot al completo = %d, se esperaba 1", n)
	}
}

// El turno admite limit descargas, y si limit baja no se ceden más.
func TestHelperSlotLimit(t *testing.T) {
	var slot helperSlot
	for i := 0; i < 3; i++ {
		if err := slot.acquire(context.Background(), true, 3); err != nil {
			t.Fatal(err)
		}
	}
	got := make(chan error, 1)
	go func() { got <- slot.acquire(context.Background(), true, 3) }()
	waitQueued(t, &slot, 1)
	slot.release(1) // quedan 2 ocupados: con límite 1 no se cede
	slot.release(1)
	select {
	case <-got:
		t.Fatal("se cedió un turno por encima del límite")
	case <-time.After(20 * time.Millisecond):
	}
	slot.release(1)
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	slot.release(1)
	if slot.held != 0 {
		t.Fatalf("turnos ocupados = %d tras liberar todos", slot.held)
	}
}
