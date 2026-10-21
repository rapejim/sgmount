package fuse

import (
	"context"
	"log/slog"
	"os"
	"sync"
	"syscall"
	"time"

	gofuse "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/model"
	"github.com/rapejim/sgmount/internal/stream"
)

// RootNode representa la raíz del sistema de archivos FUSE (/mnt/telegram).
type RootNode struct {
	gofuse.Inode
	metaStore      *cache.MetadataStore
	chunkCache     *cache.MemoryChunkCache
	chunkSize      int
	prefetchChunks int
	fetcher        stream.ChunkFetcherFunc
}

// NewRootNode crea la raíz del sistema de archivos.
func NewRootNode(
	metaStore *cache.MetadataStore,
	chunkCache *cache.MemoryChunkCache,
	chunkSize int,
	prefetchChunks int,
	fetcher stream.ChunkFetcherFunc,
) *RootNode {
	return &RootNode{
		metaStore:      metaStore,
		chunkCache:     chunkCache,
		chunkSize:      chunkSize,
		prefetchChunks: prefetchChunks,
		fetcher:        fetcher,
	}
}

var _ = (gofuse.NodeReaddirer)((*RootNode)(nil))
var _ = (gofuse.NodeLookuper)((*RootNode)(nil))

// Readdir lista todos los temas como carpetas en el directorio raíz.
func (r *RootNode) Readdir(ctx context.Context) (gofuse.DirStream, syscall.Errno) {
	topics := r.metaStore.GetTopics()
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
	topic, ok := r.metaStore.GetTopicByName(name)
	if !ok {
		return nil, syscall.ENOENT
	}

	out.Mode = fuse.S_IFDIR | 0755
	out.Ino = uint64(topic.ID + 1000)

	topicNode := &TopicNode{
		topic:          topic,
		metaStore:      r.metaStore,
		chunkCache:     r.chunkCache,
		chunkSize:      r.chunkSize,
		prefetchChunks: r.prefetchChunks,
		fetcher:        r.fetcher,
	}

	ch := r.NewInode(ctx, topicNode, gofuse.StableAttr{
		Mode: fuse.S_IFDIR,
		Ino:  uint64(topic.ID + 1000),
	})

	return ch, 0
}

// TopicNode representa una carpeta de tema de foro en Telegram.
type TopicNode struct {
	gofuse.Inode
	topic          *model.Topic
	metaStore      *cache.MetadataStore
	chunkCache     *cache.MemoryChunkCache
	chunkSize      int
	prefetchChunks int
	fetcher        stream.ChunkFetcherFunc
}

var _ = (gofuse.NodeReaddirer)((*TopicNode)(nil))
var _ = (gofuse.NodeLookuper)((*TopicNode)(nil))

// Readdir lista todos los archivos .mkv contenidos en el tema.
func (tn *TopicNode) Readdir(ctx context.Context) (gofuse.DirStream, syscall.Errno) {
	files := tn.metaStore.GetFilesForTopic(tn.topic.ID)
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
	fileItem, ok := tn.metaStore.GetFileByNameInTopic(tn.topic.ID, name)
	if !ok {
		return nil, syscall.ENOENT
	}

	out.Mode = fuse.S_IFREG | 0444
	out.Size = uint64(fileItem.FileSize)
	out.Ino = uint64(fileItem.ID)
	out.SetTimes(&fileItem.Date, &fileItem.Date, nil)

	fileNode := &FileNode{
		file:           fileItem,
		chunkSize:      tn.chunkSize,
		prefetchChunks: tn.prefetchChunks,
		chunkCache:     tn.chunkCache,
		fetcher:        tn.fetcher,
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
	file           *model.FileItem
	chunkSize      int
	prefetchChunks int
	chunkCache     *cache.MemoryChunkCache
	fetcher        stream.ChunkFetcherFunc

	readerMu sync.Mutex
	reader   *stream.FileReader
}

var _ = (gofuse.NodeOpener)((*FileNode)(nil))
var _ = (gofuse.NodeGetattrer)((*FileNode)(nil))

// Getattr reporta tamaño y permisos para stat y ffprobe de Plex.
func (fn *FileNode) Getattr(ctx context.Context, fh gofuse.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode = fuse.S_IFREG | 0444
	out.Size = uint64(fn.file.FileSize)
	out.Ino = uint64(fn.file.ID)
	out.SetTimes(&fn.file.Date, &fn.file.Date, nil)
	return 0
}

// Open prepara el descriptor de lectura para el archivo.
func (fn *FileNode) Open(ctx context.Context, flags uint32) (gofuse.FileHandle, uint32, syscall.Errno) {
	fn.readerMu.Lock()
	if fn.reader == nil {
		fn.reader = stream.NewFileReader(
			fn.file,
			fn.chunkSize,
			fn.prefetchChunks,
			fn.chunkCache,
			fn.fetcher,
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

// Read satisface gofuse.FileReader delegando en FileReader.ReadAt.
func (fh *FileHandle) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	n, err := fh.reader.ReadAt(dest, off)
	if err != nil && n == 0 {
		return nil, syscall.EIO
	}
	return fuse.ReadResultData(dest[:n]), 0
}

// Mount inicia el sistema de archivos FUSE en mountPoint.
func Mount(
	mountPoint string,
	rootNode *RootNode,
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
