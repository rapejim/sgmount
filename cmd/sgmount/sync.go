package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/config"
	"github.com/rapejim/sgmount/internal/floodwait"
	"github.com/rapejim/sgmount/internal/model"
	"github.com/rapejim/sgmount/internal/splitzip"
	"github.com/rapejim/sgmount/internal/telegram"
)

// fullSyncInterval es cada cuánto se repite la búsqueda completa. Entre una y
// otra, cada ciclo pide a Telegram solo los cambios. Se comprueba al empezar un
// ciclo, así que la búsqueda espera al primero que toque después.
const fullSyncInterval = 12 * time.Hour

// failedCycleRetry es cuánto se espera para repetir un ciclo que ha fallado, si
// no toca antes otro.
const failedCycleRetry = 5 * time.Minute

// fallbackSearchFactor separa las búsquedas completas que sustituyen a una
// sincronización por cambios fallida: tras cada una se espera este múltiplo de
// lo que duró. Si el fallo persiste, una biblioteca pequeña sigue buscando en
// cada ciclo y una grande no se pasa el día buscando.
const fallbackSearchFactor = 10

// errChangesFailed indica que el índice es coherente, pero le faltan los últimos
// cambios del grupo.
var errChangesFailed = errors.New("no se pudieron aplicar los cambios del grupo")

// searchCheckpointVersion cambia cuando un progreso guardado por otra versión
// ya no sirve para continuar.
const searchCheckpointVersion = 3

// librarySource es lo que la sincronización necesita de Telegram.
type librarySource interface {
	CurrentPoint(ctx context.Context) (int, error)
	ChangesSince(ctx context.Context, point int) (*telegram.Changes, error)
	FetchTopics(ctx context.Context) ([]*model.Topic, error)
	FetchTopicsByID(ctx context.Context, ids []int) ([]*model.Topic, error)
	FindOldestDocumentDate(ctx context.Context) (int, error)
	SearchFiles(ctx context.Context, extension string, start, cutoff int, isDone func(from, to int) bool, onRange func(from, to int, files []*model.FileItem) error) error
}

// librarySync mantiene el índice de la biblioteca al día con Telegram.
type librarySync struct {
	source     librarySource
	store      *cache.MetadataStore
	extensions []string
	movieMode  bool
	key        string // configuración a la que corresponde el índice
	// fetchArchive lee las partes de los zips partidos; nil si no se muestran.
	fetchArchive splitzip.Fetcher
	// searchPause separa las búsquedas de dos extensiones.
	searchPause time.Duration
	// nextFallback es cuándo se puede repetir la búsqueda completa si siguen
	// fallando los cambios.
	nextFallback time.Time

	mu        sync.Mutex
	busy      bool
	requested bool
	wake      chan struct{}
}

func newLibrarySync(client *telegram.Client, store *cache.MetadataStore, cfg *config.Config) *librarySync {
	l := &librarySync{
		source: client, store: store, extensions: cfg.IncludedExtensions(),
		movieMode: cfg.ContentType == "movies", key: cfg.LibraryKey(),
		searchPause: 600 * time.Millisecond, busy: true, wake: make(chan struct{}, 1),
	}
	if cfg.SplitArchivesEnabled() {
		l.fetchArchive = client.FetchChunk
	}
	return l
}

// requestFull pide una búsqueda completa. Nunca interrumpe la sincronización en
// curso: queued indica que empezará cuando esa termine. Varias peticiones
// pendientes cuentan como una.
func (l *librarySync) requestFull() (queued bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requested = true
	select {
	case l.wake <- struct{}{}:
	default:
	}
	return l.busy
}

// run sincroniza al arrancar, cada interval y cuando se pide con requestFull,
// hasta que se cancela ctx.
func (l *librarySync) run(ctx context.Context, interval time.Duration) {
	for {
		err := l.cycle(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("Error en la sincronización; se reintentará en el próximo ciclo", "err", err)
		}
		nextPoll := time.Now().Add(nextCycleDelay(interval, err))
		if l.finishCycle() {
			slog.Info("Próxima búsqueda de actualización programada", "at", nextPoll.Format(time.RFC3339))
		}
		timer := time.NewTimer(time.Until(nextPoll))
		select {
		case <-timer.C:
		case <-l.wake:
			timer.Stop()
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
}

// nextCycleDelay devuelve cuánto esperar tras un ciclo que terminó con err.
// Tras un FLOOD_WAIT que no se ha esperado, nunca es menos de lo que pedía
// Telegram: repetir antes la petición solo recibiría otro.
func nextCycleDelay(interval time.Duration, err error) time.Duration {
	if err == nil {
		return interval
	}
	var flood *floodwait.Error
	if errors.As(err, &flood) {
		return max(interval, flood.Wait)
	}
	return min(interval, failedCycleRetry)
}

// finishCycle marca el final de un ciclo. Devuelve false si hay una búsqueda
// completa pendiente, que empieza a continuación.
func (l *librarySync) finishCycle() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.busy = l.requested
	return !l.requested
}

// cycle hace una sincronización y después analiza los zips partidos nuevos.
func (l *librarySync) cycle(ctx context.Context) error {
	l.mu.Lock()
	l.busy = true
	requested := l.requested
	l.requested = false
	select {
	case <-l.wake:
	default:
	}
	l.mu.Unlock()

	if requested {
		// Sin fecha de búsqueda completa, si esta falla se repite en el ciclo
		// siguiente.
		slog.Info("Búsqueda completa pedida con «sgmount resync»")
		if err := l.store.ClearSearchCheckpoint(); err != nil {
			return fmt.Errorf("no se pudo descartar el progreso de búsqueda anterior: %w", err)
		}
		point := l.store.SyncPoint()
		point.FullSyncAt = 0
		l.store.SetSyncPoint(point)
	}
	err := l.syncFiles(ctx)
	if err != nil && !errors.Is(err, errChangesFailed) {
		return err
	}
	if l.fetchArchive == nil {
		return err
	}
	return errors.Join(err, indexArchives(ctx, l.store, l.fetchArchive))
}

// syncFiles aplica los cambios desde la última sincronización, o hace una
// búsqueda completa si toca o si no se pueden obtener.
func (l *librarySync) syncFiles(ctx context.Context) error {
	fallback := false
	if reason := l.fullSyncReason(time.Now()); reason != "" {
		slog.Info("Búsqueda completa de la biblioteca", "motivo", reason)
	} else {
		err := l.applyChanges(ctx)
		if err == nil || ctx.Err() != nil || errors.Is(err, floodwait.ErrExceeded) {
			return err
		}
		// Demasiados cambios no es un fallo: solo se resuelve buscando.
		if !errors.Is(err, telegram.ErrTooManyChanges) {
			if time.Now().Before(l.nextFallback) {
				return fmt.Errorf("%w (búsqueda completa en espera hasta las %s): %w", errChangesFailed, l.nextFallback.Format(time.TimeOnly), err)
			}
			fallback = true
		}
		slog.Warn("No se pudieron aplicar los cambios de Telegram; se hace una búsqueda completa", "err", err)
	}
	started := time.Now()
	if err := l.fullSync(ctx); err != nil {
		return err
	}
	if fallback {
		l.nextFallback = time.Now().Add(fallbackSearchFactor * time.Since(started))
	}
	// La búsqueda corresponde al momento en que empezó: se añade lo ocurrido
	// mientras duraba, o desde que se interrumpió.
	if l.store.SyncPoint().Point == 0 {
		return nil
	}
	err := l.applyChanges(ctx)
	if errors.Is(err, telegram.ErrTooManyChanges) {
		// El índice ya está al día salvo lo último; el ciclo siguiente repite la
		// búsqueda completa en lugar de encadenar otra ahora.
		slog.Warn("Ha habido demasiados cambios durante la búsqueda completa; se repetirá en el próximo ciclo")
		point := l.store.SyncPoint()
		point.Point = 0
		l.store.SetSyncPoint(point)
		return l.store.SaveToDisk()
	}
	if err != nil && ctx.Err() == nil && !errors.Is(err, floodwait.ErrExceeded) {
		return fmt.Errorf("%w: %w", errChangesFailed, err)
	}
	return err
}

// fullSyncReason devuelve por qué hace falta una búsqueda completa, o "" si
// basta con pedir los cambios.
func (l *librarySync) fullSyncReason(now time.Time) string {
	point := l.store.SyncPoint()
	switch elapsed := now.Sub(time.Unix(point.FullSyncAt, 0)); {
	case point.Point == 0:
		return "no hay un punto de sincronización guardado"
	case point.Config != l.key:
		return "ha cambiado la configuración"
	case point.FullSyncAt == 0:
		return "está pendiente"
	case elapsed >= fullSyncInterval || elapsed < 0:
		return "repaso periódico"
	}
	return ""
}

// applyChanges actualiza el índice con lo ocurrido en el grupo desde el punto
// guardado.
func (l *librarySync) applyChanges(ctx context.Context) error {
	started := time.Now()
	point := l.store.SyncPoint()
	changes, err := l.source.ChangesSince(ctx, point.Point)
	if err != nil {
		return err
	}

	topicList, known := l.store.Library()
	topics := topicMap(topicList)
	files := make(map[int]*model.FileItem, len(known))
	for _, file := range known {
		files[file.MessageID] = file
	}

	added, updated, removed := 0, 0, 0
	lookup := changes.EditedTopics   // temas que hay que consultar
	released := make(map[int64]bool) // documentos que pierden un mensaje
	for id, file := range changes.Files {
		previous := files[id]
		if previous != nil && (file == nil || file.ID != previous.ID) {
			released[previous.ID] = true
		}
		switch {
		case file != nil:
			files[id] = file
			if previous == nil {
				added++
			} else {
				updated++
			}
			// Sin cabecera de tema, el fichero lleva su propio mensaje como tema.
			if topics[file.TopicID] == nil && file.TopicID != id {
				lookup[file.TopicID] = true
			}
		case previous != nil:
			delete(files, id)
			removed++
		}
	}
	// Otra copia del documento puede pasar a verse en un tema que no tenía
	// ningún fichero visible y que por eso no está guardado.
	for id, file := range files {
		if released[file.ID] && file.TopicID != 0 && file.TopicID != id && topics[file.TopicID] == nil {
			lookup[file.TopicID] = true
		}
	}
	for id := range changes.Deleted {
		delete(topics, id)
		delete(lookup, id)
	}

	if len(lookup) > 0 {
		ids := make([]int, 0, len(lookup))
		for id := range lookup {
			ids = append(ids, id)
			delete(topics, id)
		}
		found, err := l.source.FetchTopicsByID(ctx, ids)
		if err != nil {
			return err
		}
		for _, topic := range found {
			topics[topic.ID] = topic
		}
	}
	if l.movieMode {
		for id, file := range files {
			if lookup[file.TopicID] || changes.Files[id] != nil {
				files[id] = withKnownTopic(file, topics)
			}
		}
	}

	if added+updated+removed+len(lookup)+len(changes.Deleted) > 0 {
		list := make([]*model.FileItem, 0, len(files))
		for _, file := range files {
			list = append(list, file)
		}
		l.publish(topics, list)
	}
	slog.Info("Sincronización por cambios completada", "nuevos", added, "modificados", updated, "eliminados", removed,
		"total_archivos", len(files), "duration", time.Since(started).Round(time.Millisecond))
	if changes.Point == point.Point {
		return nil
	}
	point.Point = changes.Point
	l.store.SetSyncPoint(point)
	return l.store.SaveToDisk()
}

// fullSync recorre todo el historial del grupo. El progreso se guarda al
// completar cada rango para continuar si se interrumpe.
func (l *librarySync) fullSync(ctx context.Context) error {
	started := time.Now()
	checkpoint, err := l.loadCheckpoint(ctx)
	if err != nil {
		return err
	}
	// Después del punto del checkpoint: un tema creado antes sale aquí, y uno
	// posterior llega con los cambios.
	topicList, err := l.source.FetchTopics(ctx)
	if err != nil {
		return fmt.Errorf("fallo obteniendo temas: %w", err)
	}
	topics := topicMap(topicList)
	slog.Info("Temas descubiertos en Telegram", "total_candidatos", len(topics))

	for i, extension := range l.extensions {
		if i > 0 {
			select {
			case <-time.After(l.searchPause):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		rangeKey := func(from, to int) string { return fmt.Sprintf("%s:%d:%d", extension, from, to) }
		err := l.source.SearchFiles(ctx, extension, checkpoint.StartDate, int(checkpoint.Cutoff), func(from, to int) bool {
			return checkpoint.Completed[rangeKey(from, to)]
		}, func(from, to int, files []*model.FileItem) error {
			if l.movieMode {
				for i, file := range files {
					files[i] = withKnownTopic(file, topics)
				}
			}
			checkpoint.Files[extension] = appendNewMessages(checkpoint.Files[extension], files)
			checkpoint.Completed[rangeKey(from, to)] = true
			l.publishPartial(topicList, topics, checkpoint, files)
			if err := l.store.SaveToDisk(); err != nil {
				return err
			}
			if err := l.store.SaveSearchCheckpoint(checkpoint); err != nil {
				return err
			}
			slog.Info("Rango de búsqueda guardado", "extension", extension, "desde", time.Unix(int64(from), 0).UTC().Format("2006-01-02 15:04:05 UTC"), "hasta", time.Unix(int64(to), 0).UTC().Format("2006-01-02 15:04:05 UTC"), "duracion", formatRangeDuration(from, to), "files", len(files))
			return nil
		})
		if err != nil {
			return err
		}
	}

	published := l.publish(topics, checkpointFiles(checkpoint))
	l.store.SetSyncPoint(cache.SyncPoint{Point: checkpoint.Point, Config: l.key, FullSyncAt: time.Now().Unix()})
	slog.Info("Búsqueda completa terminada", "total_archivos", published, "duration", time.Since(started).Round(time.Millisecond))
	if err := l.store.SaveToDisk(); err != nil {
		return fmt.Errorf("no se pudo guardar la caché de metadatos; se conserva el progreso para reintentar: %w", err)
	}
	if err := l.store.ClearSearchCheckpoint(); err != nil {
		slog.Warn("No se pudo borrar el progreso de búsqueda completada", "err", err)
	}
	return nil
}

// loadCheckpoint devuelve el progreso de la búsqueda completa interrumpida, si
// aún sirve, o empieza una nueva.
func (l *librarySync) loadCheckpoint(ctx context.Context) (*cache.SearchCheckpoint, error) {
	checkpoint, err := l.store.LoadSearchCheckpoint()
	if err != nil {
		slog.Warn("No se pudo leer el progreso de búsqueda; se iniciará un ciclo nuevo", "err", err)
	}
	now := time.Now()
	if err == nil && checkpoint != nil && checkpoint.Version == searchCheckpointVersion && checkpoint.Config == l.key &&
		checkpoint.StartedAt > l.store.SyncPoint().FullSyncAt && now.Sub(time.Unix(checkpoint.StartedAt, 0)) < fullSyncInterval {
		if checkpoint.Completed == nil {
			checkpoint.Completed = make(map[string]bool)
		}
		if checkpoint.Files == nil {
			checkpoint.Files = make(map[string][]*model.FileItem)
		}
		slog.Info("Reanudando búsqueda completa interrumpida", "completed_ranges", len(checkpoint.Completed), "cutoff", checkpoint.Cutoff)
		return checkpoint, nil
	}

	point, err := l.source.CurrentPoint(ctx)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, floodwait.ErrExceeded) {
			return nil, err
		}
		slog.Warn("No se pudo obtener el punto de sincronización; el próximo ciclo repetirá la búsqueda completa", "err", err)
		point = 0
	}
	start, err := l.source.FindOldestDocumentDate(ctx)
	if err != nil {
		return nil, err
	}
	checkpoint = &cache.SearchCheckpoint{
		Version: searchCheckpointVersion, Config: l.key, Point: point,
		StartedAt: now.Unix(), Cutoff: time.Now().Unix() + 1, StartDate: start,
		Completed: make(map[string]bool), Files: make(map[string][]*model.FileItem),
	}
	return checkpoint, l.store.SaveSearchCheckpoint(checkpoint)
}

// publishPartial muestra lo encontrado hasta ahora. Lo ya publicado se conserva
// hasta completar la búsqueda: un zip no se puede mostrar mientras solo se
// conocen algunas partes.
func (l *librarySync) publishPartial(topicList []*model.Topic, topics map[int]*model.Topic, checkpoint *cache.SearchCheckpoint, files []*model.FileItem) {
	if l.movieMode {
		root, parts := classifyMovieFiles(newestCopies(checkpointFiles(checkpoint)), topics)
		l.store.MergeFlatFiles(root)
		l.store.MergeState(topicList, parts)
		return
	}
	byTopic := make(map[int][]*model.FileItem)
	for _, file := range files {
		if topics[file.TopicID] != nil {
			byTopic[file.TopicID] = append(byTopic[file.TopicID], file)
		}
	}
	l.store.MergeState(topicList, byTopic)
}

// publish sustituye el índice por los ficheros indicados y guarda aparte los
// que no se ven. Devuelve cuántos se publican.
func (l *librarySync) publish(topics map[int]*model.Topic, files []*model.FileItem) int {
	topicList := make([]*model.Topic, 0, len(topics))
	for _, topic := range topics {
		topicList = append(topicList, topic)
	}
	candidates := files
	if !l.movieMode {
		candidates = make([]*model.FileItem, 0, len(files))
		for _, file := range files {
			if topics[file.TopicID] != nil {
				candidates = append(candidates, file)
			}
		}
	}
	visible := newestCopies(candidates)

	if l.movieMode {
		root, parts := classifyMovieFiles(visible, topics)
		l.store.SyncMovieFiles(topicList, root, parts)
	} else {
		byTopic := make(map[int][]*model.FileItem)
		for _, file := range visible {
			byTopic[file.TopicID] = append(byTopic[file.TopicID], file)
		}
		l.store.SyncState(topicList, byTopic)
	}

	shown := make(map[int]bool, len(visible))
	for _, file := range visible {
		shown[file.MessageID] = true
	}
	var hidden []*model.FileItem
	for _, file := range files {
		if !shown[file.MessageID] {
			hidden = append(hidden, file)
		}
	}
	l.store.SetUnpublished(hidden)
	return len(visible)
}

func topicMap(topics []*model.Topic) map[int]*model.Topic {
	byID := make(map[int]*model.Topic, len(topics))
	for _, topic := range topics {
		byID[topic.ID] = topic
	}
	return byID
}

// withKnownTopic devuelve el fichero, o una copia sin tema si el suyo no está
// en topics. En modo movies los ficheros sin tema van juntos a la raíz, y las
// partes de un zip se agrupan por tema.
func withKnownTopic(file *model.FileItem, topics map[int]*model.Topic) *model.FileItem {
	if file.TopicID == 0 || topics[file.TopicID] != nil {
		return file
	}
	orphan := *file
	orphan.TopicID = 0
	return &orphan
}

// newestCopies deja un solo mensaje por documento, el más reciente: el mismo
// documento puede estar en varios mensajes si se ha reenviado.
func newestCopies(files []*model.FileItem) []*model.FileItem {
	byID := make(map[int64]*model.FileItem, len(files))
	for _, file := range files {
		if current := byID[file.ID]; current == nil || file.MessageID > current.MessageID {
			byID[file.ID] = file
		}
	}
	newest := make([]*model.FileItem, 0, len(byID))
	for _, file := range byID {
		newest = append(newest, file)
	}
	return newest
}

// checkpointFiles reúne los ficheros encontrados de todas las extensiones.
func checkpointFiles(checkpoint *cache.SearchCheckpoint) []*model.FileItem {
	var files []*model.FileItem
	for _, found := range checkpoint.Files {
		files = append(files, found...)
	}
	return files
}

// appendNewMessages añade los ficheros cuyo mensaje no está ya en la lista.
func appendNewMessages(existing, added []*model.FileItem) []*model.FileItem {
	seen := make(map[int]bool, len(existing)+len(added))
	for _, file := range existing {
		seen[file.MessageID] = true
	}
	for _, file := range added {
		if !seen[file.MessageID] {
			existing = append(existing, file)
			seen[file.MessageID] = true
		}
	}
	return existing
}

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
