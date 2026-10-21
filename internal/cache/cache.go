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

// GetTopics devuelve una copia de todos los temas registrados.
func (s *MetadataStore) GetTopics() []*model.Topic {
	s.mu.RUnlock()
	defer s.mu.RUnlock()

	list := make([]*model.Topic, 0, len(s.topicsByID))
	for _, t := range s.topicsByID {
		list = append(list, t)
	}
	return list
}

// GetTopicByName busca un tema por su título exacto.
func (s *MetadataStore) GetTopicByName(name string) (*model.Topic, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	t, ok := s.topicsByName[name]
	return t, ok
}

// SetFilesForTopic asocia la lista de archivos a un tema concreto.
func (s *MetadataStore) SetFilesForTopic(topicID int, files []*model.FileItem) {
	s.mu.Lock()
	defer s.mu.Unlock()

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
	Topics []*model.Topic             `json:"topics"`
	Files  map[int][]*model.FileItem `json:"files"`
}

// SaveToDisk guarda un volcado JSON atómico de los metadatos para acelerar arranques en frío.
func (s *MetadataStore) SaveToDisk() error {
	if s.cacheDir == "" {
		return nil
	}

	s.mu.RLock()
	snap := metadataSnapshot{
		Topics: make([]*model.Topic, 0, len(s.topicsByID)),
		Files:  s.filesByTopic,
	}
	for _, t := range s.topicsByID {
		snap.Topics = append(snap.Topics, t)
	}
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

	for _, t := range snap.Topics {
		s.topicsByID[t.ID] = t
		s.topicsByName[t.Title] = t
	}
	for topicID, files := range snap.Files {
		s.filesByTopic[topicID] = files
		for _, f := range files {
			s.filesByID[f.ID] = f
		}
	}

	slog.Info("Metadatos cargados exitosamente desde caché local de disco", "temas", len(snap.Topics))
	return nil
}
