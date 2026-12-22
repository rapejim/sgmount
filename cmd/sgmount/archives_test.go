package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/model"
)

func TestIndexArchives(t *testing.T) {
	previous := archivePause
	archivePause = time.Millisecond
	t.Cleanup(func() { archivePause = previous })

	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	f, err := w.CreateHeader(&zip.FileHeader{Name: "v.mkv", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, 5000)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()

	var files []*model.FileItem
	for i := range 6 {
		files = append(files, &model.FileItem{ID: int64(i + 1), MessageID: i + 1, TopicID: 1, FileName: fmt.Sprintf("p%d.zip.001", i), FileSize: int64(len(data))})
	}
	store := cache.NewMetadataStore(t.TempDir())
	store.PublishArchiveEntries(func(string) bool { return true })
	store.SyncState([]*model.Topic{{ID: 1, Title: "T"}}, map[int][]*model.FileItem{1: files})

	requests, failing := 0, true
	fetch := func(_ context.Context, file *model.FileItem, part, size int) ([]byte, error) {
		requests++
		if failing && file.ID > 1 {
			return nil, errors.New("sin conexión")
		}
		return data[part*size : min((part+1)*size, len(data))], nil
	}
	analyzed := func() (n int) {
		for _, set := range store.ArchiveSets() {
			if store.HasArchive(set.Key()) {
				n++
			}
		}
		return n
	}

	// Tras archiveMaxFailures fallos seguidos se deja para el siguiente ciclo.
	if err := indexArchives(context.Background(), store, fetch); err != nil {
		t.Fatal(err)
	}
	if analyzed() != 1 || requests != 1+archiveMaxFailures {
		t.Fatalf("con fallos: %d analizados, %d peticiones", analyzed(), requests)
	}
	failing = false
	if err := indexArchives(context.Background(), store, fetch); err != nil {
		t.Fatal(err)
	}
	if analyzed() != len(files) {
		t.Fatalf("analizados = %d", analyzed())
	}
	// Lo ya analizado no se vuelve a pedir.
	requests = 0
	if err := indexArchives(context.Background(), store, fetch); err != nil || requests != 0 {
		t.Fatalf("sin zips nuevos: %d peticiones, err = %v", requests, err)
	}
}
