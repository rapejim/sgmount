package cache

import (
	"container/list"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/rapejim/sgmount/internal/fsname"
	"github.com/rapejim/sgmount/internal/model"
)

// ChunkKey identifica un bloque concreto de un archivo de Telegram.
type ChunkKey struct {
	FileID    int64
	PartIndex int
}

type lruEntry struct {
	key  ChunkKey
	data []byte
	size int
}

// MemoryChunkCache implementa una caché LRU en memoria con límite configurable en megabytes.
type MemoryChunkCache struct {
	mu        sync.Mutex
	maxBytes  int64
	currBytes int64
	items     map[ChunkKey]*list.Element
	evictList *list.List
}

// NewMemoryChunkCache crea un nuevo buffer LRU con el límite dado en MB.
func NewMemoryChunkCache(maxSizeMB int) *MemoryChunkCache {
	if maxSizeMB <= 0 {
		maxSizeMB = 256
	}
	return &MemoryChunkCache{
		maxBytes:  int64(maxSizeMB) * 1024 * 1024,
		items:     make(map[ChunkKey]*list.Element),
		evictList: list.New(),
	}
}

// Get recupera un chunk si está en memoria.
func (c *MemoryChunkCache) Get(fileID int64, partIndex int) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	key := ChunkKey{FileID: fileID, PartIndex: partIndex}
	if elem, ok := c.items[key]; ok {
		c.evictList.MoveToFront(elem)
		entry := elem.Value.(*lruEntry)
		return entry.data, true
	}
	return nil, false
}

// Put inserta o actualiza un chunk en la caché LRU, expulsando entradas antiguas si supera el límite.
func (c *MemoryChunkCache) Put(fileID int64, partIndex int, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()

	key := ChunkKey{FileID: fileID, PartIndex: partIndex}
	dataLen := int64(len(data))

	if elem, ok := c.items[key]; ok {
		c.evictList.MoveToFront(elem)
		entry := elem.Value.(*lruEntry)
		c.currBytes += dataLen - int64(entry.size)
		entry.data = data
		entry.size = len(data)
		return
	}

	for c.currBytes+dataLen > c.maxBytes && c.evictList.Len() > 0 {
		oldest := c.evictList.Back()
		if oldest != nil {
			oldEntry := oldest.Value.(*lruEntry)
			delete(c.items, oldEntry.key)
			c.currBytes -= int64(oldEntry.size)
			c.evictList.Remove(oldest)
		}
	}

	entry := &lruEntry{key: key, data: data, size: len(data)}
	elem := c.evictList.PushFront(entry)
	c.items[key] = elem
	c.currBytes += dataLen
}

// TopicEntry es un tema tal como se publica en el montaje: Name es su nombre
// de carpeta saneado y único; Topic.Title conserva el título original.
type TopicEntry struct {
	Name  string
	Topic *model.Topic
}

// FileEntry es un fichero tal como se publica en el montaje: Name es su nombre
// saneado y único en su directorio; File.FileName conserva el
// nombre original de Telegram.
type FileEntry struct {
	Name string
	File *model.FileItem
}

// MetadataStore gestiona en memoria y disco el árbol de temas y archivos para FUSE.
//
// Los títulos de tema y nombres de fichero los elige quien sube el contenido.
// El almacén guarda los originales (también en metadata.json) y mantiene aparte
// un índice de nombres visibles, saneados y desduplicados con el paquete
// fsname, que se reconstruye tras cada cambio (rebuildNamesLocked). Readdir y
// Lookup usan solo ese índice, así que siempre ven el mismo nombre.
type MetadataStore struct {
	mu           sync.RWMutex
	cacheDir     string
	topicsByID   map[int]*model.Topic
	filesByTopic map[int][]*model.FileItem
	filesByID    map[int64]*model.FileItem

	// Índice de nombres visibles, derivado de lo anterior.
	topicsByName map[string]*model.Topic
	topicEntries []TopicEntry
	filesByName  map[int]map[string]*model.FileItem
	fileEntries  map[int][]FileEntry
	// Ficheros que se ven en el montaje, por ID (también los del interior de
	// un zip partido).
	publishedByID map[int64]*model.FileItem

	// Índice de la raíz cuando no hay índice plano (tema 0): caché de otro
	// modo de contenido publicada como movies. Se calcula la primera vez que
	// se pide y se invalida en cada rebuildNamesLocked.
	rootFallbackEntries []FileEntry
	rootFallbackByName  map[string]*model.FileItem

	// Zips partidos ya analizados, por la clave de sus partes. entryIncluded
	// decide qué ficheros de su interior se publican; con nil se publican
	// siempre las partes.
	archives      map[string]*model.SplitArchive
	entryIncluded func(fileName string) bool

	// Sincronización por cambios. unpublished son los ficheros que no se ven en
	// el montaje (copias de otro o de temas sin publicar): si se borra la copia
	// visible, una de estas ocupa su lugar.
	syncPoint   SyncPoint
	unpublished []*model.FileItem
}

// SyncPoint es el punto del historial del grupo al que corresponde el índice.
// Se guarda dentro de metadata.json porque solo vale para esa lista de ficheros.
type SyncPoint struct {
	// Point es el punto de Telegram; 0 si hace falta una búsqueda completa.
	Point int `json:"point"`
	// Config identifica la configuración con la que se hizo el índice.
	Config string `json:"config"`
	// FullSyncAt es cuándo terminó la última búsqueda completa (Unix).
	FullSyncAt int64 `json:"full_sync_at"`
}

// SyncPoint devuelve el punto de sincronización del índice.
func (s *MetadataStore) SyncPoint() SyncPoint {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.syncPoint
}

// SetSyncPoint guarda el punto que corresponde al índice actual.
func (s *MetadataStore) SetSyncPoint(point SyncPoint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncPoint = point
}

// SetUnpublished guarda los ficheros conocidos que no se ven en el montaje.
func (s *MetadataStore) SetUnpublished(files []*model.FileItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unpublished = files
}

// Library devuelve los temas publicados y todos los ficheros conocidos, también
// los que no se ven en el montaje.
func (s *MetadataStore) Library() ([]*model.Topic, []*model.FileItem) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	topics := make([]*model.Topic, 0, len(s.topicsByID))
	for _, topic := range s.topicsByID {
		topics = append(topics, topic)
	}
	files := append([]*model.FileItem(nil), s.unpublished...)
	for _, inTopic := range s.filesByTopic {
		files = append(files, inTopic...)
	}
	return topics, files
}

// NewMetadataStore inicializa el almacén de metadatos.
func NewMetadataStore(cacheDir string) *MetadataStore {
	if cacheDir != "" {
		prepareCacheDir(cacheDir)
	}
	return &MetadataStore{
		cacheDir:     cacheDir,
		topicsByID:   make(map[int]*model.Topic),
		topicsByName: make(map[string]*model.Topic),
		filesByName:  make(map[int]map[string]*model.FileItem),
		fileEntries:  make(map[int][]FileEntry),
		filesByTopic: make(map[int][]*model.FileItem),
		filesByID:    make(map[int64]*model.FileItem),
		archives:     make(map[string]*model.SplitArchive),
	}
}

// SyncState actualiza atómicamente el estado de temas y sus archivos.
// Excluye automáticamente cualquier tema que no contenga archivos compatibles.
func (s *MetadataStore) SyncState(topics []*model.Topic, filesByTopic map[int][]*model.FileItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.rebuildNamesLocked()

	s.topicsByID = make(map[int]*model.Topic)
	s.filesByTopic = make(map[int][]*model.FileItem)
	s.filesByID = make(map[int64]*model.FileItem)

	for _, t := range topics {
		files, ok := filesByTopic[t.ID]
		if ok && len(files) > 0 {
			s.topicsByID[t.ID] = t
			s.filesByTopic[t.ID] = files
			for _, f := range files {
				s.filesByID[f.ID] = f
			}
		}
	}
}

// SyncFlatFiles replaces the indexed files when topic folders are disabled.
func (s *MetadataStore) SyncFlatFiles(files []*model.FileItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.rebuildNamesLocked()

	s.topicsByID = make(map[int]*model.Topic)
	s.filesByTopic = make(map[int][]*model.FileItem)
	s.filesByID = make(map[int64]*model.FileItem)
	if len(files) == 0 {
		return
	}
	s.filesByTopic[0] = append([]*model.FileItem(nil), files...)
	for _, file := range files {
		s.filesByID[file.ID] = file
	}
}

// SyncMovieFiles keeps standalone movies at the mount root and groups numbered
// parts under their Telegram topic folders.
func (s *MetadataStore) SyncMovieFiles(topics []*model.Topic, rootFiles []*model.FileItem, filesByTopic map[int][]*model.FileItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.rebuildNamesLocked()
	s.topicsByID = make(map[int]*model.Topic)
	s.filesByTopic = make(map[int][]*model.FileItem)
	s.filesByID = make(map[int64]*model.FileItem)
	s.filesByTopic[0] = append([]*model.FileItem(nil), rootFiles...)
	if len(rootFiles) > 0 {
		for _, file := range rootFiles {
			s.filesByID[file.ID] = file
		}
	}
	for _, topic := range topics {
		files := filesByTopic[topic.ID]
		if len(files) == 0 {
			continue
		}
		s.topicsByID[topic.ID] = topic
		s.filesByTopic[topic.ID] = append([]*model.FileItem(nil), files...)
		for _, file := range files {
			s.filesByID[file.ID] = file
		}
	}
}

// MergeFlatFiles exposes newly discovered files while preserving the previous
// index until a complete scan can safely prune stale entries.
func (s *MetadataStore) MergeFlatFiles(files []*model.FileItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.rebuildNamesLocked()
	byID := make(map[int64]*model.FileItem, len(s.filesByTopic[0])+len(files))
	for _, file := range s.filesByTopic[0] {
		byID[file.ID] = file
	}
	for _, file := range files {
		byID[file.ID] = file
		s.filesByID[file.ID] = file
	}
	merged := make([]*model.FileItem, 0, len(byID))
	for _, file := range byID {
		merged = append(merged, file)
	}
	s.filesByTopic[0] = merged
}

// MergeState adds newly discovered files to the currently mounted index without
// pruning old entries; pruning is reserved for a completed full synchronization.
func (s *MetadataStore) MergeState(topics []*model.Topic, filesByTopic map[int][]*model.FileItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.rebuildNamesLocked()
	for _, topic := range topics {
		s.topicsByID[topic.ID] = topic
	}
	for topicID, files := range filesByTopic {
		byID := make(map[int64]*model.FileItem, len(s.filesByTopic[topicID])+len(files))
		for _, file := range s.filesByTopic[topicID] {
			byID[file.ID] = file
		}
		for _, file := range files {
			byID[file.ID] = file
			s.filesByID[file.ID] = file
		}
		merged := make([]*model.FileItem, 0, len(byID))
		for _, file := range byID {
			merged = append(merged, file)
		}
		s.filesByTopic[topicID] = merged
	}
}

// SetTopics actualiza la lista de temas.
func (s *MetadataStore) SetTopics(topics []*model.Topic) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.rebuildNamesLocked()

	s.topicsByID = make(map[int]*model.Topic)
	for _, t := range topics {
		s.topicsByID[t.ID] = t
	}
}

// GetTopics devuelve todos los temas registrados que contengan al menos un archivo compatible.
func (s *MetadataStore) GetTopics() []*model.Topic {
	s.mu.RLock()
	defer s.mu.RUnlock()

	list := make([]*model.Topic, 0, len(s.topicsByID))
	for _, t := range s.topicsByID {
		if len(s.filesByTopic[t.ID]) > 0 {
			list = append(list, t)
		}
	}
	return list
}

// TopicEntries devuelve los temas con al menos un archivo compatible, con su
// nombre de carpeta visible, ordenados por nombre.
func (s *MetadataStore) TopicEntries() []TopicEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return append([]TopicEntry(nil), s.topicEntries...)
}

// GetTopicByName busca un tema por su nombre de carpeta visible (el título
// saneado y desduplicado, ver TopicEntries), siempre que contenga al menos un
// archivo compatible.
func (s *MetadataStore) GetTopicByName(name string) (*model.Topic, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	t, ok := s.topicsByName[name]
	if !ok || len(s.filesByTopic[t.ID]) == 0 {
		return nil, false
	}
	return t, true
}

// SetFilesForTopic asocia la lista de archivos a un tema concreto.
// Si la lista está vacía, se elimina el tema del árbol de carpetas.
func (s *MetadataStore) SetFilesForTopic(topicID int, files []*model.FileItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.rebuildNamesLocked()

	// Limpiar referencias anteriores de este tema en filesByID
	if prevFiles, ok := s.filesByTopic[topicID]; ok {
		for _, pf := range prevFiles {
			delete(s.filesByID, pf.ID)
		}
	}

	if len(files) == 0 {
		delete(s.filesByTopic, topicID)
		delete(s.topicsByID, topicID)
		return
	}

	s.filesByTopic[topicID] = files
	for _, f := range files {
		s.filesByID[f.ID] = f
	}
}

// GetFilesForTopic retorna los archivos asociados a un tema.
func (s *MetadataStore) GetFilesForTopic(topicID int) []*model.FileItem {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return append([]*model.FileItem(nil), s.filesByTopic[topicID]...)
}

// GetFilesAtRoot returns files indexed without topic subfolders.
func (s *MetadataStore) GetFilesAtRoot() []*model.FileItem {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if flatFiles, ok := s.filesByTopic[0]; ok {
		return append([]*model.FileItem(nil), flatFiles...)
	}
	var files []*model.FileItem
	for _, topicFiles := range s.filesByTopic {
		files = append(files, topicFiles...)
	}
	return files
}

// GetFileByID busca un archivo por su Document ID de Telegram.
func (s *MetadataStore) GetFileByID(fileID int64) (*model.FileItem, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	f, ok := s.filesByID[fileID]
	return f, ok
}

// PublishedFile devuelve el fichero que se ve en el montaje con ese ID, con los
// datos de Telegram vigentes. Incluye los del interior de un zip partido.
func (s *MetadataStore) PublishedFile(fileID int64) (*model.FileItem, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	f, ok := s.publishedByID[fileID]
	return f, ok
}

// GetFileByNameInTopic busca un archivo por su nombre visible (saneado y
// único, ver TopicFileEntries) dentro de un tema. El tema 0 es la raíz.
func (s *MetadataStore) GetFileByNameInTopic(topicID int, fileName string) (*model.FileItem, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	f, ok := s.filesByName[topicID][fileName]
	return f, ok
}

// TopicFileEntries devuelve los archivos de un tema con su nombre visible,
// ordenados por nombre. El tema 0 es la raíz (modos flat y movies).
func (s *MetadataStore) TopicFileEntries(topicID int) []FileEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return append([]FileEntry(nil), s.fileEntries[topicID]...)
}

// RootFileEntries devuelve los archivos publicados en la raíz con su nombre
// visible, que nunca coincide con el de una carpeta de tema. Si no hay índice
// plano (caché de otro modo de contenido), publica todos los archivos.
func (s *MetadataStore) RootFileEntries() []FileEntry {
	s.mu.RLock()
	if _, ok := s.filesByTopic[0]; ok {
		defer s.mu.RUnlock()
		return append([]FileEntry(nil), s.fileEntries[0]...)
	}
	if s.rootFallbackByName != nil {
		defer s.mu.RUnlock()
		return append([]FileEntry(nil), s.rootFallbackEntries...)
	}
	s.mu.RUnlock()

	entries, _ := s.rootFallback()
	return append([]FileEntry(nil), entries...)
}

// LookupRootFile busca por nombre visible un archivo publicado en la raíz. Es
// una búsqueda en mapa con y sin índice plano.
func (s *MetadataStore) LookupRootFile(name string) (*model.FileItem, bool) {
	s.mu.RLock()
	if _, flat := s.filesByTopic[0]; flat {
		file, ok := s.filesByName[0][name]
		s.mu.RUnlock()
		return file, ok
	}
	if s.rootFallbackByName != nil {
		file, ok := s.rootFallbackByName[name]
		s.mu.RUnlock()
		return file, ok
	}
	s.mu.RUnlock()

	_, byName := s.rootFallback()
	file, ok := byName[name]
	return file, ok
}

// rootFallback devuelve el índice de la raíz sin índice plano, calculándolo si
// no existe. Toma s.mu en escritura.
func (s *MetadataStore) rootFallback() ([]FileEntry, map[string]*model.FileItem) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.rootFallbackByName == nil {
		var files []*model.FileItem
		for _, topicFiles := range s.filesByTopic {
			files = append(files, s.publishedFilesLocked(topicFiles)...)
		}
		entries := namedFiles(files, s.topicsByName)
		byName := make(map[string]*model.FileItem, len(entries))
		for _, entry := range entries {
			byName[entry.Name] = entry.File
		}
		s.rootFallbackEntries = entries
		s.rootFallbackByName = byName
	}
	return s.rootFallbackEntries, s.rootFallbackByName
}

// rebuildNamesLocked recalcula el índice de nombres visibles a partir de los
// temas y archivos indexados. Se llama con s.mu tomado en escritura
// tras cada cambio. El resultado depende solo del contenido del índice, no del
// orden en que llegó, así que los nombres son estables entre sincronizaciones.
func (s *MetadataStore) rebuildNamesLocked() {
	s.rootFallbackEntries = nil
	s.rootFallbackByName = nil

	topics := make([]*model.Topic, 0, len(s.topicsByID))
	for id, topic := range s.topicsByID {
		if len(s.filesByTopic[id]) > 0 {
			topics = append(topics, topic)
		}
	}
	items := make([]fsname.Item, len(topics))
	for i, topic := range topics {
		items[i] = fsname.Item{
			Raw:      topic.Title,
			Fallback: fmt.Sprintf("topic_%d", topic.ID),
			Order:    int64(topic.ID),
			Suffix:   fmt.Sprintf(" (%d)", topic.ID),
		}
	}
	names := fsname.Assign(items, nil, false)

	s.topicsByName = make(map[string]*model.Topic, len(topics))
	s.topicEntries = make([]TopicEntry, len(topics))
	for i, topic := range topics {
		s.topicsByName[names[i]] = topic
		s.topicEntries[i] = TopicEntry{Name: names[i], Topic: topic}
	}
	sort.Slice(s.topicEntries, func(a, b int) bool { return s.topicEntries[a].Name < s.topicEntries[b].Name })

	s.filesByName = make(map[int]map[string]*model.FileItem, len(s.filesByTopic))
	s.fileEntries = make(map[int][]FileEntry, len(s.filesByTopic))
	s.publishedByID = make(map[int64]*model.FileItem)
	for topicID, files := range s.filesByTopic {
		// En la raíz (modo movies) los archivos comparten directorio con las
		// carpetas de tema: no pueden tomar un nombre de carpeta.
		var reserved map[string]*model.Topic
		if topicID == 0 {
			reserved = s.topicsByName
		}
		entries := namedFiles(s.publishedFilesLocked(files), reserved)
		byName := make(map[string]*model.FileItem, len(entries))
		for _, entry := range entries {
			byName[entry.Name] = entry.File
			s.publishedByID[entry.File.ID] = entry.File
		}
		s.filesByName[topicID] = byName
		s.fileEntries[topicID] = entries
	}
}

// namedFiles asigna a cada archivo un nombre visible válido y único que no
// coincide con ninguna clave de reserved. En una colisión conserva el nombre el
// mensaje más antiguo y los demás reciben " (ID de mensaje)" antes de la
// extensión. Devuelve las entradas ordenadas por nombre.
func namedFiles(files []*model.FileItem, reserved map[string]*model.Topic) []FileEntry {
	items := make([]fsname.Item, len(files))
	for i, file := range files {
		items[i] = fsname.Item{
			Raw:      file.FileName,
			Fallback: fmt.Sprintf("file_%d", file.ID),
			Order:    int64(file.MessageID),
			Tiebreak: file.ID,
			Suffix:   fmt.Sprintf(" (%d)", file.MessageID),
		}
	}
	var taken map[string]bool
	if len(reserved) > 0 {
		taken = make(map[string]bool, len(reserved))
		for name := range reserved {
			taken[name] = true
		}
	}
	names := fsname.Assign(items, taken, true)
	entries := make([]FileEntry, len(files))
	for i, file := range files {
		entries[i] = FileEntry{Name: names[i], File: file}
	}
	sort.Slice(entries, func(a, b int) bool { return entries[a].Name < entries[b].Name })
	return entries
}

type metadataSnapshot struct {
	Topics    []*model.Topic            `json:"topics"`
	Files     map[int][]*model.FileItem `json:"files"`
	FlatFiles []*model.FileItem         `json:"flat_files,omitempty"`
	Archives  []*model.SplitArchive     `json:"split_archives,omitempty"`

	Sync        *SyncPoint        `json:"sync,omitempty"`
	Unpublished []*model.FileItem `json:"unpublished_files,omitempty"`
}

// SearchCheckpoint stores resumable search progress separately from metadata.json.
type SearchCheckpoint struct {
	Version   int                          `json:"version"`
	Config    string                       `json:"config"`
	Point     int                          `json:"point"` // punto de Telegram al empezar la búsqueda
	StartedAt int64                        `json:"started_at"`
	Cutoff    int64                        `json:"cutoff"`
	StartDate int                          `json:"start_date"`
	Completed map[string]bool              `json:"completed_ranges"`
	Files     map[string][]*model.FileItem `json:"files_by_extension"`
}

const (
	searchCheckpointName = "search_progress.json"
	metadataFileName     = "metadata.json"
)

func (s *MetadataStore) LoadSearchCheckpoint() (*SearchCheckpoint, error) {
	if s.cacheDir == "" {
		return nil, nil
	}
	b, err := readCacheFile(filepath.Join(s.cacheDir, searchCheckpointName))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cp SearchCheckpoint
	if err := json.Unmarshal(b, &cp); err != nil {
		return nil, err
	}
	return &cp, nil
}

func (s *MetadataStore) SaveSearchCheckpoint(cp *SearchCheckpoint) error {
	if s.cacheDir == "" {
		return nil
	}
	b, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(s.cacheDir, searchCheckpointName), b)
}

func (s *MetadataStore) ClearSearchCheckpoint() error {
	if s.cacheDir == "" {
		return nil
	}
	err := os.Remove(filepath.Join(s.cacheDir, searchCheckpointName))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// SaveToDisk guarda un volcado JSON atómico de los metadatos para acelerar arranques en frío.
func (s *MetadataStore) SaveToDisk() error {
	if s.cacheDir == "" {
		return nil
	}

	s.mu.RLock()
	snap := metadataSnapshot{
		Topics: make([]*model.Topic, 0),
		Files:  make(map[int][]*model.FileItem),
	}
	for _, t := range s.topicsByID {
		files := s.filesByTopic[t.ID]
		if len(files) > 0 {
			snap.Topics = append(snap.Topics, t)
			snap.Files[t.ID] = files
		}
	}
	snap.FlatFiles = append([]*model.FileItem(nil), s.filesByTopic[0]...)
	if s.syncPoint != (SyncPoint{}) {
		point := s.syncPoint
		snap.Sync = &point
	}
	snap.Unpublished = s.unpublished
	for _, archive := range s.archives {
		snap.Archives = append(snap.Archives, archive)
	}
	sort.Slice(snap.Archives, func(a, b int) bool {
		if snap.Archives[a].Name != snap.Archives[b].Name {
			return snap.Archives[a].Name < snap.Archives[b].Name
		}
		return snap.Archives[a].Key() < snap.Archives[b].Key()
	})
	s.mu.RUnlock()

	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("error serializando metadatos: %w", err)
	}

	if err := writeFileAtomic(filepath.Join(s.cacheDir, metadataFileName), data); err != nil {
		return fmt.Errorf("error escribiendo snapshot de metadatos: %w", err)
	}
	return nil
}

// LoadFromDisk carga los metadatos guardados previamente si existen.
func (s *MetadataStore) LoadFromDisk() error {
	if s.cacheDir == "" {
		return nil
	}

	data, err := readCacheFile(filepath.Join(s.cacheDir, metadataFileName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	var snap metadataSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return fmt.Errorf("error deserializando metadatos: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.rebuildNamesLocked()

	s.topicsByID = make(map[int]*model.Topic)
	s.filesByTopic = make(map[int][]*model.FileItem)
	s.filesByID = make(map[int64]*model.FileItem)

	for _, t := range snap.Topics {
		files, ok := snap.Files[t.ID]
		if ok && len(files) > 0 {
			s.topicsByID[t.ID] = t
			s.filesByTopic[t.ID] = files
			for _, f := range files {
				s.filesByID[f.ID] = f
			}
		}
	}
	if len(snap.FlatFiles) > 0 {
		s.filesByTopic[0] = append([]*model.FileItem(nil), snap.FlatFiles...)
		for _, file := range snap.FlatFiles {
			s.filesByID[file.ID] = file
		}
	}

	s.syncPoint = SyncPoint{}
	if snap.Sync != nil {
		s.syncPoint = *snap.Sync
	}
	s.unpublished = snap.Unpublished

	s.archives = make(map[string]*model.SplitArchive, len(snap.Archives))
	for _, archive := range snap.Archives {
		if archive != nil {
			s.archives[archive.Key()] = archive
		}
	}

	slog.Info("Metadatos cargados exitosamente desde caché local de disco", "temas_con_contenido", len(s.topicsByID), "ficheros_en_raiz", len(s.filesByTopic[0]))
	return nil
}
