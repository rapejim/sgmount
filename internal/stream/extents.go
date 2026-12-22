package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/rapejim/sgmount/internal/floodwait"
)

// ExtentReader lee como un solo fichero varios tramos consecutivos de otros
// (el interior de un archivo partido). Cada tramo usa el FileReader de su parte,
// de modo que la caché y las descargas compartidas son las de esa parte.
type ExtentReader struct {
	extents        []readerExtent
	size           int64
	chunkSize      int
	prefetchChunks int
}

type readerExtent struct {
	reader *FileReader
	start  int64 // posición en el fichero virtual
	offset int64 // posición en la parte
	length int64
}

// NewExtentReader crea un lector vacío; los tramos se añaden en orden con Add.
func NewExtentReader(chunkSize, prefetchChunks int) *ExtentReader {
	return &ExtentReader{chunkSize: chunkSize, prefetchChunks: prefetchChunks}
}

// Add añade al final length bytes de reader a partir de offset. Debe llamarse
// antes de la primera lectura.
func (e *ExtentReader) Add(reader *FileReader, offset, length int64) {
	e.extents = append(e.extents, readerExtent{reader: reader, start: e.size, offset: offset, length: length})
	e.size += length
}

// ReadAtAccess lee como FileReader.ReadAtAccess. La lectura secuencial se
// detecta sobre el fichero completo, así que la precarga continúa en la parte
// siguiente antes de terminar la actual.
func (e *ExtentReader) ReadAtAccess(ctx context.Context, p []byte, offset int64, acc *Access) (int, error) {
	if offset < 0 {
		return 0, fmt.Errorf("offset negativo inválido: %d", offset)
	}
	if offset >= e.size {
		return 0, io.EOF
	}
	// El tope de espera por FLOOD_WAIT cubre la lectura completa, aunque
	// abarque dos partes.
	ctx = floodwait.WithStart(ctx, time.Now())
	total := 0
	for total < len(p) && offset+int64(total) < e.size {
		pos := offset + int64(total)
		ext := e.extents[e.find(pos)]
		n := min(int64(len(p)-total), ext.start+ext.length-pos)
		read, err := ext.reader.readAt(ctx, p[total:total+int(n)], ext.offset+pos-ext.start)
		total += read
		if err != nil && !errors.Is(err, io.EOF) {
			return total, err
		}
		if int64(read) < n {
			return total, io.ErrUnexpectedEOF
		}
	}
	end := offset + int64(total)
	if window := acc.observe(offset, end, e.chunkSize, e.prefetchChunks); window > 0 {
		e.prefetch(end, window)
	}
	if total < len(p) {
		return total, io.EOF
	}
	return total, nil
}

// find devuelve el índice del tramo que contiene pos, que debe ser menor que size.
func (e *ExtentReader) find(pos int64) int {
	return sort.Search(len(e.extents), func(i int) bool {
		return pos < e.extents[i].start+e.extents[i].length
	})
}

// prefetch precarga window chunks a partir del que contiene el último byte
// leído (end-1), repartidos entre las partes que abarquen.
func (e *ExtentReader) prefetch(end int64, window int) {
	chunk := int64(e.chunkSize)
	first := e.find(end - 1)
	for i := first; i < len(e.extents) && window > 0; i++ {
		ext := e.extents[i]
		next := ext.offset / chunk
		if i == first {
			next = (ext.offset+end-1-ext.start)/chunk + 1
		}
		last := (ext.offset + ext.length - 1) / chunk
		count := int(min(last-next+1, int64(window)))
		if count <= 0 {
			continue
		}
		ext.reader.schedulePrefetch(prefetchReq{start: int(next), window: count})
		window -= count
	}
}
