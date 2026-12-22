package fuse

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/model"
	"github.com/rapejim/sgmount/internal/splitzip"
)

// Montaje real: un vídeo dentro de un zip partido se lista y se lee como un
// fichero normal, también con saltos y a caballo entre dos partes.
func TestMountReadsFileInsideSplitZip(t *testing.T) {
	const chunkSize = 4096
	video := make([]byte, 300_000)
	rand.New(rand.NewSource(1)).Read(video)
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	f, err := w.CreateHeader(&zip.FileHeader{Name: "Peli (2017).mkv", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(video); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	const partSize = 40 * chunkSize
	content := make(map[int64][]byte)
	var files []*model.FileItem
	for i, data := 0, archive.Bytes(); len(data) > 0; i++ {
		n := min(partSize, len(data))
		id := int64(10 + i)
		content[id] = data[:n]
		files = append(files, &model.FileItem{ID: id, MessageID: 100 + i, TopicID: 1, FileName: fmt.Sprintf("Peli (2017).zip.%03d", i+1), FileSize: int64(n), Date: time.Unix(1_700_000_000, 0)})
		data = data[n:]
	}
	fetch := func(_ context.Context, file *model.FileItem, part, size int) ([]byte, error) {
		data := content[file.ID]
		if part*size >= len(data) {
			return nil, io.EOF
		}
		return bytes.Clone(data[part*size : min((part+1)*size, len(data))]), nil
	}

	store := cache.NewMetadataStore("")
	store.PublishArchiveEntries(func(name string) bool { return filepath.Ext(name) == ".mkv" })
	store.SyncState([]*model.Topic{{ID: 1, Title: "Peli"}}, map[int][]*model.FileItem{1: files})
	analyzed, err := splitzip.Analyze(context.Background(), store.ArchiveSets()[0], fetch)
	if err != nil {
		t.Fatal(err)
	}
	store.AddArchive(analyzed)
	mountPoint := mountForTest(t, NewRootNode(store, cache.NewMemoryChunkCache(1), chunkSize, 4, fetch, false))

	dir := filepath.Join(mountPoint, "Peli")
	if names := readDirNames(t, dir); len(names) != 1 || names[0] != "Peli (2017).mkv" {
		t.Fatalf("listado = %v", names)
	}
	path := filepath.Join(dir, "Peli (2017).mkv")
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, video) {
		t.Fatalf("contenido distinto: %d bytes, se esperaban %d", len(got), len(video))
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, off := range []int64{partSize - 500, 10, int64(len(video)) - 1000} {
		buf := make([]byte, 1000)
		if _, err := file.ReadAt(buf, off); err != nil {
			t.Fatalf("ReadAt(%d) error = %v", off, err)
		}
		if !bytes.Equal(buf, video[off:off+1000]) {
			t.Fatalf("ReadAt(%d): contenido distinto", off)
		}
	}
}
