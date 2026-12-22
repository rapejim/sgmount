package cache

import (
	"path/filepath"
	"testing"

	"github.com/rapejim/sgmount/internal/model"
)

func archiveFixture() ([]*model.Topic, map[int][]*model.FileItem, *model.SplitArchive) {
	files := []*model.FileItem{
		{ID: 1, MessageID: 11, TopicID: 7, FileName: "peli.zip.001", FileSize: 100},
		{ID: 2, MessageID: 12, TopicID: 7, FileName: "peli.zip.002", FileSize: 60},
		{ID: 3, MessageID: 13, TopicID: 7, FileName: "otra.mkv", FileSize: 5},
	}
	archive := &model.SplitArchive{Name: "peli.zip", PartIDs: []int64{1, 2}, Entries: []model.ArchiveEntry{
		{Name: "peli.mkv", Size: 120, Segments: []model.Segment{{Part: 0, Offset: 30, Length: 70}, {Part: 1, Offset: 0, Length: 50}}},
		{Name: "peli.nfo", Size: 5, Segments: []model.Segment{{Part: 1, Offset: 50, Length: 5}}},
	}}
	return []*model.Topic{{ID: 7, Title: "Peli"}}, map[int][]*model.FileItem{7: files}, archive
}

func onlyMKV(name string) bool { return filepath.Ext(name) == ".mkv" }

func visibleNames(s *MetadataStore, topicID int) string {
	names := ""
	for _, entry := range s.TopicFileEntries(topicID) {
		names += entry.Name + " "
	}
	return names
}

func TestArchiveReplacesParts(t *testing.T) {
	const parts, content = "otra.mkv peli.zip.001 peli.zip.002 ", "otra.mkv peli.mkv "
	dir := t.TempDir()
	topics, files, archive := archiveFixture()
	s := NewMetadataStore(dir)
	s.PublishArchiveEntries(onlyMKV)
	s.SyncState(topics, files)
	if got := visibleNames(s, 7); got != parts {
		t.Fatalf("sin analizar: %q", got)
	}
	s.AddArchive(archive)
	if got := visibleNames(s, 7); got != content {
		t.Fatalf("analizado: %q", got)
	}
	file, ok := s.GetFileByNameInTopic(7, "peli.mkv")
	if !ok || file.FileSize != 120 || len(file.Extents) != 2 || file.Extents[1].File.ID != 2 || file.ID >= 0 {
		t.Fatalf("fichero virtual = %+v", file)
	}
	if _, ok := s.GetFileByNameInTopic(7, "peli.zip.001"); ok {
		t.Error("la parte sigue accesible")
	}

	// Se conserva al reiniciar, con el mismo identificador, y al sincronizar.
	if err := s.SaveToDisk(); err != nil {
		t.Fatal(err)
	}
	loaded := NewMetadataStore(dir)
	loaded.PublishArchiveEntries(onlyMKV)
	if err := loaded.LoadFromDisk(); err != nil {
		t.Fatal(err)
	}
	again, ok := loaded.GetFileByNameInTopic(7, "peli.mkv")
	if !ok || again.ID != file.ID {
		t.Fatalf("tras reiniciar = %+v", again)
	}
	loaded.SyncState(topics, files)
	loaded.PruneArchives()
	if got := visibleNames(loaded, 7); got != content {
		t.Fatalf("tras sincronizar: %q", got)
	}

	// Sin la extensión del interior se ven las partes.
	raw := NewMetadataStore(dir)
	if err := raw.LoadFromDisk(); err != nil {
		t.Fatal(err)
	}
	if got := visibleNames(raw, 7); got != parts {
		t.Fatalf("sin publicar el interior: %q", got)
	}
}

func TestArchiveChangedPartsAreAnalyzedAgain(t *testing.T) {
	topics, files, archive := archiveFixture()
	s := NewMetadataStore("")
	s.PublishArchiveEntries(onlyMKV)
	s.SyncState(topics, files)
	s.AddArchive(archive)

	files[7][1] = &model.FileItem{ID: 22, MessageID: 20, TopicID: 7, FileName: "peli.zip.002", FileSize: 60}
	s.SyncState(topics, files)
	if s.HasArchive(s.ArchiveSets()[0].Key()) {
		t.Error("un zip con otra parte no debe usar el análisis anterior")
	}
	s.PruneArchives()
	if s.HasArchive(archive.Key()) {
		t.Error("PruneArchives debe olvidar el zip anterior")
	}
}

func TestArchiveIgnoresInvalidSegments(t *testing.T) {
	for _, segment := range []model.Segment{
		{Part: 2, Offset: 0, Length: 120}, {Part: -1, Offset: 0, Length: 120},
		{Part: 0, Offset: 50, Length: 120}, {Part: 0, Offset: 0, Length: 10}, {Part: 0, Offset: 0, Length: -1},
	} {
		topics, files, archive := archiveFixture()
		archive.Entries[0].Segments = []model.Segment{segment}
		s := NewMetadataStore("")
		s.PublishArchiveEntries(onlyMKV)
		s.SyncState(topics, files)
		s.AddArchive(archive)
		if _, ok := s.GetFileByNameInTopic(7, "peli.zip.001"); !ok {
			t.Errorf("%+v: deben verse las partes", segment)
		}
	}
}

// En modo movies las partes están en la raíz.
func TestArchiveAtRoot(t *testing.T) {
	topics, files, archive := archiveFixture()
	s := NewMetadataStore("")
	s.PublishArchiveEntries(onlyMKV)
	s.SyncMovieFiles(topics, files[7], nil)
	s.AddArchive(archive)
	if _, ok := s.LookupRootFile("peli.mkv"); !ok {
		t.Error("peli.mkv no está en la raíz")
	}
}
