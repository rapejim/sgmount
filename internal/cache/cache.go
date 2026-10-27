package cache

import (
	"container/list"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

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

// MetadataStore gestiona en memoria y disco el árbol de temas y archivos para FUSE.
type MetadataStore struct {
	mu           sync.RWMutex
	cacheDir     string
	topicsByID   map[int]*model.Topic
	topicsByName map[string]*model.Topic
	filesByTopic map[int][]*model.FileItem
	filesByID    map[int64]*model.FileItem
}

// NewMetadataStore inicializa el almacén de metadatos.
func NewMetadataStore(cacheDir string) *MetadataStore {
	if cacheDir != "" {
		_ = os.MkdirAll(cacheDir, 0755)
	}
	return &MetadataStore{
		cacheDir:     cacheDir,
		topicsByID:   make(map[int]*model.Topic),
		topicsByName: make(map[string]*model.Topic),
		filesByTopic: make(map[int][]*model.FileItem),
		filesByID:    make(map[int64]*model.FileItem),
	}
}

// SyncState actualiza atómicamente el estado de temas y sus archivos.
// Excluye automáticamente cualquier tema que no contenga archivos compatibles.
func (s *MetadataStore) SyncState(topics []*model.Topic, filesByTopic map[int][]*model.FileItem) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.topicsByID = make(map[int]*model.Topic)
	s.topicsByName = make(map[string]*model.Topic)
	s.filesByTopic = make(map[int][]*model.FileItem)
	s.filesByID = make(map[int64]*model.FileItem)

	for _, t := range topics {
		files, ok := filesByTopic[t.ID]
		if ok && len(files) > 0 {
			s.topicsByID[t.ID] = t
			s.topicsByName[t.Title] = t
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

	s.topicsByID = make(map[int]*model.Topic)
	s.topicsByName = make(map[string]*model.Topic)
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
	s.topicsByID = make(map[int]*model.Topic)
	s.topicsByName = make(map[string]*model.Topic)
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
		s.topicsByName[topic.Title] = topic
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
	for _, topic := range topics {
		s.topicsByID[topic.ID] = topic
		s.topicsByName[topic.Title] = topic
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

	s.topicsByID = make(map[int]*model.Topic)
	s.topicsByName = make(map[string]*model.Topic)
	for _, t := range topics {
		s.topicsByID[t.ID] = t
		s.topicsByName[t.Title] = t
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

// GetTopicByName busca un tema por su título exacto, siempre que contenga al menos un archivo compatible.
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

	// Limpiar referencias anteriores de este tema en filesByID
	if prevFiles, ok := s.filesByTopic[topicID]; ok {
		for _, pf := range prevFiles {
			delete(s.filesByID, pf.ID)
		}
	}

	if len(files) == 0 {
		delete(s.filesByTopic, topicID)
		if t, ok := s.topicsByID[topicID]; ok {
			delete(s.topicsByID, topicID)
			delete(s.topicsByName, t.Title)
		}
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

// GetFileByNameInTopic busca un archivo por nombre dentro de un tema específico.
func (s *MetadataStore) GetFileByNameInTopic(topicID int, fileName string) (*model.FileItem, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	files, ok := s.filesByTopic[topicID]
	if !ok {
		return nil, false
	}
	for _, f := range files {
		if f.FileName == fileName {
			return f, true
		}
	}
	return nil, false
}

type metadataSnapshot struct {
	Topics    []*model.Topic            `json:"topics"`
	Files     map[int][]*model.FileItem `json:"files"`
	FlatFiles []*model.FileItem         `json:"flat_files,omitempty"`
}

// SearchCheckpoint stores resumable search progress separately from metadata.json.
type SearchCheckpoint struct {
	Version    int                          `json:"version"`
	ChatID     int64                        `json:"chat_id"`
	FlatMode   bool                         `json:"flat_mode"`
	StartedAt  int64                        `json:"started_at"`
	Cutoff     int64                        `json:"cutoff"`
	StartDate  int                          `json:"start_date"`
	Extensions []string                     `json:"extensions"`
	Completed  map[string]bool              `json:"completed_ranges"`
	Files      map[string][]*model.FileItem `json:"files_by_extension"`
}

const searchCheckpointName = "search_progress.json"

func (s *MetadataStore) LoadSearchCheckpoint() (*SearchCheckpoint, error) {
	if s.cacheDir == "" {
		return nil, nil
	}
	b, err := os.ReadFile(filepath.Join(s.cacheDir, searchCheckpointName))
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
	path := filepath.Join(s.cacheDir, searchCheckpointName)
	if err := os.WriteFile(path+".tmp", b, 0644); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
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
	s.mu.RUnlock()

	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("error serializando metadatos: %w", err)
	}

	filePath := filepath.Join(s.cacheDir, "metadata.json")
	tmpPath := filePath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		return fmt.Errorf("error escribiendo snapshot de metadatos: %w", err)
	}

	return os.Rename(tmpPath, filePath)
}

// LoadFromDisk carga los metadatos guardados previamente si existen.
func (s *MetadataStore) LoadFromDisk() error {
	if s.cacheDir == "" {
		return nil
	}

	filePath := filepath.Join(s.cacheDir, "metadata.json")
	data, err := os.ReadFile(filePath)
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

	s.topicsByID = make(map[int]*model.Topic)
	s.topicsByName = make(map[string]*model.Topic)
	s.filesByTopic = make(map[int][]*model.FileItem)
	s.filesByID = make(map[int64]*model.FileItem)

	for _, t := range snap.Topics {
		files, ok := snap.Files[t.ID]
		if ok && len(files) > 0 {
			s.topicsByID[t.ID] = t
			s.topicsByName[t.Title] = t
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

	slog.Info("Metadatos cargados exitosamente desde caché local de disco", "temas_con_contenido", len(s.topicsByID), "ficheros_en_raiz", len(s.filesByTopic[0]))
	return nil
}
