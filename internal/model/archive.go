package model

import (
	"strconv"
	"strings"
)

// Extent es un tramo contiguo de un fichero de Telegram: Length bytes de File a
// partir de Offset.
type Extent struct {
	File   *FileItem
	Offset int64
	Length int64
}

// Segment es un Extent guardado en metadata.json: Part es la posición de la
// parte dentro de SplitArchive.PartIDs.
type Segment struct {
	Part   int   `json:"part"`
	Offset int64 `json:"offset"`
	Length int64 `json:"length"`
}

// ArchiveEntry es un fichero guardado sin comprimir ni cifrar dentro de un
// archivo partido. Sus bytes son la concatenación de Segments.
type ArchiveEntry struct {
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Segments []Segment `json:"segments"`
}

// SplitArchive es el resultado de analizar un archivo partido (p. ej.
// pelicula.zip.001 y pelicula.zip.002). Se identifica por sus partes: si
// cambian en Telegram, se analiza de nuevo.
type SplitArchive struct {
	Name    string         `json:"name"`
	PartIDs []int64        `json:"part_ids"`
	Entries []ArchiveEntry `json:"entries,omitempty"`
	// Reason explica por qué no se puede leer algún fichero de su interior.
	Reason string `json:"reason,omitempty"`
}

// Key identifica el archivo por los Document ID de sus partes, en orden.
func (a *SplitArchive) Key() string { return PartsKey(a.PartIDs) }

// PartsKey es la clave de un archivo formado por las partes ids.
func PartsKey(ids []int64) string {
	var b strings.Builder
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatInt(id, 10))
	}
	return b.String()
}
