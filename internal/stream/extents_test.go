package stream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/model"
)

const extentChunk = 1024

// newExtentFixture crea dos partes y un lector del rango que empieza en el byte
// 100 de la primera y termina 50 bytes antes del final de la segunda.
func newExtentFixture(prefetch int) (*ExtentReader, []byte, func(id int64, chunk int) bool) {
	first, second := make([]byte, 10*extentChunk), make([]byte, 8*extentChunk+300)
	rng := rand.New(rand.NewSource(1))
	rng.Read(first)
	rng.Read(second)
	content := map[int64][]byte{1: first, 2: second}

	type key struct {
		id    int64
		chunk int
	}
	var mu sync.Mutex
	fetched := make(map[key]bool)
	fetch := func(_ context.Context, file *model.FileItem, part, size int) ([]byte, error) {
		mu.Lock()
		fetched[key{file.ID, part}] = true
		mu.Unlock()
		data := content[file.ID]
		return bytes.Clone(data[part*size : min((part+1)*size, len(data))]), nil
	}
	c := cache.NewMemoryChunkCache(1)
	reader := NewExtentReader(extentChunk, prefetch)
	reader.Add(NewFileReader(&model.FileItem{ID: 1, FileSize: int64(len(first))}, extentChunk, prefetch, c, fetch), 100, int64(len(first)-100))
	reader.Add(NewFileReader(&model.FileItem{ID: 2, FileSize: int64(len(second))}, extentChunk, prefetch, c, fetch), 0, int64(len(second)-50))
	want := append(bytes.Clone(first[100:]), second[:len(second)-50]...)
	return reader, want, func(id int64, chunk int) bool {
		mu.Lock()
		defer mu.Unlock()
		return fetched[key{id, chunk}]
	}
}

func TestExtentReaderReadsAcrossParts(t *testing.T) {
	reader, want, _ := newExtentFixture(0)
	size := int64(len(want))
	boundary := int64(10*extentChunk - 100)
	rng := rand.New(rand.NewSource(2))
	offsets := []int64{0, boundary - 1, boundary, boundary - 700, size - 1, size - 10}
	for range 200 {
		offsets = append(offsets, rng.Int63n(size))
	}
	for _, off := range offsets {
		for _, n := range []int{1, 100, 5000} {
			buf := make([]byte, n)
			got, err := reader.ReadAtAccess(context.Background(), buf, off, &Access{})
			expected := want[off:min(off+int64(n), size)]
			if !bytes.Equal(buf[:got], expected) {
				t.Fatalf("ReadAt(%d, %d): contenido distinto", off, n)
			}
			if short := len(expected) < n; short != errors.Is(err, io.EOF) || (err != nil && !short) {
				t.Fatalf("ReadAt(%d, %d) error = %v", off, n, err)
			}
		}
	}
	if _, err := reader.ReadAtAccess(context.Background(), make([]byte, 1), size, nil); !errors.Is(err, io.EOF) {
		t.Fatalf("lectura al final: %v", err)
	}
}

// La precarga llega a la segunda parte mientras se lee el final de la primera.
func TestExtentReaderPrefetchesNextPart(t *testing.T) {
	reader, _, fetched := newExtentFixture(4)
	acc := &Access{}
	for off := int64(0); off < 8*extentChunk; off += 512 {
		if _, err := reader.ReadAtAccess(context.Background(), make([]byte, 512), off, acc); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for !fetched(2, 0) {
		if time.Now().After(deadline) {
			t.Fatal("la segunda parte no se ha precargado")
		}
		time.Sleep(time.Millisecond)
	}
	if fetched(2, 6) {
		t.Error("la precarga supera su ventana")
	}
}
