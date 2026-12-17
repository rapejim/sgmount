package telegram

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

// SGM-017: un chunk corto se reintenta una vez y, si persiste, es un error.
func TestFetchChunkRejectsShortChunk(t *testing.T) {
	full := bytes.Repeat([]byte("x"), 1024)
	cases := []struct {
		name    string
		replies [][]byte
		wantErr bool
		calls   int32
	}{
		{"corto y luego completo", [][]byte{full[:100], full}, false, 2},
		{"corto dos veces", [][]byte{full[:100], full[:100]}, true, 2},
		{"más largo de lo pedido", [][]byte{append(full, 'y'), append(full, 'y')}, true, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			invoker := &fakeUploadInvoker{respond: func(_ context.Context, call int) ([]byte, error) {
				return tc.replies[call-1], nil
			}}
			client := newFloodTestClient(time.Second, invoker)
			data, err := client.FetchChunk(context.Background(), testFile, 1, 1024)
			if tc.wantErr {
				if !errors.Is(err, ErrShortChunk) {
					t.Fatalf("error = %v, quiero ErrShortChunk", err)
				}
			} else if err != nil || !bytes.Equal(data, full) {
				t.Fatalf("FetchChunk = %d bytes, %v", len(data), err)
			}
			if got := invoker.calls.Load(); got != tc.calls {
				t.Fatalf("llamadas = %d, quiero %d", got, tc.calls)
			}
		})
	}
}

// El último chunk mide lo que queda del fichero.
func TestFetchChunkAcceptsShortLastChunk(t *testing.T) {
	file := *testFile
	file.FileSize = 1024 + 300
	invoker := &fakeUploadInvoker{respond: func(_ context.Context, call int) ([]byte, error) {
		return bytes.Repeat([]byte("z"), 300), nil
	}}
	client := newFloodTestClient(time.Second, invoker)
	data, err := client.FetchChunk(context.Background(), &file, 1, 1024)
	if err != nil || len(data) != 300 {
		t.Fatalf("FetchChunk = %d bytes, %v", len(data), err)
	}
}
