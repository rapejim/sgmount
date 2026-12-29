package telegram

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/rapejim/sgmount/internal/config"
	"github.com/rapejim/sgmount/internal/floodwait"
	"github.com/rapejim/sgmount/internal/model"
)

// floodErr imita el error RPC que devuelve gotd ante un FLOOD_WAIT.
func floodErr(seconds string) error {
	return errors.New("rpc error code 420: FLOOD_WAIT (" + seconds + ")")
}

// fakeUploadInvoker simula upload.getFile. respond decide la respuesta de cada
// llamada (numeradas desde 1); devolver datos != nil produce un upload.file.
type fakeUploadInvoker struct {
	calls   atomic.Int32
	respond func(ctx context.Context, call int) ([]byte, error)
}

func (f *fakeUploadInvoker) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	if _, ok := input.(*tg.UploadGetFileRequest); !ok {
		return errors.New("petición inesperada en el test")
	}
	data, err := f.respond(ctx, int(f.calls.Add(1)))
	if err != nil {
		return err
	}
	var buf bin.Buffer
	if err := (&tg.UploadFile{Type: &tg.StorageFileUnknown{}, Bytes: data}).Encode(&buf); err != nil {
		return err
	}
	return output.Decode(&buf)
}

// newFloodTestClient devuelve un cliente listo cuyo upload.getFile responde invoker.
func newFloodTestClient(readMax time.Duration, invoker *fakeUploadInvoker) *Client {
	client := NewClient(&config.Config{ReadFloodWaitMax: readMax})
	client.rawAPI = tg.NewClient(invoker)
	client.markReady(nil)
	return client
}

var testFile = &model.FileItem{ID: 42, FileName: "pelicula.mkv", FileSize: 4096}

func TestFetchChunkFailsFastWhenFloodWaitExceedsReadLimit(t *testing.T) {
	invoker := &fakeUploadInvoker{respond: func(context.Context, int) ([]byte, error) { return nil, floodErr("3600") }}
	client := newFloodTestClient(60*time.Second, invoker)

	started := time.Now()
	_, err := client.FetchChunk(context.Background(), testFile, 0, 1024)
	if !errors.Is(err, floodwait.ErrExceeded) {
		t.Fatalf("FetchChunk() error = %v, se esperaba floodwait.ErrExceeded", err)
	}
	if floodwait.IsSkipped(err) {
		t.Fatal("una lectura que puede esperar no debe recibir una espera omitida")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("FetchChunk() tardó %s: debía fallar sin esperar un FLOOD_WAIT mayor que el tope", elapsed)
	}
	if calls := invoker.calls.Load(); calls != 1 {
		t.Fatalf("upload.getFile se llamó %d veces, se esperaba 1", calls)
	}
}

func TestFetchChunkWaitsFloodWaitWithinReadLimit(t *testing.T) {
	want := bytes.Repeat([]byte("d"), 1024) // un chunk completo de testFile
	invoker := &fakeUploadInvoker{respond: func(_ context.Context, call int) ([]byte, error) {
		if call == 1 {
			return nil, floodErr("1")
		}
		return want, nil
	}}
	client := newFloodTestClient(5*time.Second, invoker)

	started := time.Now()
	data, err := client.FetchChunk(context.Background(), testFile, 0, 1024)
	if err != nil || string(data) != string(want) {
		t.Fatalf("FetchChunk() = (%q, %v), se esperaba (%q, nil)", data, err, want)
	}
	if elapsed := time.Since(started); elapsed < 900*time.Millisecond {
		t.Fatalf("FetchChunk() volvió en %s: debía esperar el FLOOD_WAIT de 1 s", elapsed)
	}
	if calls := invoker.calls.Load(); calls != 2 {
		t.Fatalf("upload.getFile se llamó %d veces, se esperaban 2", calls)
	}
}

func TestFetchChunkReadLimitCountsFromReadStart(t *testing.T) {
	invoker := &fakeUploadInvoker{respond: func(context.Context, int) ([]byte, error) { return nil, floodErr("30") }}
	client := newFloodTestClient(60*time.Second, invoker)

	// La lectura empezó hace 45 s (p. ej. un bloque anterior ya esperó): solo
	// quedan 15 s de tope, así que un FLOOD_WAIT de 30 s no cabe.
	ctx := floodwait.WithStart(context.Background(), time.Now().Add(-45*time.Second))
	started := time.Now()
	_, err := client.FetchChunk(ctx, testFile, 0, 1024)
	if !errors.Is(err, floodwait.ErrExceeded) {
		t.Fatalf("FetchChunk() error = %v, se esperaba floodwait.ErrExceeded", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("FetchChunk() tardó %s: el tope debe contarse desde el inicio de la lectura", elapsed)
	}
}

func TestFetchChunkWithActiveFloodWaitDoesNotCallTelegram(t *testing.T) {
	invoker := &fakeUploadInvoker{respond: func(context.Context, int) ([]byte, error) { return []byte("x"), nil }}
	client := newFloodTestClient(60*time.Second, invoker)
	client.floodGate.Note(time.Hour)

	_, err := client.FetchChunk(context.Background(), testFile, 0, 1024)
	if !errors.Is(err, floodwait.ErrExceeded) {
		t.Fatalf("FetchChunk() error = %v, se esperaba floodwait.ErrExceeded", err)
	}
	if calls := invoker.calls.Load(); calls != 0 {
		t.Fatalf("upload.getFile se llamó %d veces con un FLOOD_WAIT activo, se esperaba 0", calls)
	}
}

func TestPrefetchFetchChunkNeverWaitsFloodWait(t *testing.T) {
	invoker := &fakeUploadInvoker{respond: func(context.Context, int) ([]byte, error) { return nil, floodErr("5") }}
	client := newFloodTestClient(60*time.Second, invoker)

	started := time.Now()
	_, err := client.FetchChunk(floodwait.WithoutWait(context.Background()), testFile, 0, 1024)
	if !floodwait.IsSkipped(err) {
		t.Fatalf("FetchChunk() error = %v, se esperaba una espera omitida", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("la precarga tardó %s: no debe esperar FLOOD_WAIT", elapsed)
	}
}

func TestHelperBotNeverWaitsFloodWait(t *testing.T) {
	invoker := &fakeUploadInvoker{respond: func(context.Context, int) ([]byte, error) { return nil, floodErr("5") }}
	bot := newFloodTestClient(60*time.Second, invoker)
	bot.isHelper = true

	started := time.Now()
	_, err := bot.fetchChunkAt(context.Background(), testFile, 0, 1024, &helperLocation{id: testFile.ID})
	if !errors.Is(err, floodwait.ErrExceeded) {
		t.Fatalf("fetchChunkAt() error = %v, se esperaba floodwait.ErrExceeded", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("el bot ayudante tardó %s: debe ceder el chunk sin esperar", elapsed)
	}
}

// Una precarga que lidera la descarga de un chunk y recibe FLOOD_WAIT no lo
// espera; la lectura en primer plano que la seguía no debe heredar ese fallo,
// sino reintentar como líder y esperar dentro de su propio tope.
func TestForegroundFollowerRetriesAfterPrefetchSkipsFloodWait(t *testing.T) {
	want := bytes.Repeat([]byte("d"), 1024) // un chunk completo de testFile
	entered := make(chan struct{})
	release := make(chan struct{})
	invoker := &fakeUploadInvoker{respond: func(_ context.Context, call int) ([]byte, error) {
		if call == 1 {
			close(entered)
			<-release
			return nil, floodErr("1")
		}
		return want, nil
	}}
	client := newFloodTestClient(5*time.Second, invoker)

	var wg sync.WaitGroup
	var prefetchErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, prefetchErr = client.FetchChunk(floodwait.WithoutWait(context.Background()), testFile, 0, 1024)
	}()
	<-entered

	var data []byte
	var readErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		data, readErr = client.FetchChunk(context.Background(), testFile, 0, 1024)
	}()
	// Dar tiempo a que la lectura se una a la descarga compartida.
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	if !floodwait.IsSkipped(prefetchErr) {
		t.Fatalf("precarga: error = %v, se esperaba una espera omitida", prefetchErr)
	}
	if readErr != nil || string(data) != string(want) {
		t.Fatalf("lectura: (%q, %v), se esperaba (%q, nil): no debe heredar el fallo de la precarga", data, readErr, want)
	}
}

func TestRetryFloodWaitGivesUpWhenWaitExceedsBudget(t *testing.T) {
	calls := 0
	started := time.Now()
	_, err := retryFloodWait(context.Background(), time.Minute, 0, "test", func() (int, error) {
		calls++
		return 0, floodErr("3600")
	})
	if !errors.Is(err, floodwait.ErrExceeded) {
		t.Fatalf("retryFloodWait() error = %v, se esperaba floodwait.ErrExceeded", err)
	}
	if calls != 1 {
		t.Fatalf("operation se llamó %d veces, se esperaba 1", calls)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("retryFloodWait() tardó %s: no debe dormir para fallar después", elapsed)
	}
}

func TestRetryFloodWaitLimitsAttempts(t *testing.T) {
	calls := 0
	_, err := retryFloodWait(context.Background(), time.Hour, 0, "test", func() (int, error) {
		calls++
		return 0, floodErr("0")
	})
	if !errors.Is(err, floodwait.ErrExceeded) {
		t.Fatalf("retryFloodWait() error = %v, se esperaba floodwait.ErrExceeded", err)
	}
	if calls != syncFloodWaitMaxAttempts {
		t.Fatalf("operation se llamó %d veces, se esperaban %d", calls, syncFloodWaitMaxAttempts)
	}
}

func TestRetryFloodWaitRetriesWithinBudget(t *testing.T) {
	calls := 0
	got, err := retryFloodWait(context.Background(), time.Minute, 0, "test", func() (int, error) {
		calls++
		if calls < 3 {
			return 0, floodErr("0")
		}
		return 7, nil
	})
	if err != nil || got != 7 || calls != 3 {
		t.Fatalf("retryFloodWait() = (%d, %v) tras %d llamadas, se esperaba (7, nil) tras 3", got, err, calls)
	}
}

func TestRetryFloodWaitRepeatsAfterServerError(t *testing.T) {
	shortServerErrorBackoff(t)
	for _, tc := range []struct {
		failures, calls int
		ok              bool
	}{{2, 3, true}, {len(serverErrorBackoff), len(serverErrorBackoff) + 1, true}, {100, len(serverErrorBackoff) + 1, false}} {
		calls := 0
		_, err := retryFloodWait(context.Background(), time.Minute, 0, "test", func() (int, error) {
			calls++
			if calls <= tc.failures {
				return 0, fmt.Errorf("rpcDoRequest: %w", tgerr.New(500, "RPC_CALL_FAIL"))
			}
			return 7, nil
		})
		if (err == nil) != tc.ok || calls != tc.calls {
			t.Fatalf("con %d fallos: error %v tras %d llamadas, se esperaban %d", tc.failures, err, calls, tc.calls)
		}
	}
}

// shortServerErrorBackoff evita las esperas reales durante un test.
func shortServerErrorBackoff(t *testing.T) {
	previous := serverErrorBackoff
	serverErrorBackoff = make([]time.Duration, len(previous))
	t.Cleanup(func() { serverErrorBackoff = previous })
}

func TestRetryFloodWaitPassesThroughOtherErrors(t *testing.T) {
	want := errors.New("CHANNEL_PRIVATE")
	_, err := retryFloodWait(context.Background(), time.Minute, 0, "test", func() (int, error) { return 0, want })
	if !errors.Is(err, want) || errors.Is(err, floodwait.ErrExceeded) {
		t.Fatalf("retryFloodWait() error = %v, se esperaba el error original", err)
	}
}
