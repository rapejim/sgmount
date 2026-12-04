package fuse

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/floodwait"
	"github.com/rapejim/sgmount/internal/model"
)

func TestReadErrnoNeverReportsMissingFile(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want syscall.Errno
	}{
		{"FLOOD_WAIT por encima del tope", &floodwait.Error{Wait: time.Hour, Budget: time.Minute}, syscall.EIO},
		{"FLOOD_WAIT envuelto por el lector", fmt.Errorf("fallo descargando chunk 3: %w", &floodwait.Error{Wait: time.Hour}), syscall.EIO},
		{"precarga que no esperó", &floodwait.Error{Wait: time.Second, Skipped: true}, syscall.EIO},
		{"lectura interrumpida por el kernel", fmt.Errorf("x: %w", context.Canceled), syscall.EINTR},
		{"otro error", errors.New("fallo de red"), syscall.EIO},
	}
	for _, tc := range cases {
		got := readErrno(tc.err)
		if got != tc.want {
			t.Errorf("%s: readErrno() = %v, se esperaba %v", tc.name, got, tc.want)
		}
		if got == syscall.ENOENT {
			t.Errorf("%s: una lectura fallida nunca debe devolver ENOENT", tc.name)
		}
	}
}

// Con Telegram limitando todas las descargas, el listado y los atributos se
// siguen sirviendo desde la caché de metadatos (Plex no ve desaparecer nada) y
// la lectura falla con EIO, no con ENOENT. Requiere poder montar FUSE.
func TestMountServesMetadataWhileTelegramIsFloodWaiting(t *testing.T) {
	store := cache.NewMetadataStore(t.TempDir())
	topic := &model.Topic{ID: 7, Title: "Serie"}
	file := &model.FileItem{ID: 70, MessageID: 700, TopicID: 7, FileName: "capitulo.mkv", FileSize: 4096, Date: time.Unix(1_700_000_000, 0)}
	store.SyncState([]*model.Topic{topic}, map[int][]*model.FileItem{7: {file}})

	var fetches atomic.Int32
	fetcher := func(context.Context, *model.FileItem, int, int) ([]byte, error) {
		fetches.Add(1)
		return nil, &floodwait.Error{Wait: time.Hour, Budget: time.Minute}
	}
	root := NewRootNode(store, cache.NewMemoryChunkCache(1), 1024, 0, fetcher, false)

	mountPoint := t.TempDir()
	server, err := Mount(mountPoint, root, uint32(os.Getuid()), uint32(os.Getgid()))
	if err != nil {
		t.Skipf("no se puede montar FUSE en este entorno: %v", err)
	}
	t.Cleanup(func() { _ = server.Unmount() })
	if err := server.WaitMount(); err != nil {
		t.Fatalf("WaitMount() error = %v", err)
	}

	entries, err := os.ReadDir(mountPoint)
	if err != nil || len(entries) != 1 || entries[0].Name() != topic.Title {
		t.Fatalf("ReadDir(raíz) = (%v, %v), se esperaba el tema %q", entries, err, topic.Title)
	}
	entries, err = os.ReadDir(filepath.Join(mountPoint, topic.Title))
	if err != nil || len(entries) != 1 || entries[0].Name() != file.FileName {
		t.Fatalf("ReadDir(tema) = (%v, %v), se esperaba %q", entries, err, file.FileName)
	}
	path := filepath.Join(mountPoint, topic.Title, file.FileName)
	info, err := os.Stat(path)
	if err != nil || info.Size() != file.FileSize {
		t.Fatalf("Stat() = (%v, %v), se esperaba tamaño %d", info, err, file.FileSize)
	}
	if got := fetches.Load(); got != 0 {
		t.Fatalf("listar y consultar atributos descargó %d chunks: no deben depender de Telegram", got)
	}

	_, err = os.ReadFile(path)
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("ReadFile() error = %v, se esperaba EIO", err)
	}
	if errors.Is(err, syscall.ENOENT) {
		t.Fatal("una lectura fallida por FLOOD_WAIT no debe parecer un fichero inexistente")
	}
	// Tras el fallo de lectura, el fichero sigue existiendo.
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("Stat() tras el fallo de lectura = %v, el fichero debe seguir visible", err)
	}
}
