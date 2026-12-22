package cache

import (
	"fmt"
	"hash/fnv"
	"math"

	"github.com/rapejim/sgmount/internal/model"
	"github.com/rapejim/sgmount/internal/splitzip"
)

// PublishArchiveEntries hace que los zips partidos ya analizados se publiquen
// como los ficheros de su interior que acepta included, en lugar de sus partes.
// Debe llamarse antes de montar.
func (s *MetadataStore) PublishArchiveEntries(included func(fileName string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.rebuildNamesLocked()
	s.entryIncluded = included
}

// ArchiveSets devuelve los zips partidos del índice, analizados o no.
func (s *MetadataStore) ArchiveSets() []splitzip.Set {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var sets []splitzip.Set
	for _, files := range s.filesByTopic {
		sets = append(sets, splitzip.Group(files)...)
	}
	return sets
}

// HasArchive indica si ya se analizó el zip con esa clave (splitzip.Set.Key).
func (s *MetadataStore) HasArchive(key string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.archives[key] != nil
}

// AddArchive guarda el análisis de un zip partido y actualiza el montaje.
func (s *MetadataStore) AddArchive(archive *model.SplitArchive) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.rebuildNamesLocked()
	s.archives[archive.Key()] = archive
}

// PruneArchives olvida los análisis de zips que ya no están en el índice. Solo
// debe llamarse tras una sincronización completa.
func (s *MetadataStore) PruneArchives() {
	keep := make(map[string]bool)
	for _, set := range s.ArchiveSets() {
		keep[set.Key()] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.archives {
		if !keep[key] {
			delete(s.archives, key)
		}
	}
}

// publishedFilesLocked devuelve los ficheros que se ven en el montaje para los
// de una carpeta: las partes de un zip analizado se sustituyen por los ficheros
// de su interior. Si ninguno se puede publicar, se ven las partes.
func (s *MetadataStore) publishedFilesLocked(files []*model.FileItem) []*model.FileItem {
	if s.entryIncluded == nil || len(s.archives) == 0 {
		return files
	}
	hidden := make(map[int64]bool)
	var virtual []*model.FileItem
	for _, set := range splitzip.Group(files) {
		archive := s.archives[set.Key()]
		if archive == nil {
			continue
		}
		found := false
		for i, entry := range archive.Entries {
			if !s.entryIncluded(entry.Name) {
				continue
			}
			if file := virtualFile(set, archive, i); file != nil {
				virtual = append(virtual, file)
				found = true
			}
		}
		if found {
			for _, part := range set.Parts {
				hidden[part.ID] = true
			}
		}
	}
	if len(virtual) == 0 {
		return files
	}
	published := make([]*model.FileItem, 0, len(files)+len(virtual)-len(hidden))
	for _, file := range files {
		if !hidden[file.ID] {
			published = append(published, file)
		}
	}
	return append(published, virtual...)
}

// virtualFile construye el fichero index de archive, cuyos bytes se leen de las
// partes de set. Devuelve nil si los tramos guardados no cuadran con ellas
// (metadata.json dañado).
func virtualFile(set splitzip.Set, archive *model.SplitArchive, index int) *model.FileItem {
	entry := archive.Entries[index]
	first := set.Parts[0]
	file := &model.FileItem{
		ID:        virtualID(archive.Key(), index),
		MessageID: first.MessageID,
		TopicID:   first.TopicID,
		FileName:  entry.Name,
		FileSize:  entry.Size,
		Date:      first.Date,
	}
	var total int64
	for _, segment := range entry.Segments {
		if segment.Part < 0 || segment.Part >= len(set.Parts) {
			return nil
		}
		part := set.Parts[segment.Part]
		if segment.Offset < 0 || segment.Length <= 0 || segment.Offset > part.FileSize-segment.Length {
			return nil
		}
		file.Extents = append(file.Extents, model.Extent{File: part, Offset: segment.Offset, Length: segment.Length})
		total += segment.Length
	}
	if total != entry.Size || total == 0 {
		return nil
	}
	return file
}

// virtualID es un identificador estable para un fichero del interior de un zip.
// Es negativo para no coincidir nunca con un Document ID de Telegram: ambos se
// usan como número de inodo.
func virtualID(key string, index int) int64 {
	h := fnv.New64a()
	fmt.Fprintf(h, "%s/%d", key, index)
	return -int64(h.Sum64()&math.MaxInt64) - 1
}
