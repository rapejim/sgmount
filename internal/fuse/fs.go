package fuse

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	gofuse "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/floodwait"
	"github.com/rapejim/sgmount/internal/logging"
	"github.com/rapejim/sgmount/internal/model"
	"github.com/rapejim/sgmount/internal/stream"
)

// RootNode representa la raíz del sistema de archivos FUSE (MOUNT_PATH).
type RootNode struct {
	gofuse.Inode
	metaStore           *cache.MetadataStore
	chunkCache          *cache.MemoryChunkCache
	chunkSize           int
	prefetchChunks      int
	fetcher             stream.ChunkFetcherFunc
	prefetchParallelism func(*model.FileItem) int
	movieMode           bool
	modes               Modes
	limiter             *stream.Limiter
}

// Modes son los permisos de los ficheros y carpetas del montaje. Con
// default_permissions el kernel los aplica junto con PUID/PGID.
type Modes struct {
	File uint32
	Dir  uint32
}

// DefaultModes deja leer solo al propietario y al grupo.
var DefaultModes = Modes{File: 0440, Dir: 0550}

// SetLimiter fija el límite global de descargas de chunks. Debe
// llamarse antes de montar.
func (r *RootNode) SetLimiter(l *stream.Limiter) { r.limiter = l }

// SetModes fija los permisos que publicará el montaje. Debe llamarse antes de
// montar.
func (r *RootNode) SetModes(m Modes) { r.modes = m }

// NewRootNode crea la raíz del sistema de archivos.
func NewRootNode(
	metaStore *cache.MetadataStore,
	chunkCache *cache.MemoryChunkCache,
	chunkSize int,
	prefetchChunks int,
	fetcher stream.ChunkFetcherFunc,
	movieMode bool,
	parallelism ...func(*model.FileItem) int,
) *RootNode {
	var getParallelism func(*model.FileItem) int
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
		modes:               DefaultModes,
	}
}

var _ = (gofuse.NodeGetattrer)((*RootNode)(nil))

// Getattr publica los permisos de la raíz del montaje. Su propietario es el
// usuario del proceso y no PUID: go-fuse abre un fichero en la raíz al montar
// (WaitMount) y, con default_permissions, el proceso necesita poder entrar en
// ella aunque PUID sea otro usuario (p. ej. sgmount 99 y Plex 1001). El grupo
// sigue siendo PGID, así que nadie más gana acceso.
func (r *RootNode) Getattr(ctx context.Context, fh gofuse.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode = fuse.S_IFDIR | r.modes.Dir
	out.Uid = uint32(os.Getuid())
	return 0
}

var _ = (gofuse.NodeReaddirer)((*RootNode)(nil))
var _ = (gofuse.NodeLookuper)((*RootNode)(nil))

// Readdir lista todos los temas como carpetas en el directorio raíz y, en modo
// movies, también las películas sueltas.
//
// Los nombres salen del índice de nombres visibles del MetadataStore: saneados
// y únicos en el directorio, los mismos que acepta Lookup.
func (r *RootNode) Readdir(ctx context.Context) (gofuse.DirStream, syscall.Errno) {
	topics := r.metaStore.TopicEntries()
	var files []cache.FileEntry
	if r.movieMode {
		files = r.metaStore.RootFileEntries()
		slog.Debug("Listado FUSE de la raíz plana", "entries", len(files)+len(topics))
	} else {
		slog.Debug("Listado FUSE de temas", "entries", len(topics))
	}
	entries := make([]fuse.DirEntry, 0, len(files)+len(topics))
	for _, file := range files {
		entries = append(entries, fuse.DirEntry{Mode: fuse.S_IFREG, Name: file.Name, Ino: uint64(file.File.ID)})
	}
	for _, t := range topics {
		entries = append(entries, fuse.DirEntry{
			Mode: fuse.S_IFDIR,
			Name: t.Name,
			Ino:  uint64(t.Topic.ID + 1000),
		})
	}

	return gofuse.NewListDirStream(entries), 0
}

// Lookup busca una carpeta de tema (o, en modo movies, una película suelta)
// por su nombre visible.
func (r *RootNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*gofuse.Inode, syscall.Errno) {
	logging.Verbose("Búsqueda FUSE en la raíz", "name", name, "content_type", map[bool]string{true: "movies", false: "shows"}[r.movieMode])
	if r.movieMode {
		if file, ok := r.metaStore.LookupRootFile(name); ok {
			logging.Verbose("Archivo encontrado en raíz plana", "name", name, "file_id", file.ID)
			return r.newFileInode(ctx, file, out)
		}
	}

	topic, ok := r.metaStore.GetTopicByName(name)
	if !ok {
		logging.Verbose("Tema no encontrado en caché FUSE", "name", name)
		return nil, syscall.ENOENT
	}

	out.Mode = fuse.S_IFDIR | r.modes.Dir
	out.Ino = uint64(topic.ID + 1000)

	topicNode := &TopicNode{
		topic:               topic,
		metaStore:           r.metaStore,
		chunkCache:          r.chunkCache,
		chunkSize:           r.chunkSize,
		prefetchChunks:      r.prefetchChunks,
		fetcher:             r.fetcher,
		prefetchParallelism: r.prefetchParallelism,
		modes:               r.modes,
		limiter:             r.limiter,
	}

	ch := r.NewInode(ctx, topicNode, gofuse.StableAttr{
		Mode: fuse.S_IFDIR,
		Ino:  uint64(topic.ID + 1000),
	})

	return ch, 0
}

func (r *RootNode) newFileInode(ctx context.Context, file *model.FileItem, out *fuse.EntryOut) (*gofuse.Inode, syscall.Errno) {
	out.Mode = fuse.S_IFREG | r.modes.File
	out.Size = uint64(file.FileSize)
	out.Ino = uint64(file.ID)
	out.SetTimes(&file.Date, &file.Date, nil)
	fileNode := r.newFileNode(file)
	return r.NewInode(ctx, fileNode, gofuse.StableAttr{Mode: fuse.S_IFREG, Ino: uint64(file.ID)}), 0
}

func (r *RootNode) newFileNode(file *model.FileItem) *FileNode {
	return &FileNode{
		file: file, metaStore: r.metaStore, chunkSize: r.chunkSize, prefetchChunks: r.prefetchChunks,
		chunkCache: r.chunkCache, fetcher: r.fetcher, prefetchParallelism: r.prefetchParallelism,
		modes: r.modes, limiter: r.limiter,
	}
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
	prefetchParallelism func(*model.FileItem) int
	modes               Modes
	limiter             *stream.Limiter
}

var _ = (gofuse.NodeReaddirer)((*TopicNode)(nil))
var _ = (gofuse.NodeGetattrer)((*TopicNode)(nil))

// Getattr publica los permisos de la carpeta del tema.
func (tn *TopicNode) Getattr(ctx context.Context, fh gofuse.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode = fuse.S_IFDIR | tn.modes.Dir
	out.Ino = uint64(tn.topic.ID + 1000)
	return 0
}

var _ = (gofuse.NodeLookuper)((*TopicNode)(nil))

// Readdir lista los archivos del tema con su nombre visible (saneado y único).
func (tn *TopicNode) Readdir(ctx context.Context) (gofuse.DirStream, syscall.Errno) {
	files := tn.metaStore.TopicFileEntries(tn.topic.ID)
	slog.Debug("Listado FUSE de archivos del tema", "topic_id", tn.topic.ID, "topic", tn.topic.Title, "entries", len(files))
	entries := make([]fuse.DirEntry, 0, len(files))

	for _, f := range files {
		entries = append(entries, fuse.DirEntry{
			Mode: fuse.S_IFREG,
			Name: f.Name,
			Ino:  uint64(f.File.ID),
		})
	}

	return gofuse.NewListDirStream(entries), 0
}

// Lookup busca un archivo del tema por su nombre visible.
func (tn *TopicNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*gofuse.Inode, syscall.Errno) {
	logging.Verbose("Búsqueda FUSE de archivo", "topic_id", tn.topic.ID, "topic", tn.topic.Title, "name", name)
	fileItem, ok := tn.metaStore.GetFileByNameInTopic(tn.topic.ID, name)
	if !ok {
		logging.Verbose("Archivo no encontrado en tema", "topic_id", tn.topic.ID, "name", name)
		return nil, syscall.ENOENT
	}

	out.Mode = fuse.S_IFREG | tn.modes.File
	out.Size = uint64(fileItem.FileSize)
	out.Ino = uint64(fileItem.ID)
	out.SetTimes(&fileItem.Date, &fileItem.Date, nil)

	fileNode := &FileNode{
		file:                fileItem,
		metaStore:           tn.metaStore,
		chunkSize:           tn.chunkSize,
		prefetchChunks:      tn.prefetchChunks,
		chunkCache:          tn.chunkCache,
		fetcher:             tn.fetcher,
		prefetchParallelism: tn.prefetchParallelism,
		modes:               tn.modes,
		limiter:             tn.limiter,
	}

	ch := tn.NewInode(ctx, fileNode, gofuse.StableAttr{
		Mode: fuse.S_IFREG,
		Ino:  uint64(fileItem.ID),
	})

	return ch, 0
}

// FileNode representa un archivo multimedia virtual respaldado por Telegram.
//
// go-fuse conserva el mismo nodo mientras el kernel recuerde el inodo, aunque
// Lookup cree otro. Entretanto el documento puede pasar a otro mensaje, y los
// datos del anterior dejan de servir para descargarlo: por eso cada apertura
// consulta en metaStore los vigentes.
type FileNode struct {
	gofuse.Inode
	metaStore           *cache.MetadataStore
	chunkSize           int
	prefetchChunks      int
	chunkCache          *cache.MemoryChunkCache
	fetcher             stream.ChunkFetcherFunc
	prefetchParallelism func(*model.FileItem) int
	modes               Modes
	limiter             *stream.Limiter

	mu     sync.Mutex // protege file y reader
	file   *model.FileItem
	reader fileReader // lee file; nil hasta la primera apertura
}

// currentLocked devuelve los datos vigentes del fichero. Si ya no se publica,
// conserva los últimos conocidos. Se llama con mu tomado.
func (fn *FileNode) currentLocked() *model.FileItem {
	if file, ok := fn.metaStore.PublishedFile(fn.file.ID); ok && file != fn.file {
		// Los descriptores abiertos siguen con su lector; la caché de chunks es
		// común, así que el nuevo no repite descargas.
		fn.file = file
		fn.reader = nil
	}
	return fn.file
}

var _ = (gofuse.NodeOpener)((*FileNode)(nil))
var _ = (gofuse.NodeGetattrer)((*FileNode)(nil))

// Getattr reporta tamaño y permisos para stat y ffprobe de Plex.
func (fn *FileNode) Getattr(ctx context.Context, fh gofuse.FileHandle, out *fuse.AttrOut) syscall.Errno {
	fn.mu.Lock()
	file := fn.currentLocked()
	fn.mu.Unlock()
	logging.Verbose("Consulta de atributos FUSE", "file_name", file.FileName, "file_id", file.ID, "size", file.FileSize)
	out.Mode = fuse.S_IFREG | fn.modes.File
	out.Size = uint64(file.FileSize)
	out.Ino = uint64(file.ID)
	out.SetTimes(&file.Date, &file.Date, nil)
	return 0
}

// Open prepara el descriptor de lectura para el archivo.
func (fn *FileNode) Open(ctx context.Context, flags uint32) (gofuse.FileHandle, uint32, syscall.Errno) {
	fn.mu.Lock()
	file := fn.currentLocked()
	if fn.reader == nil {
		fn.reader = fn.newReader(file)
	}
	reader := fn.reader
	fn.mu.Unlock()
	slog.Debug("Apertura de archivo FUSE", "file_name", file.FileName, "file_id", file.ID, "flags", flags)

	return &FileHandle{reader: reader, access: &stream.Access{}}, fuse.FOPEN_KEEP_CACHE, 0
}

// fileReader es lo que necesita FileHandle: un FileReader o, para el interior de
// un archivo partido, un ExtentReader.
type fileReader interface {
	ReadAtAccess(ctx context.Context, p []byte, offset int64, acc *stream.Access) (int, error)
}

func (fn *FileNode) newReader(file *model.FileItem) fileReader {
	if len(file.Extents) == 0 {
		return fn.newFileReader(file)
	}
	reader := stream.NewExtentReader(fn.chunkSize, fn.prefetchChunks)
	for _, ext := range file.Extents {
		reader.Add(fn.newFileReader(ext.File), ext.Offset, ext.Length)
	}
	return reader
}

func (fn *FileNode) newFileReader(file *model.FileItem) *stream.FileReader {
	reader := stream.NewFileReader(file, fn.chunkSize, fn.prefetchChunks, fn.chunkCache, fn.fetcher, fn.fileParallelism(file))
	reader.SetLimiter(fn.limiter)
	return reader
}

// fileParallelism adapta prefetchParallelism, que depende del fichero (bots
// con copia de este fichero), a la firma que espera stream.
func (fn *FileNode) fileParallelism(file *model.FileItem) func() int {
	if fn.prefetchParallelism == nil {
		return nil
	}
	return func() int { return fn.prefetchParallelism(file) }
}

// FileHandle maneja las llamadas de lectura Read() desde el kernel de Linux.
type FileHandle struct {
	reader fileReader
	access *stream.Access // patrón de acceso de este descriptor
}

var _ = (gofuse.FileReader)((*FileHandle)(nil))

// Read satisface gofuse.FileReader delegando en fileReader.ReadAtAccess.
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
	logging.Verbose("Petición de lectura FUSE", "offset", off, "requested_bytes", len(dest))
	n, err := fh.reader.ReadAtAccess(ctx, dest, off, fh.access)
	if err != nil && n == 0 {
		if errors.Is(err, floodwait.ErrExceeded) {
			// Es lo que Plex verá como error de lectura: se registra siempre.
			slog.Warn("Lectura FUSE fallida por FLOOD_WAIT de Telegram; se responde EIO", "offset", off, "requested_bytes", len(dest), "duration", time.Since(started), "err", err)
		} else {
			slog.Debug("Lectura FUSE fallida", "offset", off, "requested_bytes", len(dest), "duration", time.Since(started), "err", err)
		}
		return nil, readErrno(err)
	}
	logging.Verbose("Lectura FUSE completada", "offset", off, "requested_bytes", len(dest), "read_bytes", n, "duration", time.Since(started), "err", err)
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
	// El montaje FUSE tapa este directorio y aplica sus propios permisos; 0755
	// solo afecta al directorio vacío cuando no está montado.
	if err := os.MkdirAll(mountPoint, 0755); err != nil { // #nosec G301 -- ver arriba
		return nil, fmt.Errorf("no se pudo crear el punto de montaje %s: %w", mountPoint, err)
	}

	sec := time.Second
	opts := &gofuse.Options{
		MountOptions: fuse.MountOptions{
			AllowOther: true, // Requerido para compartir FUSE con otros contenedores (Plex)
			// El kernel aplica propietario (PUID/PGID) y modos: sin esta opción
			// cualquier usuario del host podría leer el montaje.
			Options: []string{"default_permissions"},
			FsName:  "sgmount",
			Name:    "sgmount",
			Debug:   false,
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
