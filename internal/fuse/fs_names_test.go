package fuse

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/model"
)

func mountForTest(t *testing.T, root *RootNode) string {
	t.Helper()
	mountPoint := t.TempDir()
	server, err := Mount(mountPoint, root, uint32(os.Getuid()), uint32(os.Getgid()))
	if err != nil {
		t.Skipf("no se puede montar FUSE en este entorno: %v", err)
	}
	t.Cleanup(func() { _ = server.Unmount() })
	if err := server.WaitMount(); err != nil {
		t.Fatalf("WaitMount() error = %v", err)
	}
	return mountPoint
}

func noFetch(context.Context, *model.FileItem, int, int) ([]byte, error) {
	return nil, os.ErrInvalid
}

func readDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q) error = %v: un nombre hostil no debe romper el listado", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
		if _, err := os.Stat(filepath.Join(dir, entry.Name())); err != nil {
			t.Fatalf("Stat(%q) error = %v: toda entrada listada debe ser accesible", entry.Name(), err)
		}
	}
	sort.Strings(names)
	return names
}

// SGM-012: con títulos y nombres de fichero hostiles el montaje lista
// correctamente y todas las entradas siguen siendo accesibles.
func TestMountListsHostileNames(t *testing.T) {
	store := cache.NewMetadataStore("")
	date := time.Unix(1_700_000_000, 0)
	file := func(id int64, messageID, topicID int, name string) *model.FileItem {
		return &model.FileItem{ID: id, MessageID: messageID, TopicID: topicID, FileName: name, FileSize: 10, Date: date}
	}
	topics := []*model.Topic{
		{ID: 1, Title: "Serie/Temporada 1"},
		{ID: 2, Title: "Duplicado"},
		{ID: 3, Title: "Duplicado"},
		{ID: 4, Title: ".."},
		{ID: 5, Title: strings.Repeat("t", 300)},
	}
	files := map[int][]*model.FileItem{
		1: {
			file(10, 100, 1, "cap/01.mkv"),
			file(11, 101, 1, "cap.mkv"),
			file(12, 102, 1, "cap.mkv"),
			file(13, 103, 1, "."),
			file(14, 104, 1, "a\x00b\nc.mkv"),
			file(15, 105, 1, strings.Repeat("ñ", 200)+".mkv"),
		},
		2: {file(20, 200, 2, "a.mkv")},
		3: {file(30, 300, 3, "b.mkv")},
		4: {file(40, 400, 4, "c.mkv")},
		5: {file(50, 500, 5, "d.mkv")},
	}
	store.SyncState(topics, files)
	mountPoint := mountForTest(t, NewRootNode(store, cache.NewMemoryChunkCache(1), 1024, 0, noFetch, false))

	rootNames := readDirNames(t, mountPoint)
	want := []string{"Duplicado", "Duplicado (3)", "Serie_Temporada 1", "topic_4", strings.Repeat("t", 255)}
	if strings.Join(rootNames, "|") != strings.Join(want, "|") {
		t.Fatalf("raíz = %q, se esperaba %q", rootNames, want)
	}

	topicNames := readDirNames(t, filepath.Join(mountPoint, "Serie_Temporada 1"))
	if len(topicNames) != 6 {
		t.Fatalf("se esperaban 6 ficheros en el tema, hay %d: %q", len(topicNames), topicNames)
	}
	for _, name := range []string{"cap_01.mkv", "cap.mkv", "cap (102).mkv", "file_13", "a_b_c.mkv"} {
		if _, err := os.Stat(filepath.Join(mountPoint, "Serie_Temporada 1", name)); err != nil {
			t.Fatalf("Stat(%q) error = %v", name, err)
		}
	}
	for _, dir := range []string{"Duplicado", "Duplicado (3)", "topic_4"} {
		if names := readDirNames(t, filepath.Join(mountPoint, dir)); len(names) != 1 {
			t.Fatalf("%q debe tener un fichero, tiene %q", dir, names)
		}
	}
}

// En modo movies un fichero de la raíz con el nombre de una carpeta de tema
// no la tapa, y los duplicados de la raíz siguen siendo accesibles.
func TestMountMovieRootHostileNames(t *testing.T) {
	store := cache.NewMetadataStore("")
	date := time.Unix(1_700_000_000, 0)
	topic := &model.Topic{ID: 9, Title: "Saga.mkv"}
	part := &model.FileItem{ID: 90, MessageID: 900, TopicID: 9, FileName: "Saga pt1.mkv", FileSize: 10, Date: date}
	root := []*model.FileItem{
		{ID: 1, MessageID: 10, FileName: "Saga.mkv", FileSize: 10, Date: date},
		{ID: 2, MessageID: 20, FileName: "x/y.mkv", FileSize: 10, Date: date},
		{ID: 3, MessageID: 30, FileName: "Peli.mkv", FileSize: 10, Date: date},
		{ID: 4, MessageID: 40, FileName: "Peli.mkv", FileSize: 10, Date: date},
	}
	store.SyncMovieFiles([]*model.Topic{topic}, root, map[int][]*model.FileItem{9: {part}})
	mountPoint := mountForTest(t, NewRootNode(store, cache.NewMemoryChunkCache(1), 1024, 0, noFetch, true))

	got := readDirNames(t, mountPoint)
	want := []string{"Peli (40).mkv", "Peli.mkv", "Saga (10).mkv", "Saga.mkv", "x_y.mkv"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("raíz = %q, se esperaba %q", got, want)
	}
	info, err := os.Stat(filepath.Join(mountPoint, "Saga.mkv"))
	if err != nil || !info.IsDir() {
		t.Fatalf("Saga.mkv debe ser la carpeta del tema: (%v, %v)", info, err)
	}
	if names := readDirNames(t, filepath.Join(mountPoint, "Saga.mkv")); len(names) != 1 || names[0] != "Saga pt1.mkv" {
		t.Fatalf("contenido de la carpeta = %q", names)
	}
}
