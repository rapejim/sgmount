package model

import (
	"time"
)

// Topic representa un tema (Forum Topic / Thread) dentro de un Supergrupo de Telegram.
type Topic struct {
	ID        int       `json:"id"`
	Title     string    `json:"title"`
	IconColor int       `json:"icon_color,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// FileItem representa un archivo multimedia (ej: .mkv) asociado a un mensaje de un tema.
type FileItem struct {
	ID            int64     `json:"id"`             // Document ID de Telegram
	AccessHash    int64     `json:"access_hash"`    // Access Hash requerido por MTProto para descarga
	FileReference []byte    `json:"file_reference"` // Token de referencia de archivo de Telegram
	MessageID     int       `json:"message_id"`     // ID del mensaje en el supergrupo
	TopicID       int       `json:"topic_id"`       // ID del tema (top_thread_id)
	FileName      string    `json:"file_name"`      // Nombre limpio del archivo (ej: Pelicula.mkv)
	FileSize      int64     `json:"file_size"`      // Tamaño en bytes
	MimeType      string    `json:"mime_type"`      // Tipo MIME reportado
	DCID          int       `json:"dc_id"`          // Datacenter ID donde reside el archivo
	Date          time.Time `json:"date"`           // Fecha del mensaje

	// Extents solo lo tienen los ficheros virtuales (el interior de un archivo
	// partido): sus bytes son la concatenación de estos tramos. Se calcula al
	// construir el índice de nombres y no se guarda en disco.
	Extents []Extent `json:"-"`
}

// FileLocationInput encapsula los parámetros para solicitar chunks de un documento por MTProto.
type FileLocationInput struct {
	ID            int64
	AccessHash    int64
	FileReference []byte
}

// ChunkLen devuelve los bytes que debe medir el chunk partIndex de tamaño
// chunkSize: chunkSize, salvo el último, que mide lo que quede del fichero.
// Fuera del fichero devuelve 0.
func (f *FileItem) ChunkLen(partIndex, chunkSize int) int {
	offset := int64(partIndex) * int64(chunkSize)
	if partIndex < 0 || chunkSize <= 0 || offset >= f.FileSize {
		return 0
	}
	if remaining := f.FileSize - offset; remaining < int64(chunkSize) {
		return int(remaining)
	}
	return chunkSize
}
