package splitzip

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"strings"
	"testing"

	"github.com/rapejim/sgmount/internal/model"
)

type entry struct {
	name   string
	data   []byte
	method uint16
	raw    bool // nombre sin marcar como UTF-8
}

func buildZip(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, e := range entries {
		f, err := w.CreateHeader(&zip.FileHeader{Name: e.name, Method: e.method, NonUTF8: e.raw})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(e.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// split corta data en partes de partSize y devuelve sus ficheros y un fetcher.
func split(data []byte, partSize int) ([]*model.FileItem, map[int64][]byte) {
	var files []*model.FileItem
	content := make(map[int64][]byte)
	for i := 0; len(data) > 0; i++ {
		n := min(partSize, len(data))
		id := int64(100 + i)
		files = append(files, &model.FileItem{ID: id, MessageID: i + 1, FileName: fmt.Sprintf("peli.zip.%03d", i+1), FileSize: int64(n)})
		content[id] = data[:n]
		data = data[n:]
	}
	return files, content
}

func fetcherFor(content map[int64][]byte, requests *int) Fetcher {
	return func(_ context.Context, file *model.FileItem, part, size int) ([]byte, error) {
		if requests != nil {
			*requests++
		}
		data := content[file.ID]
		start := part * size
		if start >= len(data) {
			return nil, io.EOF
		}
		return data[start:min(start+size, len(data))], nil
	}
}

func analyzeFiles(t *testing.T, files []*model.FileItem, fetch Fetcher) *model.SplitArchive {
	t.Helper()
	sets := Group(files)
	if len(sets) != 1 {
		t.Fatalf("Group() = %d conjuntos, se esperaba 1", len(sets))
	}
	archive, err := Analyze(context.Background(), sets[0], fetch)
	if err != nil {
		t.Fatalf("Analyze() error = %v", err)
	}
	return archive
}

func randomBytes(n int) []byte {
	data := make([]byte, n)
	rand.New(rand.NewSource(1)).Read(data)
	return data
}

func assemble(archive *model.SplitArchive, index int, content map[int64][]byte) []byte {
	var out []byte
	for _, s := range archive.Entries[index].Segments {
		out = append(out, content[archive.PartIDs[s.Part]][s.Offset:s.Offset+s.Length]...)
	}
	return out
}

func TestAnalyzeStoredEntries(t *testing.T) {
	movie, extra := randomBytes(1_000_000), []byte("texto")
	data := buildZip(t, entry{name: "carpeta/Película.mkv", data: movie}, entry{name: "info.nfo", data: extra})
	// Con partes de 999.990 bytes el índice queda repartido entre dos partes.
	for _, partSize := range []int{300_000, 999_990, len(data) - 10, len(data)} {
		files, content := split(data, partSize)
		requests := 0
		archive := analyzeFiles(t, files, fetcherFor(content, &requests))
		if archive.Reason != "" || len(archive.Entries) != 2 {
			t.Fatalf("partes de %d: %+v", partSize, archive)
		}
		if archive.Entries[0].Name != "Película.mkv" || !bytes.Equal(assemble(archive, 0, content), movie) {
			t.Errorf("partes de %d: contenido o nombre distinto (%q)", partSize, archive.Entries[0].Name)
		}
		if !bytes.Equal(assemble(archive, 1, content), extra) {
			t.Errorf("partes de %d: segundo fichero distinto", partSize)
		}
		if requests > 5 {
			t.Errorf("partes de %d: %d peticiones para leer el índice", partSize, requests)
		}
	}
}

func TestAnalyzeUnusableArchives(t *testing.T) {
	movie := randomBytes(200_000)
	stored := buildZip(t, entry{name: "a.mkv", data: movie})
	encrypted := bytes.Clone(stored)
	central := bytes.LastIndex(encrypted, []byte("PK\x01\x02"))
	encrypted[central+8] |= 1
	outside := bytes.Clone(stored)
	central = bytes.LastIndex(outside, []byte("PK\x01\x02"))
	binary.LittleEndian.PutUint32(outside[central+20:], 1<<30)
	binary.LittleEndian.PutUint32(outside[central+24:], 1<<30)

	all := func(files []*model.FileItem) []*model.FileItem { return files }
	for _, tc := range []struct {
		name, reason string
		data         []byte
		pick         func([]*model.FileItem) []*model.FileItem
	}{
		{"comprimido", "comprimido", buildZip(t, entry{name: "a.mkv", data: movie, method: zip.Deflate}), all},
		{"cifrado", "cifrado", encrypted, all},
		{"tamaño falso", "se sale del zip", outside, all},
		{"vacío", "vacío", buildZip(t), all},
		{"no es un zip", "falta la última parte", movie, all},
		{"falta la primera", "falta la parte .001", stored, func(f []*model.FileItem) []*model.FileItem { return f[1:] }},
		{"falta una intermedia", "falta la parte .002", stored, func(f []*model.FileItem) []*model.FileItem { return append(f[:1:1], f[2:]...) }},
		{"falta la última", "falta la última parte", stored, func(f []*model.FileItem) []*model.FileItem { return f[:len(f)-1] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files, content := split(tc.data, 60_000)
			archive := analyzeFiles(t, tc.pick(files), fetcherFor(content, nil))
			if len(archive.Entries) != 0 || !strings.Contains(archive.Reason, tc.reason) {
				t.Fatalf("Analyze() = %+v, se esperaba el motivo %q", archive, tc.reason)
			}
		})
	}
}

// Un zip que declara millones de entradas se rechaza sin reservar memoria.
func TestAnalyzeRejectsHugeEntryCount(t *testing.T) {
	data := buildZip(t, entry{name: "a.mkv", data: randomBytes(1000)})
	end := len(data) - eocdLen
	end64 := make([]byte, eocd64Len)
	copy(end64, end64Signature)
	binary.LittleEndian.PutUint64(end64[4:], eocd64Len-12)
	binary.LittleEndian.PutUint64(end64[24:], 1<<40)
	binary.LittleEndian.PutUint64(end64[32:], 1<<40)
	locator := make([]byte, locator64Len)
	copy(locator, loc64Signature)
	binary.LittleEndian.PutUint64(locator[8:], uint64(end))
	eocd := bytes.Clone(data[end:])
	binary.LittleEndian.PutUint16(eocd[10:], 0xffff)
	data = append(append(append(data[:end:end], end64...), locator...), eocd...)

	files, content := split(data, 500)
	if archive := analyzeFiles(t, files, fetcherFor(content, nil)); archive.Reason != errTooLarge.Error() {
		t.Fatalf("Reason = %q, se esperaba %q", archive.Reason, errTooLarge)
	}
}

// Un fallo de descarga es un error y no un motivo: se debe reintentar.
func TestAnalyzeReturnsFetchError(t *testing.T) {
	files, _ := split(randomBytes(1000), 600)
	want := errors.New("sin conexión")
	_, err := Analyze(context.Background(), Group(files)[0], func(context.Context, *model.FileItem, int, int) ([]byte, error) { return nil, want })
	if !errors.Is(err, want) {
		t.Fatalf("Analyze() error = %v, se esperaba %v", err, want)
	}
}

func TestEntryNameCP437(t *testing.T) {
	data := buildZip(t, entry{name: "dir\\Cu\xa4ados.mkv", data: []byte("x"), raw: true})
	files, content := split(data, 1000)
	if archive := analyzeFiles(t, files, fetcherFor(content, nil)); len(archive.Entries) != 1 || archive.Entries[0].Name != "Cuñados.mkv" {
		t.Fatalf("Analyze() = %+v", archive)
	}
	if len(cp437) != 128 {
		t.Fatalf("len(cp437) = %d", len(cp437))
	}
}

func TestGroup(t *testing.T) {
	file := func(id int64, message, topic int, name string) *model.FileItem {
		return &model.FileItem{ID: id, MessageID: message, TopicID: topic, FileName: name}
	}
	sets := Group([]*model.FileItem{
		file(5, 50, 1, "a.zip.002"), file(9, 90, 1, "a.zip.001"), file(4, 40, 1, "a.ZIP.001"),
		file(1, 10, 1, "a.zip.001"), // más antigua que la 9
		file(2, 20, 2, "a.zip.001"), // mismo nombre en otro tema
		file(3, 30, 1, "a.mkv"), file(6, 60, 1, "b.7z.001"), file(7, 70, 1, "c.zip.000"),
	})
	var got []string
	for _, set := range sets {
		got = append(got, fmt.Sprintf("%s=%s/%d", set.Name, set.Key(), set.Missing))
	}
	if want := "a.ZIP=4/0 a.zip=1,5/0 a.zip=2/0"; strings.Join(got, " ") != want {
		t.Fatalf("Group() = %v, se esperaba %s", got, want)
	}
}
