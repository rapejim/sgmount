package fuse

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	gofuse "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/floodwait"
	"github.com/rapejim/sgmount/internal/model"
	"github.com/rapejim/sgmount/internal/stream"
)

// RootNode representa la raíz del sistema de archivos FUSE (/mnt/telegram).
type RootNode struct {
	gofuse.Inode
	metaStore           *cache.MetadataStore
	chunkCache          *cache.MemoryChunkCache
	chunkSize           int
	prefetchChunks      int
	fetcher             stream.ChunkFetcherFunc
	prefetchParallelism func() int
	movieMode           bool
}

// NewRootNode crea la raíz del sistema de archivos.
func NewRootNode(
	metaStore *cache.MetadataStore,
	chunkCache *cache.MemoryChunkCache,
	chunkSize int,
	prefetchChunks int,
	fetcher stream.ChunkFetcherFunc,
	movieMode bool,
	parallelism ...func() int,
) *RootNode {
	var getParallelism func() int
	if len(parallelism) > 0 {
		getParallelism = parallelism[0]
	}
	return &RootNode{
		metaStore:           metaStore,
		chunkCache:          chunkCache,
		chunkSize:           chunkSize,
		prefetchChunks:      prefetchChunks,
		fetcher:             fetcher,
		movieMode:           movieMode,
		prefetchParallelism: getParallelism,
	}
}

var _ = (gofuse.NodeReaddirer)((*RootNode)(nil))
var _ = (gofuse.NodeLookuper)((*RootNode)(nil))

// Readdir lista todos los temas como carpetas en el directorio raíz.
func (r *RootNode) Readdir(ctx context.Context) (gofuse.DirStream, syscall.Errno) {
	if r.movieMode {
		files := rootFilesWithUniqueNames(r.metaStore.GetFilesAtRoot())
		slog.Debug("Listado FUSE de la raíz plana", "entries", len(files))
		entries := make([]fuse.DirEntry, 0, len(files))
		for _, file := range files {
			entries = append(entries, fuse.DirEntry{Mode: fuse.S_IFREG, Name: file.FileName, Ino: uint64(file.ID)})
		}
		for _, topic := range r.metaStore.GetTopics() {
			entries = append(entries, fuse.DirEntry{Mode: fuse.S_IFDIR, Name: topic.Title, Ino: uint64(topic.ID + 1000)})
		}
		return gofuse.NewListDirStream(entries), 0
	}

	topics := r.metaStore.GetTopics()
	slog.Debug("Listado FUSE de temas", "entries", len(topics))
	entries := make([]fuse.DirEntry, 0, len(topics))

	for _, t := range topics {
		entries = append(entries, fuse.DirEntry{
			Mode: fuse.S_IFDIR,
			Name: t.Title,
			Ino:  uint64(t.ID + 1000),
		})
	}

	return gofuse.NewListDirStream(entries), 0
}

// Lookup busca una carpeta correspondiente al nombre de un tema.
func (r *RootNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*gofuse.Inode, syscall.Errno) {
	slog.Debug("Búsqueda FUSE en la raíz", "name", name, "content_type", map[bool]string{true: "movies", false: "shows"}[r.movieMode])
	if r.movieMode {
		for _, file := range rootFilesWithUniqueNames(r.metaStore.GetFilesAtRoot()) {
			if file.FileName == name {
				slog.Debug("Archivo encontrado en raíz plana", "name", name, "file_id", file.ID)
				return r.newFileInode(ctx, file, out)
			}
		}
		if _, ok := r.metaStore.GetTopicByName(name); !ok {
			return nil, syscall.ENOENT
		}
	}

	topic, ok := r.metaStore.GetTopicByName(name)
	if !ok {
		slog.Debug("Tema no encontrado en caché FUSE", "name", name)
		return nil, syscall.ENOENT
	}

	out.Mode = fuse.S_IFDIR | 0755
	out.Ino = uint64(topic.ID + 1000)

	topicNode := &TopicNode{
		topic:               topic,
		metaStore:           r.metaStore,
		chunkCache:          r.chunkCache,
		chunkSize:           r.chunkSize,
		prefetchChunks:      r.prefetchChunks,
		fetcher:             r.fetcher,
		prefetchParallelism: r.prefetchParallelism,
	}

	ch := r.NewInode(ctx, topicNode, gofuse.StableAttr{
		Mode: fuse.S_IFDIR,
		Ino:  uint64(topic.ID + 1000),
	})

	return ch, 0
}

func (r *RootNode) newFileInode(ctx context.Context, file *model.FileItem, out *fuse.EntryOut) (*gofuse.Inode, syscall.Errno) {
	out.Mode = fuse.S_IFREG | 0444
	out.Size = uint64(file.FileSize)
	out.Ino = uint64(file.ID)
	out.SetTimes(&file.Date, &file.Date, nil)
	fileNode := r.newFileNode(file)
	return r.NewInode(ctx, fileNode, gofuse.StableAttr{Mode: fuse.S_IFREG, Ino: uint64(file.ID)}), 0
}

func (r *RootNode) newFileNode(file *model.FileItem) *FileNode {
	return &FileNode{
		file: file, chunkSize: r.chunkSize, prefetchChunks: r.prefetchChunks,
		chunkCache: r.chunkCache, fetcher: r.fetcher, prefetchParallelism: r.prefetchParallelism,
	}
}

func rootFilesWithUniqueNames(files []*model.FileItem) []*model.FileItem {
	counts := make(map[string]int, len(files))
	for _, file := range files {
		counts[file.FileName]++
	}
	result := make([]*model.FileItem, 0, len(files))
	usedNames := make(map[string]bool, len(files))
	for _, file := range files {
		name := file.FileName
		if counts[name] > 1 || usedNames[name] {
			extension := filepath.Ext(name)
			base := name[:len(name)-len(extension)]
			name = fmt.Sprintf("%s (%d)%s", base, file.MessageID, extension)
		}
		for usedNames[name] {
			name = fmt.Sprintf("%s (%d)%s", name[:len(name)-len(filepath.Ext(name))], file.MessageID, filepath.Ext(name))
		}
		usedNames[name] = true
		if name == file.FileName {
			result = append(result, file)
			continue
		}
		visibleFile := *file
		visibleFile.FileName = name
		result = append(result, &visibleFile)
	}
	return result
}

// TopicNode representa una carpeta de tema de foro en Telegram.
type TopicNode struct {
	gofuse.Inode
	topic               *model.Topic
	metaStore           *cache.MetadataStore
	chunkCache          *cache.MemoryChunkCache
	chunkSize           int
	prefetchChunks      int
	fetcher             stream.ChunkFetcherFunc
	prefetchParallelism func() int
}

var _ = (gofuse.NodeReaddirer)((*TopicNode)(nil))
var _ = (gofuse.NodeLookuper)((*TopicNode)(nil))

// Readdir lista todos los archivos .mkv contenidos en el tema.
func (tn *TopicNode) Readdir(ctx context.Context) (gofuse.DirStream, syscall.Errno) {
	files := tn.metaStore.GetFilesForTopic(tn.topic.ID)
	slog.Debug("Listado FUSE de archivos del tema", "topic_id", tn.topic.ID, "topic", tn.topic.Title, "entries", len(files))
	entries := make([]fuse.DirEntry, 0, len(files))

	for _, f := range files {
		entries = append(entries, fuse.DirEntry{
			Mode: fuse.S_IFREG,
			Name: f.FileName,
			Ino:  uint64(f.ID),
		})
	}

	return gofuse.NewListDirStream(entries), 0
}

// Lookup busca un archivo .mkv por su nombre dentro del tema.
func (tn *TopicNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*gofuse.Inode, syscall.Errno) {
	slog.Debug("Búsqueda FUSE de archivo", "topic_id", tn.topic.ID, "topic", tn.topic.Title, "name", name)
	fileItem, ok := tn.metaStore.GetFileByNameInTopic(tn.topic.ID, name)
	if !ok {
		slog.Debug("Archivo no encontrado en tema", "topic_id", tn.topic.ID, "name", name)
		return nil, syscall.ENOENT
	}

	out.Mode = fuse.S_IFREG | 0444
	out.Size = uint64(fileItem.FileSize)
	out.Ino = uint64(fileItem.ID)
	out.SetTimes(&fileItem.Date, &fileItem.Date, nil)

	fileNode := &FileNode{
		file:                fileItem,
		chunkSize:           tn.chunkSize,
		prefetchChunks:      tn.prefetchChunks,
		chunkCache:          tn.chunkCache,
		fetcher:             tn.fetcher,
		prefetchParallelism: tn.prefetchParallelism,
	}

	ch := tn.NewInode(ctx, fileNode, gofuse.StableAttr{
		Mode: fuse.S_IFREG,
		Ino:  uint64(fileItem.ID),
	})

	return ch, 0
}

// FileNode representa un archivo multimedia virtual respaldado por Telegram.
type FileNode struct {
	gofuse.Inode
	file                *model.FileItem
	chunkSize           int
	prefetchChunks      int
	chunkCache          *cache.MemoryChunkCache
	fetcher             stream.ChunkFetcherFunc
	prefetchParallelism func() int

	readerMu sync.Mutex
	reader   *stream.FileReader
}

var _ = (gofuse.NodeOpener)((*FileNode)(nil))
var _ = (gofuse.NodeGetattrer)((*FileNode)(nil))

// Getattr reporta tamaño y permisos para stat y ffprobe de Plex.
func (fn *FileNode) Getattr(ctx context.Context, fh gofuse.FileHandle, out *fuse.AttrOut) syscall.Errno {
	slog.Debug("Consulta de atributos FUSE", "file_name", fn.file.FileName, "file_id", fn.file.ID, "size", fn.file.FileSize)
	out.Mode = fuse.S_IFREG | 0444
	out.Size = uint64(fn.file.FileSize)
	out.Ino = uint64(fn.file.ID)
	out.SetTimes(&fn.file.Date, &fn.file.Date, nil)
	return 0
}

// Open prepara el descriptor de lectura para el archivo.
func (fn *FileNode) Open(ctx context.Context, flags uint32) (gofuse.FileHandle, uint32, syscall.Errno) {
	slog.Debug("Apertura de archivo FUSE", "file_name", fn.file.FileName, "file_id", fn.file.ID, "flags", flags)
	fn.readerMu.Lock()
	if fn.reader == nil {
		fn.reader = stream.NewFileReader(
			fn.file,
			fn.chunkSize,
			fn.prefetchChunks,
			fn.chunkCache,
			fn.fetcher,
			fn.prefetchParallelism,
		)
	}
	fn.readerMu.Unlock()

	return &FileHandle{reader: fn.reader}, fuse.FOPEN_KEEP_CACHE, 0
}

// FileHandle maneja las llamadas de lectura Read() desde el kernel de Linux.
type FileHandle struct {
	reader *stream.FileReader
}

var _ = (gofuse.FileReader)((*FileHandle)(nil))

// Read satisface gofuse.FileReader delegando en FileReader.ReadAtContext.
//
// El contexto de la petición FUSE se propaga hasta la descarga: si el kernel
// interrumpe la lectura (p. ej. Plex cierra el fichero o salta a otra posición)
// se abandona la espera y se responde EINTR en lugar de bloquear un worker.
//
// Un pánico dentro de un handler FUSE no se recupera por sí solo y tumbaría el
// proceso entero, dejando además el montaje huérfano. Se recupera en este borde,
// se registra con su stack (para no ocultar el defecto) y se responde EIO.
func (fh *FileHandle) Read(ctx context.Context, dest []byte, off int64) (result fuse.ReadResult, errno syscall.Errno) {
	started := time.Now()
	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Error("Pánico recuperado en lectura FUSE", "offset", off, "requested_bytes", len(dest), "panic", recovered, "stack", string(debug.Stack()))
			result, errno = nil, syscall.EIO
		}
	}()
	slog.Debug("Petición de lectura FUSE", "offset", off, "requested_bytes", len(dest))
	n, err := fh.reader.ReadAtContext(ctx, dest, off)
	if err != nil && n == 0 {
		if errors.Is(err, floodwait.ErrExceeded) {
			// Es lo que Plex verá como error de lectura: se registra siempre.
			slog.Warn("Lectura FUSE fallida por FLOOD_WAIT de Telegram; se responde EIO", "offset", off, "requested_bytes", len(dest), "duration", time.Since(started), "err", err)
		} else {
			slog.Debug("Lectura FUSE fallida", "offset", off, "requested_bytes", len(dest), "duration", time.Since(started), "err", err)
		}
		return nil, readErrno(err)
	}
	slog.Debug("Lectura FUSE completada", "offset", off, "requested_bytes", len(dest), "read_bytes", n, "duration", time.Since(started), "err", err)
	return fuse.ReadResultData(dest[:n]), 0
}

// readErrno traduce un error de lectura al errno que verá la aplicación.
//
// Una lectura fallida nunca devuelve ENOENT: el fichero sigue existiendo (su
// listado sale de la caché de metadatos) y un ENOENT haría que Plex lo
// retirase de la biblioteca. Tampoco EAGAIN, que muchas aplicaciones no tratan
// como "reintentar" en ficheros normales. Un FLOOD_WAIT que supera el tope es
// un EIO: Plex marca el análisis o la reproducción como fallidos, y reanalizar
// el elemento más tarde lo corrige.
func readErrno(err error) syscall.Errno {
	if errors.Is(err, context.Canceled) {
		return syscall.EINTR
	}
	return syscall.EIO
}

// Mount inicia el sistema de archivos FUSE en mountPoint.
func Mount(
	mountPoint string,
	rootNode *RootNode,
	fileUID uint32,
	fileGID uint32,
) (*fuse.Server, error) {
	_ = os.MkdirAll(mountPoint, 0755)

	sec := time.Second
	opts := &gofuse.Options{
		MountOptions: fuse.MountOptions{
			AllowOther: true, // Requerido para compartir FUSE con otros contenedores (Plex)
			FsName:     "sgmount",
			Name:       "sgmount",
			Debug:      false,
		},
		UID:          fileUID,
		GID:          fileGID,
		EntryTimeout: &sec,
		AttrTimeout:  &sec,
	}

	server, err := gofuse.Mount(mountPoint, rootNode, opts)
	if err != nil {
		return nil, err
	}

	slog.Info("Sistema de archivos FUSE montado exitosamente", "mount_point", mountPoint)
	return server, nil
}
