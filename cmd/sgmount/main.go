package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/config"
	fusefs "github.com/rapejim/sgmount/internal/fuse"
	"github.com/rapejim/sgmount/internal/model"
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
	logLevel := slog.LevelInfo
	if cfg.DebugLogs {
		logLevel = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))
	slog.SetDefault(logger)
	slog.Info("Iniciando sgmount (Telegram Supergroup FUSE Mount)...", "version", version, "debug_logs", cfg.DebugLogs)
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
	var syncWG sync.WaitGroup
	syncWG.Add(1)
	go func() {
		defer syncWG.Done()
		slog.Info("Ejecutando sincronización inicial de archivos...")
		if err := syncLibrary(ctx, tgClient, metaStore, cfg); err != nil && ctx.Err() == nil {
			slog.Warn("Error durante sincronización inicial", "err", err)
		}

		for {
			nextPoll := time.Now().Add(cfg.PollInterval)
			slog.Info("Próxima búsqueda de actualización programada", "at", nextPoll.Format(time.RFC3339))
			pollTimer := time.NewTimer(time.Until(nextPoll))
			select {
			case <-pollTimer.C:
				slog.Info("Ejecutando polling periódico de actualización...", "interval", cfg.PollInterval)
				if err := syncLibrary(ctx, tgClient, metaStore, cfg); err != nil {
					slog.Error("Error en sincronización periódica", "err", err)
				}
			case <-ctx.Done():
				if !pollTimer.Stop() {
					select {
					case <-pollTimer.C:
					default:
					}
				}
				return
			}
		}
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

func syncTelegramData(ctx context.Context, client *telegram.Client, store *cache.MetadataStore, contentType string) error {
	syncStarted := time.Now()
	extensions := client.IncludedExtensions()
	movieMode := contentType == "movies"
	slog.Debug("Comenzando sincronización de metadatos", "content_type", contentType, "extensions", extensions)
	if movieMode {
		topics, err := client.FetchTopics(ctx)
		if err != nil {
			return fmt.Errorf("fallo obteniendo temas: %w", err)
		}
		topicsByID := make(map[int]*model.Topic, len(topics))
		for _, topic := range topics {
			topicsByID[topic.ID] = topic
		}
		partFilesByTopic := make(map[int][]*model.FileItem)
		rootFiles := make([]*model.FileItem, 0)
		checkpoint, err := store.LoadSearchCheckpoint()
		if err != nil {
			slog.Warn("No se pudo leer el progreso de búsqueda; se iniciará un ciclo nuevo", "err", err)
		}
		cutoff := int(time.Now().Unix()) + 1
		if checkpoint == nil || checkpoint.Version != 2 || !checkpoint.FlatMode || checkpoint.ChatID != client.ChatID() || !sameExtensions(checkpoint.Extensions, extensions) {
			checkpoint = &cache.SearchCheckpoint{Version: 2, ChatID: client.ChatID(), FlatMode: true, StartedAt: time.Now().Unix(), Cutoff: int64(cutoff), Extensions: append([]string(nil), extensions...), Completed: make(map[string]bool), Files: make(map[string][]*model.FileItem)}
		} else {
			cutoff = int(checkpoint.Cutoff)
			if checkpoint.Completed == nil {
				checkpoint.Completed = make(map[string]bool)
			}
			if checkpoint.Files == nil {
				checkpoint.Files = make(map[string][]*model.FileItem)
			}
		}
		if checkpoint.StartDate == 0 {
			start, err := client.FindOldestDocumentDate(ctx)
			if err != nil {
				return err
			}
			checkpoint.StartDate = start
			if err := store.SaveSearchCheckpoint(checkpoint); err != nil {
				return err
			}
		}
		for _, extension := range extensions {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			err := client.SearchFilesInPlannedRanges(ctx, extension, checkpoint.StartDate, cutoff, func(from, to int) bool {
				return checkpoint.Completed[fmt.Sprintf("%s:%d:%d", extension, from, to)]
			}, func(rangeNumber, totalRanges, from, to int, files []*model.FileItem) error {
				key := fmt.Sprintf("%s:%d:%d", extension, from, to)
				for _, file := range files {
					if _, ok := topicsByID[file.TopicID]; !ok {
						file.TopicID = 0
					}
				}
				checkpoint.Files[extension] = appendUniqueFiles(checkpoint.Files[extension], files)
				checkpoint.Completed[key] = true
				all := flattenCheckpointFiles(checkpoint.Files)
				rootFiles, partFilesByTopic = classifyMovieFiles(all, topicsByID)
				// Lo ya publicado se conserva hasta completar la búsqueda: un zip
				// no se puede mostrar mientras solo se conocen algunas partes.
				store.MergeFlatFiles(rootFiles)
				store.MergeState(topics, partFilesByTopic)
				if err := store.SaveToDisk(); err != nil {
					return err
				}
				if err := store.SaveSearchCheckpoint(checkpoint); err != nil {
					return err
				}
				slog.Info("Rango de búsqueda guardado", "extension", extension, "rango", fmt.Sprintf("%d/%d", rangeNumber, totalRanges), "desde", time.Unix(int64(from), 0).UTC().Format("2006-01-02 15:04:05 UTC"), "hasta", time.Unix(int64(to), 0).UTC().Format("2006-01-02 15:04:05 UTC"), "duracion", formatRangeDuration(from, to), "files", len(files))
				return nil
			})
			if err != nil {
				return err
			}
			files := checkpoint.Files[extension]
			slog.Debug("Resultados de búsqueda por extensión", "extension", extension, "files", len(files))
			select {
			case <-time.After(600 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		files := flattenCheckpointFiles(checkpoint.Files)
		rootFiles, partFilesByTopic = classifyMovieFiles(files, topicsByID)
		store.SyncMovieFiles(topics, rootFiles, partFilesByTopic)
		slog.Info("Sincronización plana completada", "total_archivos", len(files), "duration", time.Since(syncStarted))
		if err := store.SaveToDisk(); err != nil {
			return err
		}
		if err := store.ClearSearchCheckpoint(); err != nil {
			slog.Warn("No se pudo borrar el progreso de búsqueda completada", "err", err)
		}
		slog.Debug("Caché de metadatos guardada", "total_duration", time.Since(syncStarted))
		return nil
	}

	topics, err := client.FetchTopics(ctx)
	if err != nil {
		return fmt.Errorf("fallo obteniendo temas: %w", err)
	}

	slog.Info("Temas descubiertos en Telegram", "total_candidatos", len(topics))
	slog.Debug("Temas disponibles para asociar archivos", "topic_ids", len(topics))

	topicsByID := make(map[int]*model.Topic, len(topics))
	for _, topic := range topics {
		topicsByID[topic.ID] = topic
	}
	topicFilesMap := make(map[int][]*model.FileItem)
	seenFiles := make(map[int64]map[int]bool)
	var totalFiles int
	slog.Info("Buscando mensajes con documentos por extensión", "extensiones", extensions)
	checkpoint, checkpointErr := store.LoadSearchCheckpoint()
	if checkpointErr != nil {
		slog.Warn("No se pudo leer el progreso de búsqueda; se iniciará un ciclo nuevo", "err", checkpointErr)
	}
	cutoff := int(time.Now().Unix()) + 1
	if checkpoint == nil || checkpoint.Version != 2 || checkpoint.FlatMode || checkpoint.ChatID != client.ChatID() || !sameExtensions(checkpoint.Extensions, extensions) {
		checkpoint = &cache.SearchCheckpoint{Version: 2, ChatID: client.ChatID(), StartedAt: time.Now().Unix(), Cutoff: int64(cutoff), Extensions: append([]string(nil), extensions...), Completed: make(map[string]bool), Files: make(map[string][]*model.FileItem)}
	} else {
		cutoff = int(checkpoint.Cutoff)
		if checkpoint.Completed == nil {
			checkpoint.Completed = make(map[string]bool)
		}
		if checkpoint.Files == nil {
			checkpoint.Files = make(map[string][]*model.FileItem)
		}
		slog.Info("Reanudando sincronización incompleta", "completed_ranges", len(checkpoint.Completed), "cutoff", cutoff)
	}
	if checkpoint.StartDate == 0 {
		start, err := client.FindOldestDocumentDate(ctx)
		if err != nil {
			return err
		}
		checkpoint.StartDate = start
		if err := store.SaveSearchCheckpoint(checkpoint); err != nil {
			return err
		}
	}

	for _, extension := range extensions {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		searchErr := client.SearchFilesInPlannedRanges(ctx, extension, checkpoint.StartDate, cutoff, func(from, to int) bool {
			return checkpoint.Completed[fmt.Sprintf("%s:%d:%d", extension, from, to)]
		}, func(rangeNumber, totalRanges, from, to int, files []*model.FileItem) error {
			key := fmt.Sprintf("%s:%d:%d", extension, from, to)
			checkpoint.Files[extension] = appendUniqueFiles(checkpoint.Files[extension], files)
			checkpoint.Completed[key] = true
			partialByTopic := make(map[int][]*model.FileItem)
			for _, file := range files {
				if _, ok := topicsByID[file.TopicID]; ok {
					partialByTopic[file.TopicID] = append(partialByTopic[file.TopicID], file)
				}
			}
			store.MergeState(topics, partialByTopic)
			if err := store.SaveToDisk(); err != nil {
				return err
			}
			if err := store.SaveSearchCheckpoint(checkpoint); err != nil {
				return err
			}
			slog.Info("Rango de búsqueda guardado", "extension", extension, "rango", fmt.Sprintf("%d/%d", rangeNumber, totalRanges), "desde", time.Unix(int64(from), 0).UTC().Format("2006-01-02 15:04:05 UTC"), "hasta", time.Unix(int64(to), 0).UTC().Format("2006-01-02 15:04:05 UTC"), "duracion", formatRangeDuration(from, to), "files", len(files))
			return nil
		})
		if searchErr != nil {
			return searchErr
		}
		files := checkpoint.Files[extension]
		slog.Debug("Resultados de búsqueda por extensión", "extension", extension, "files", len(files))
		for _, file := range files {
			if _, topicExists := topicsByID[file.TopicID]; !topicExists {
				slog.Debug("Mensaje encontrado sin tema incluido", "extension", extension, "topic_id", file.TopicID, "message_id", file.MessageID)
				continue
			}
			if seenFiles[file.ID] == nil {
				seenFiles[file.ID] = make(map[int]bool)
			}
			if seenFiles[file.ID][file.TopicID] {
				continue
			}
			seenFiles[file.ID][file.TopicID] = true
			topicFilesMap[file.TopicID] = append(topicFilesMap[file.TopicID], file)
			totalFiles++
		}
		// Pausa breve entre búsquedas para no saturar rate limits de Telegram.
		select {
		case <-time.After(600 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	validTopics := make([]*model.Topic, 0, len(topicFilesMap))
	for _, topic := range topics {
		if len(topicFilesMap[topic.ID]) > 0 {
			validTopics = append(validTopics, topic)
		}
	}
	// Actualización atómica: solo temas con al menos un archivo compatible
	store.SyncState(validTopics, topicFilesMap)
	slog.Info("Sincronización completada exitosamente", "temas_con_contenido", len(validTopics), "total_archivos", totalFiles, "duration", time.Since(syncStarted))
	if err := store.SaveToDisk(); err != nil {
		return fmt.Errorf("no se pudo guardar la caché de metadatos; se conserva el progreso para reintentar: %w", err)
	}
	slog.Debug("Caché de metadatos guardada", "total_duration", time.Since(syncStarted))
	if err := store.ClearSearchCheckpoint(); err != nil {
		slog.Warn("No se pudo borrar el progreso de búsqueda completada", "err", err)
	}
	return nil
}

// downloadStatsInterval es cada cuánto se registra el resumen de descargas.
const downloadStatsInterval = 15 * time.Minute

var moviePartSuffix = regexp.MustCompile(`(?i)(?:\s|[._-])(?:pt|part)\d+$`)

func classifyMovieFiles(files []*model.FileItem, topics map[int]*model.Topic) ([]*model.FileItem, map[int][]*model.FileItem) {
	root := make([]*model.FileItem, 0, len(files))
	parts := make(map[int][]*model.FileItem)
	for _, file := range files {
		name := file.FileName
		ext := filepath.Ext(name)
		base := strings.TrimSuffix(name, ext)
		if moviePartSuffix.MatchString(base) && topics[file.TopicID] != nil {
			parts[file.TopicID] = append(parts[file.TopicID], file)
		} else {
			root = append(root, file)
		}
	}
	return root, parts
}

func formatRangeDuration(from, to int) string {
	start := time.Unix(int64(from), 0).UTC()
	end := time.Unix(int64(to)+1, 0).UTC()
	if !end.After(start) {
		return "0s"
	}
	months := (end.Year()-start.Year())*12 + int(end.Month()-start.Month())
	monthEnd := start.AddDate(0, months, 0)
	if monthEnd.After(end) {
		months--
		monthEnd = start.AddDate(0, months, 0)
	}
	remaining := end.Sub(monthEnd)
	days := int(remaining / (24 * time.Hour))
	remaining -= time.Duration(days) * 24 * time.Hour
	hours := int(remaining / time.Hour)
	remaining -= time.Duration(hours) * time.Hour
	minutes := int(remaining / time.Minute)
	remaining -= time.Duration(minutes) * time.Minute
	seconds := int(remaining / time.Second)

	parts := make([]string, 0, 5)
	for _, unit := range []struct {
		value  int
		suffix string
	}{{months, "M"}, {days, "d"}, {hours, "h"}, {minutes, "m"}, {seconds, "s"}} {
		if unit.value != 0 {
			parts = append(parts, fmt.Sprintf("%d%s", unit.value, unit.suffix))
		}
	}
	if len(parts) == 0 {
		return "0s"
	}
	return strings.Join(parts, "")
}

func flattenCheckpointFiles(byExtension map[string][]*model.FileItem) []*model.FileItem {
	byID := make(map[int64]*model.FileItem)
	for _, files := range byExtension {
		for _, file := range files {
			byID[file.ID] = file
		}
	}
	files := make([]*model.FileItem, 0, len(byID))
	for _, file := range byID {
		files = append(files, file)
	}
	return files
}

func appendUniqueFiles(existing, added []*model.FileItem) []*model.FileItem {
	seen := make(map[int64]bool, len(existing)+len(added))
	for _, file := range existing {
		seen[file.ID] = true
	}
	for _, file := range added {
		if !seen[file.ID] {
			existing = append(existing, file)
			seen[file.ID] = true
		}
	}
	return existing
}

func sameExtensions(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
