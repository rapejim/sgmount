// Package splitzip localiza los ficheros guardados sin comprimir dentro de un
// zip partido en trozos (pelicula.zip.001, pelicula.zip.002...) para poder
// leerlos directamente de sus partes, sin extraerlos.
//
// Las partes son un zip normal cortado: unidas en orden forman el original. Un
// fichero guardado con el método Store ocupa un rango contiguo de ese zip, así
// que basta con saber en qué parte cae cada byte.
//
// Quien sube los ficheros controla su contenido: el análisis acota cuánto lee y
// cuántas entradas acepta.
package splitzip

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/rapejim/sgmount/internal/model"
)

const (
	// blockSize es lo que se pide a Telegram en cada lectura del índice. Debe
	// ser múltiplo de 4 KB y divisor de 1 MB (límites de upload.getFile).
	blockSize = 64 * 1024
	// maxBlocks acota lo que se descarga para analizar un zip (4 MB).
	maxBlocks = 64
	// maxEntries acota los ficheros de un zip: archive/zip reserva memoria
	// según el número que declara el propio zip.
	maxEntries = 1000
)

// errTooLarge indica un índice que supera maxBlocks o maxEntries.
var errTooLarge = errors.New("índice del zip demasiado grande")

var partName = regexp.MustCompile(`(?i)^(.+\.zip)\.(\d{3})$`)

// Set son las partes de un mismo zip, ordenadas. Missing es el número de la
// primera parte que falta entre las conocidas, o 0 si son consecutivas.
type Set struct {
	Name    string
	Parts   []*model.FileItem
	Missing int
}

// Key identifica el conjunto, igual que model.SplitArchive.Key.
func (s Set) Key() string {
	ids := s.partIDs()
	return model.PartsKey(ids)
}

func (s Set) partIDs() []int64 {
	ids := make([]int64, len(s.Parts))
	for i, part := range s.Parts {
		ids[i] = part.ID
	}
	return ids
}

// Group agrupa las partes de zip que hay en files (los ficheros de una carpeta)
// por tema y nombre. Si una parte está repetida usa la del mensaje más antiguo,
// la misma que conserva su nombre en el montaje. El resultado no depende del
// orden de files.
func Group(files []*model.FileItem) []Set {
	type groupKey struct {
		topic int
		name  string
	}
	groups := make(map[groupKey]map[int]*model.FileItem)
	for _, file := range files {
		match := partName.FindStringSubmatch(file.FileName)
		if match == nil {
			continue
		}
		number, err := strconv.Atoi(match[2])
		if err != nil || number == 0 {
			continue
		}
		key := groupKey{file.TopicID, match[1]}
		if groups[key] == nil {
			groups[key] = make(map[int]*model.FileItem)
		}
		if prev := groups[key][number]; prev == nil || older(file, prev) {
			groups[key][number] = file
		}
	}

	sets := make([]Set, 0, len(groups))
	for key, parts := range groups {
		numbers := make([]int, 0, len(parts))
		for number := range parts {
			numbers = append(numbers, number)
		}
		sort.Ints(numbers)
		set := Set{Name: key.name}
		for i, number := range numbers {
			if set.Missing == 0 && number != i+1 {
				set.Missing = i + 1
			}
			set.Parts = append(set.Parts, parts[number])
		}
		sets = append(sets, set)
	}
	sort.Slice(sets, func(a, b int) bool {
		if sets[a].Name != sets[b].Name {
			return sets[a].Name < sets[b].Name
		}
		return older(sets[a].Parts[0], sets[b].Parts[0])
	})
	return sets
}

func older(a, b *model.FileItem) bool {
	if a.MessageID != b.MessageID {
		return a.MessageID < b.MessageID
	}
	return a.ID < b.ID
}

// Fetcher descarga el bloque partIndex, de blockSize bytes, de un fichero.
type Fetcher func(ctx context.Context, file *model.FileItem, partIndex, blockSize int) ([]byte, error)

// Analyze lee el índice del zip formado por set y devuelve los ficheros que se
// pueden leer directamente. Un zip que no sirve no es un error: el resultado
// lleva Reason. Solo devuelve error si falla la descarga, y entonces conviene
// repetir el análisis más tarde.
func Analyze(ctx context.Context, set Set, fetch Fetcher) (*model.SplitArchive, error) {
	archive := &model.SplitArchive{Name: set.Name, PartIDs: set.partIDs()}
	if set.Missing > 0 {
		archive.Reason = fmt.Sprintf("falta la parte .%03d", set.Missing)
		return archive, nil
	}

	r := &partsReader{ctx: ctx, parts: set.Parts, fetch: fetch, blocks: make(map[blockKey][]byte)}
	for _, part := range set.Parts {
		r.size += part.FileSize
	}
	err := analyze(r, archive)
	if r.fetchErr != nil {
		return nil, r.fetchErr
	}
	if err != nil {
		archive.Entries = nil
		switch {
		case errors.Is(err, errTooLarge):
			archive.Reason = err.Error()
		case errors.Is(err, zip.ErrFormat):
			archive.Reason = "no se encuentra el índice del zip: falta la última parte (¿está su extensión en INCLUDE_EXTENSIONS?) o el fichero está dañado"
		default:
			archive.Reason = fmt.Sprintf("índice del zip no válido: %v", err)
		}
	}
	return archive, nil
}

func analyze(r *partsReader, archive *model.SplitArchive) error {
	count, err := declaredEntries(r, r.size)
	if err != nil {
		return err
	}
	if count > maxEntries {
		return errTooLarge
	}
	// ErrInsecurePath acompaña a un Reader válido; de cada ruta solo se usa el
	// nombre final.
	reader, err := zip.NewReader(r, r.size)
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return err
	}
	for _, file := range reader.File {
		if file.FileInfo().IsDir() {
			continue
		}
		name := entryName(file)
		switch {
		case file.Flags&0x1 != 0:
			archive.Reason = fmt.Sprintf("%q está cifrado", name)
			continue
		case file.Method != zip.Store || file.CompressedSize64 != file.UncompressedSize64:
			archive.Reason = fmt.Sprintf("%q está comprimido", name)
			continue
		case file.UncompressedSize64 == 0:
			continue
		}
		offset, err := file.DataOffset()
		if err != nil {
			return err
		}
		// Comparación sin desbordar: el tamaño lo declara el propio zip.
		if offset < 0 || offset > r.size || file.UncompressedSize64 > uint64(r.size-offset) {
			return errors.New("un fichero se sale del zip")
		}
		size := int64(file.UncompressedSize64)
		archive.Entries = append(archive.Entries, model.ArchiveEntry{Name: name, Size: size, Segments: r.segments(offset, size)})
	}
	if len(archive.Entries) == 0 && archive.Reason == "" {
		archive.Reason = "el zip está vacío"
	}
	return nil
}

const (
	eocdLen        = 22 // fin del directorio central, sin comentario
	eocd64Len      = 56
	locator64Len   = 20
	maxCommentLen  = 65535
	eocdSignature  = "PK\x05\x06"
	loc64Signature = "PK\x06\x07"
	end64Signature = "PK\x06\x06"
)

// declaredEntries devuelve cuántas entradas declara el zip, para rechazarlo
// antes de que archive/zip reserve memoria para ellas.
func declaredEntries(r io.ReaderAt, size int64) (uint64, error) {
	var tail []byte
	pos := -1
	for _, n := range []int64{1024, eocdLen + maxCommentLen} {
		n = min(n, size)
		tail = make([]byte, n)
		if _, err := r.ReadAt(tail, size-n); err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		if pos = findEOCD(tail); pos >= 0 {
			break
		}
	}
	if pos < 0 {
		return 0, zip.ErrFormat
	}
	count := uint64(binary.LittleEndian.Uint16(tail[pos+10:]))

	locatorAt := size - int64(len(tail)) + int64(pos) - locator64Len
	if locatorAt < 0 {
		return count, nil
	}
	locator := make([]byte, locator64Len)
	if _, err := r.ReadAt(locator, locatorAt); err != nil {
		return 0, err
	}
	if string(locator[:4]) != loc64Signature {
		return count, nil
	}
	end64At := binary.LittleEndian.Uint64(locator[8:])
	if size < eocd64Len || end64At > uint64(size-eocd64Len) {
		return 0, zip.ErrFormat
	}
	end64 := make([]byte, eocd64Len)
	if _, err := r.ReadAt(end64, int64(end64At)); err != nil {
		return 0, err
	}
	if string(end64[:4]) != end64Signature {
		return 0, zip.ErrFormat
	}
	return max(count, binary.LittleEndian.Uint64(end64[32:])), nil
}

// findEOCD busca desde el final el fin del directorio central, con el mismo
// criterio que archive/zip: su comentario debe caber en lo que queda.
func findEOCD(tail []byte) int {
	for i := len(tail) - eocdLen; i >= 0; i-- {
		if bytes.HasPrefix(tail[i:], []byte(eocdSignature)) &&
			i+eocdLen+int(binary.LittleEndian.Uint16(tail[i+20:])) <= len(tail) {
			return i
		}
	}
	return -1
}

// cp437 son los caracteres 0x80-0xFF de la codificación histórica de los
// nombres de zip.
var cp437 = []rune("ÇüéâäàåçêëèïîìÄÅÉæÆôöòûùÿÖÜ¢£¥₧ƒáíóúñÑªº¿⌐¬½¼¡«»░▒▓│┤╡╢╖╕╣║╗╝╜╛┐└┴┬├─┼╞╟╚╔╩╦╠═╬╧╨╤╥╙╘╒╓╫╪┘┌█▄▌▐▀αßΓπΣσµτΦΘΩδ∞φε∩≡±≥≤⌠⌡÷≈°∙·√ⁿ²■\u00a0")

// entryName devuelve el nombre de file sin carpetas. Un nombre que no es UTF-8
// se interpreta como CP437.
func entryName(file *zip.File) string {
	name := file.Name
	if !utf8.ValidString(name) {
		var b strings.Builder
		for i := 0; i < len(name); i++ {
			if c := name[i]; c < 0x80 {
				b.WriteByte(c)
			} else {
				b.WriteRune(cp437[c-0x80])
			}
		}
		name = b.String()
	}
	return path.Base(strings.ReplaceAll(name, "\\", "/"))
}

type blockKey struct{ part, block int }

// partsReader lee las partes de un zip como si fueran un solo fichero,
// descargando bloques pequeños y como mucho maxBlocks.
type partsReader struct {
	ctx      context.Context
	parts    []*model.FileItem
	size     int64
	fetch    Fetcher
	blocks   map[blockKey][]byte
	fetchErr error // primer fallo de descarga
}

func (r *partsReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("posición negativa")
	}
	total := 0
	for total < len(p) {
		part, inPart := r.locate(off + int64(total))
		if part < 0 {
			return total, io.EOF
		}
		key := blockKey{part, int(inPart / blockSize)}
		data, err := r.block(key)
		if err != nil {
			return total, err
		}
		inBlock := int(inPart % blockSize)
		if inBlock >= len(data) {
			return total, io.ErrUnexpectedEOF
		}
		total += copy(p[total:], data[inBlock:])
	}
	return total, nil
}

func (r *partsReader) block(key blockKey) ([]byte, error) {
	if data, ok := r.blocks[key]; ok {
		return data, nil
	}
	if len(r.blocks) >= maxBlocks {
		return nil, errTooLarge
	}
	data, err := r.fetch(r.ctx, r.parts[key.part], key.block, blockSize)
	if err != nil {
		r.fetchErr = err
		return nil, err
	}
	r.blocks[key] = data
	return data, nil
}

// locate devuelve en qué parte cae off y su posición dentro de ella, o -1 si
// está fuera del zip.
func (r *partsReader) locate(off int64) (int, int64) {
	for i, part := range r.parts {
		if off < part.FileSize {
			return i, off
		}
		off -= part.FileSize
	}
	return -1, 0
}

// segments reparte entre las partes el rango [offset, offset+length) del zip.
func (r *partsReader) segments(offset, length int64) []model.Segment {
	var segments []model.Segment
	for length > 0 {
		part, inPart := r.locate(offset)
		if part < 0 {
			break
		}
		n := min(length, r.parts[part].FileSize-inPart)
		segments = append(segments, model.Segment{Part: part, Offset: inPart, Length: n})
		offset += n
		length -= n
	}
	return segments
}
