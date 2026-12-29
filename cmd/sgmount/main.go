package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/config"
	fusefs "github.com/rapejim/sgmount/internal/fuse"
	"github.com/rapejim/sgmount/internal/logging"
	"github.com/rapejim/sgmount/internal/runtimeenv"
	"github.com/rapejim/sgmount/internal/stream"
	"github.com/rapejim/sgmount/internal/telegram"
)

// version es la versión de sgmount. Se fija al compilar con
// -ldflags "-X main.version=..." (imagen y binarios de cada release).
var version = "dev"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			os.Exit(healthcheck())
		case "resync":
			os.Exit(resync())
		case "version", "-version", "--version":
			fmt.Println(version)
			return
		}
	}
	// Como PID 1 del contenedor, sgmount se lanza a sí mismo como proceso hijo
	// y vigila que el montaje no quede colgado si el hijo cae.
	if code, supervised := superviseIfInit(); supervised {
		os.Exit(code)
	}

	// 1. Cargar Configuración desde Entorno
	cfg, err := config.LoadFromEnv()
	if err != nil {
		slog.Error("Fallo crítico cargando configuración", "err", err)
		os.Exit(1)
	}

	// 2. Configurar Logger Estructurado
	slog.SetDefault(logging.New(os.Stdout, logging.Level(cfg.DebugLogs, cfg.VerboseLogs)))
	slog.Info("Iniciando sgmount (Telegram Supergroup FUSE Mount)...", "version", version, "debug_logs", cfg.DebugLogs, "verbose_logs", cfg.VerboseLogs)
	// Los secretos ya están en cfg: se quitan del entorno para que no los
	// hereden procesos hijos como fusermount.
	config.ScrubSecretEnv()
	for _, warning := range cfg.Warnings {
		slog.Warn("Aviso de configuración", "detalle", warning)
	}
	// Límite blando de memoria de Go alineado con el del contenedor.
	if soft := runtimeenv.ApplyMemoryLimit(); soft > 0 {
		slog.Info("Límite de memoria de Go ajustado al del contenedor", "gomemlimit_mib", soft>>20)
	}

	// Un montaje colgado de una ejecución anterior (caída, kill -9) haría
	// fallar el arranque con "transport endpoint is not connected".
	if _, err := fusefs.RecoverStale(cfg.MountPath); err != nil {
		slog.Error("No se pudo recuperar el punto de montaje colgado", "mount_path", cfg.MountPath, "err", err)
		os.Exit(1)
	}

	// El contenedor no corre como root: sin permiso de escritura en
	// estas carpetas, fusermount no puede montar y la caché no se guarda.
	// Mejor fallar al arrancar con la orden chown que hay que ejecutar.
	// Con la carpeta padre enlazada (MOUNT_PATH por defecto, /mnt/host/media),
	// la subcarpeta del montaje puede no existir aún: se crea.
	if err := os.MkdirAll(cfg.MountPath, 0o750); err != nil && !os.IsPermission(err) {
		slog.Warn("No se pudo crear la carpeta del montaje", "mount_path", cfg.MountPath, "err", err)
	}
	for _, dir := range []struct{ what, path string }{
		{"caché", cfg.CacheDir},
		{"montaje", cfg.MountPath},
	} {
		if err := runtimeenv.CheckWritableDir(dir.what, dir.path); err != nil {
			slog.Error("Permisos insuficientes", "err", err)
			os.Exit(1)
		}
	}

	// 3. Inicializar Almacén de Metadatos y Caché LRU de Chunks
	metaStore := cache.NewMetadataStore(cfg.CacheDir)
	if cfg.SplitArchivesEnabled() {
		slog.Info("Los zips partidos (.zip.001, .zip.002...) sin comprimir se mostrarán como los ficheros de su interior")
		metaStore.PublishArchiveEntries(cfg.IsArchiveEntryIncluded)
	}
	if err := metaStore.LoadFromDisk(); err != nil {
		slog.Warn("No se pudo cargar la caché de metadatos previa", "err", err)
	}
	cachedTopics := len(metaStore.GetTopics())
	cachedRootFiles := len(metaStore.GetFilesAtRoot())
	chunkCache := cache.NewMemoryChunkCache(cfg.CacheSizeMB)
	movieMode := cfg.ContentType == "movies"
	if movieMode && cachedRootFiles > 0 {
		slog.Info("Se reutilizarán los metadatos locales al iniciar", "ficheros_en_raiz", cachedRootFiles)
	} else if cachedTopics > 0 {
		slog.Info("Se reutilizarán los metadatos locales al iniciar", "temas_con_contenido", cachedTopics)
	} else if movieMode {
		slog.Info("No hay archivos en caché; el montaje se actualizará al completar la primera sincronización")
	} else {
		slog.Info("No hay temas en caché; el montaje se actualizará al completar la primera sincronización")
	}

	// Montar antes de conectar y sincronizar con Telegram. Si hay caché, FUSE
	// sirve ese estado mientras la actualización de red se ejecuta en segundo plano.
	tgClient := telegram.NewClient(cfg)
	rootNode := fusefs.NewRootNode(
		metaStore,
		chunkCache,
		cfg.ChunkSize,
		cfg.PrefetchChunks,
		tgClient.FetchChunk,
		movieMode,
		tgClient.PrefetchParallelism,
	)
	rootNode.SetModes(fusefs.Modes{File: cfg.FileMode, Dir: cfg.DirMode})
	downloadLimiter := stream.NewLimiter(cfg.MaxDownloads)
	rootNode.SetLimiter(downloadLimiter)
	slog.Info("Límites de descarga", "max_descargas_simultaneas", cfg.MaxDownloads, "precarga_max_chunks", cfg.PrefetchChunks)
	slog.Info("Permisos del montaje", "uid", cfg.FileUID, "gid", cfg.FileGID,
		"file_mode", fmt.Sprintf("%#o", cfg.FileMode), "dir_mode", fmt.Sprintf("%#o", cfg.DirMode))
	server, err := fusefs.Mount(cfg.MountPath, rootNode, cfg.FileUID, cfg.FileGID)
	if err != nil {
		slog.Error("Fallo al montar FUSE", "mount_path", cfg.MountPath, "err", err)
		os.Exit(1)
	}
	defer func() {
		slog.Info("Desmontando FUSE...")
		fusefs.Unmount(server, cfg.MountPath)
	}()

	// 4. Inicializar Cliente Telegram MTProto
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Resumen periódico de descargas, solo si hubo actividad.
	go downloadLimiter.LogStats(ctx, downloadStatsInterval)

	// Manejo de señales de terminación para desmontaje limpio
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	// Iniciar conexión Telegram en una goroutine. La readiness la publica el propio
	// cliente (Client.WaitReady), la misma que usan las lecturas FUSE.
	go func() {
		err := tgClient.Start(ctx, func(clientCtx context.Context) error {
			<-clientCtx.Done()
			return nil
		})
		if err != nil && ctx.Err() == nil {
			slog.Error("Error en conexión MTProto de Telegram", "err", err)
			cancel()
		}
	}()

	slog.Info("Esperando conexión y autenticación con Telegram...")
	readyResult := make(chan error, 1)
	go func() { readyResult <- tgClient.WaitReady(ctx) }()
	select {
	case err := <-readyResult:
		if err != nil {
			// Cubre el fallo de arranque, el tiempo de espera agotado y la cancelación del contexto.
			slog.Error("Telegram no llegó a estar listo", "err", err)
			return
		}
		slog.Info("Conexión con Telegram lista")
	case <-sigChan:
		slog.Info("Interrupción recibida antes de conectar")
		return
	}

	// 5. Sincronización inicial y polling en segundo plano. El montaje ya está
	// disponible, por lo que los datos de caché no esperan a este trabajo.
	library := newLibrarySync(tgClient, metaStore, cfg)
	stopControl := serveControl(library.requestFull)
	defer stopControl()
	var syncWG sync.WaitGroup
	syncWG.Add(1)
	go func() {
		defer syncWG.Done()
		library.run(ctx, cfg.PollInterval)
	}()

	slog.Info("sgmount en funcionamiento. Presione Ctrl+C o envíe SIGTERM para detener.")

	// Esperar señal de terminación o error
	select {
	case sig := <-sigChan:
		slog.Info("Señal recibida, cerrando limpiamente...", "signal", sig.String())
	case <-ctx.Done():
		slog.Info("Contexto finalizado")
	}

	cancel()
	syncWG.Wait()

	// Guardar estado final de metadatos a disco
	_ = metaStore.SaveToDisk()
	slog.Info("sgmount finalizado correctamente.")
}

// downloadStatsInterval es cada cuánto se registra el resumen de descargas.
const downloadStatsInterval = 15 * time.Minute
