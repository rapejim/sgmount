package cache

import (
	"strings"
	"testing"

	"github.com/rapejim/sgmount/internal/model"
)

func hostileFile(id int64, messageID, topicID int, name string) *model.FileItem {
	return &model.FileItem{ID: id, MessageID: messageID, TopicID: topicID, FileName: name, FileSize: 1}
}

func assertValidUniqueNames(t *testing.T, names []string) {
	t.Helper()
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if name == "" || name == "." || name == ".." || len(name) > 255 || strings.ContainsAny(name, "/\x00") {
			t.Fatalf("nombre de entrada inválido: %q", name)
		}
		if seen[name] {
			t.Fatalf("nombre repetido en el directorio: %q (todos: %q)", name, names)
		}
		seen[name] = true
	}
}

// SGM-012: con títulos y nombres hostiles, cada tema y cada fichero tienen un
// nombre válido y único, y Lookup encuentra exactamente lo que lista Readdir.
func TestMetadataStoreSanitizesAndDeduplicatesNames(t *testing.T) {
	store := NewMetadataStore("")
	topics := []*model.Topic{
		{ID: 10, Title: "Serie/Temporada 1"},
		{ID: 11, Title: "Duplicado"},
		{ID: 12, Title: "Duplicado"},
		{ID: 13, Title: ".."},
		{ID: 14, Title: strings.Repeat("x", 400)},
		{ID: 15, Title: "con\x00nul\ny salto"},
	}
	files := map[int][]*model.FileItem{
		10: {
			hostileFile(100, 1000, 10, "cap/01.mkv"),
			hostileFile(101, 1001, 10, "cap.mkv"),
			hostileFile(102, 1002, 10, "cap.mkv"),
			hostileFile(103, 1003, 10, "."),
			hostileFile(104, 1004, 10, strings.Repeat("ñ", 200)+".mkv"),
		},
		11: {hostileFile(110, 1100, 11, "a.mkv")},
		12: {hostileFile(120, 1200, 12, "b.mkv")},
		13: {hostileFile(130, 1300, 13, "c.mkv")},
		14: {hostileFile(140, 1400, 14, "d.mkv")},
		15: {hostileFile(150, 1500, 15, "e.mkv")},
	}
	store.SyncState(topics, files)

	entries := store.TopicEntries()
	if len(entries) != len(topics) {
		t.Fatalf("se esperaban %d temas visibles, hay %d", len(topics), len(entries))
	}
	names := make([]string, 0, len(entries))
	byID := make(map[int]string, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name)
		byID[entry.Topic.ID] = entry.Name
		got, ok := store.GetTopicByName(entry.Name)
		if !ok || got.ID != entry.Topic.ID {
			t.Fatalf("GetTopicByName(%q) = (%v, %v), se esperaba el tema %d", entry.Name, got, ok, entry.Topic.ID)
		}
	}
	assertValidUniqueNames(t, names)

	expected := map[int]string{
		10: "Serie_Temporada 1",
		11: "Duplicado",       // el tema más antiguo conserva el nombre
		12: "Duplicado (12)",  // el resto lleva su ID
		13: "topic_13",        // ".." no es un nombre válido
		15: "con_nul_y salto", // NUL y controles sustituidos
	}
	for id, want := range expected {
		if byID[id] != want {
			t.Fatalf("tema %d visible como %q, se esperaba %q", id, byID[id], want)
		}
	}
	if len(byID[14]) != 255 {
		t.Fatalf("el título largo debe recortarse a 255 bytes, tiene %d", len(byID[14]))
	}
	// El título original se conserva para exclusiones y registros.
	if topic, _ := store.GetTopicByName("Serie_Temporada 1"); topic.Title != "Serie/Temporada 1" {
		t.Fatalf("el título original no debe modificarse: %q", topic.Title)
	}

	fileEntries := store.TopicFileEntries(10)
	fileNames := make([]string, 0, len(fileEntries))
	for _, entry := range fileEntries {
		fileNames = append(fileNames, entry.Name)
		got, ok := store.GetFileByNameInTopic(10, entry.Name)
		if !ok || got.ID != entry.File.ID {
			t.Fatalf("GetFileByNameInTopic(%q) = (%v, %v), se esperaba %d", entry.Name, got, ok, entry.File.ID)
		}
	}
	if len(fileEntries) != 5 {
		t.Fatalf("se esperaban 5 ficheros visibles, hay %d: %q", len(fileEntries), fileNames)
	}
	assertValidUniqueNames(t, fileNames)
	for name, wantID := range map[string]int64{"cap_01.mkv": 100, "cap.mkv": 101, "cap (1002).mkv": 102, "file_103": 103} {
		if got, ok := store.GetFileByNameInTopic(10, name); !ok || got.ID != wantID {
			t.Fatalf("GetFileByNameInTopic(%q) = (%v, %v), se esperaba %d", name, got, ok, wantID)
		}
	}
	// Los nombres originales ya no son accesibles si no eran válidos.
	if _, ok := store.GetFileByNameInTopic(10, "cap/01.mkv"); ok {
		t.Fatal("un nombre con '/' no debe resolverse")
	}
}

// Los nombres visibles son estables: no dependen del orden en que llegan los
// datos, sobreviven a guardar y cargar la caché, y un duplicado nuevo no
// renombra el fichero que ya existía.
func TestMetadataStoreVisibleNamesAreStable(t *testing.T) {
	dir := t.TempDir()
	topic := &model.Topic{ID: 1, Title: "Tema"}
	older := hostileFile(1, 100, 1, "peli.mkv")
	newer := hostileFile(2, 200, 1, "peli.mkv")

	store := NewMetadataStore(dir)
	store.SyncState([]*model.Topic{topic}, map[int][]*model.FileItem{1: {older}})
	if got, ok := store.GetFileByNameInTopic(1, "peli.mkv"); !ok || got.ID != 1 {
		t.Fatalf("antes del duplicado: %v, %v", got, ok)
	}

	// Llega un duplicado más reciente, primero en la lista: el antiguo conserva el nombre.
	store.MergeState([]*model.Topic{topic}, map[int][]*model.FileItem{1: {newer}})
	if got, ok := store.GetFileByNameInTopic(1, "peli.mkv"); !ok || got.ID != 1 {
		t.Fatalf("el fichero antiguo debe conservar su nombre, se obtuvo %v, %v", got, ok)
	}
	if got, ok := store.GetFileByNameInTopic(1, "peli (200).mkv"); !ok || got.ID != 2 {
		t.Fatalf("el duplicado nuevo debe llevar su ID de mensaje, se obtuvo %v, %v", got, ok)
	}

	if err := store.SaveToDisk(); err != nil {
		t.Fatalf("SaveToDisk() error = %v", err)
	}
	reloaded := NewMetadataStore(dir)
	if err := reloaded.LoadFromDisk(); err != nil {
		t.Fatalf("LoadFromDisk() error = %v", err)
	}
	before, after := store.TopicFileEntries(1), reloaded.TopicFileEntries(1)
	if len(before) != len(after) {
		t.Fatalf("entradas tras recargar: %d, antes %d", len(after), len(before))
	}
	for i := range before {
		if before[i].Name != after[i].Name || before[i].File.ID != after[i].File.ID {
			t.Fatalf("nombre inestable tras recargar: %q/%d frente a %q/%d", before[i].Name, before[i].File.ID, after[i].Name, after[i].File.ID)
		}
	}

	// Mismo contenido en otro orden: mismos nombres.
	other := NewMetadataStore("")
	other.SyncState([]*model.Topic{topic}, map[int][]*model.FileItem{1: {newer, older}})
	for i, entry := range other.TopicFileEntries(1) {
		if entry.Name != before[i].Name || entry.File.ID != before[i].File.ID {
			t.Fatalf("los nombres dependen del orden de entrada: %q/%d frente a %q/%d", entry.Name, entry.File.ID, before[i].Name, before[i].File.ID)
		}
	}
}

// En modo movies los ficheros de la raíz comparten directorio con las carpetas
// de tema: un fichero no puede tapar una carpeta ni al revés.
func TestMetadataStoreRootFilesNeverShadowTopics(t *testing.T) {
	store := NewMetadataStore("")
	topic := &model.Topic{ID: 5, Title: "Saga.mkv"}
	part := hostileFile(50, 500, 5, "Saga pt1.mkv")
	clash := hostileFile(60, 600, 0, "Saga.mkv")
	dup1 := hostileFile(61, 601, 0, "Peli.mkv")
	dup2 := hostileFile(62, 602, 0, "Peli.mkv")
	store.SyncMovieFiles([]*model.Topic{topic}, []*model.FileItem{clash, dup1, dup2}, map[int][]*model.FileItem{5: {part}})

	if got, ok := store.GetTopicByName("Saga.mkv"); !ok || got.ID != 5 {
		t.Fatalf("la carpeta del tema debe conservar su nombre: %v, %v", got, ok)
	}
	if got, ok := store.LookupRootFile("Saga (600).mkv"); !ok || got.ID != 60 {
		t.Fatalf("el fichero que choca con la carpeta debe llevar sufijo: %v, %v", got, ok)
	}
	if _, ok := store.LookupRootFile("Saga.mkv"); ok {
		t.Fatal("un fichero de la raíz no debe ocupar el nombre de una carpeta")
	}
	names := []string{"Saga.mkv"}
	for _, entry := range store.RootFileEntries() {
		names = append(names, entry.Name)
	}
	assertValidUniqueNames(t, names)
	if got, ok := store.LookupRootFile("Peli.mkv"); !ok || got.ID != 61 {
		t.Fatalf("el duplicado más antiguo conserva el nombre: %v, %v", got, ok)
	}
	if got, ok := store.LookupRootFile("Peli (602).mkv"); !ok || got.ID != 62 {
		t.Fatalf("el duplicado más reciente lleva su ID de mensaje: %v, %v", got, ok)
	}
}
