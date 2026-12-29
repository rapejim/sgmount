package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/floodwait"
	"github.com/rapejim/sgmount/internal/model"
	"github.com/rapejim/sgmount/internal/telegram"
)

// fakeGroup simula el supergrupo: su contenido actual y los cambios por punto.
type fakeGroup struct {
	point    int
	topics   map[int]*model.Topic
	messages map[int]*model.FileItem
	pending  *telegram.Changes

	changesErr error
	searchErr  error
	onSearch   func()
	calls      []string
}

func newFakeGroup() *fakeGroup {
	g := &fakeGroup{point: 1, topics: map[int]*model.Topic{}, messages: map[int]*model.FileItem{}}
	g.resetChanges()
	return g
}

func (g *fakeGroup) resetChanges() {
	g.pending = &telegram.Changes{Files: map[int]*model.FileItem{}, Deleted: map[int]bool{}, EditedTopics: map[int]bool{}}
}

func (g *fakeGroup) addTopic(id int, title string) { g.topics[id] = &model.Topic{ID: id, Title: title} }

func (g *fakeGroup) renameTopic(id int, title string) {
	g.point++
	g.addTopic(id, title)
	g.pending.EditedTopics[id] = true
}

func (g *fakeGroup) post(messageID, topicID int, docID int64, name string) {
	g.point++
	file := &model.FileItem{ID: docID, MessageID: messageID, TopicID: topicID, FileName: name, FileSize: 1}
	g.messages[messageID] = file
	g.pending.Files[messageID] = file
}

func (g *fakeGroup) delete(ids ...int) {
	g.point++
	for _, id := range ids {
		delete(g.messages, id)
		delete(g.topics, id)
		g.pending.Files[id] = nil
		g.pending.Deleted[id] = true
	}
}

func (g *fakeGroup) CurrentPoint(context.Context) (int, error) {
	g.calls = append(g.calls, "punto")
	g.resetChanges()
	return g.point, nil
}

func (g *fakeGroup) ChangesSince(context.Context, int) (*telegram.Changes, error) {
	g.calls = append(g.calls, "cambios")
	if g.changesErr != nil {
		return nil, g.changesErr
	}
	changes := g.pending
	changes.Point = g.point
	g.resetChanges()
	return changes, nil
}

func (g *fakeGroup) FetchTopics(context.Context) ([]*model.Topic, error) {
	g.calls = append(g.calls, "temas")
	var topics []*model.Topic
	for _, topic := range g.topics {
		topics = append(topics, topic)
	}
	return topics, nil
}

func (g *fakeGroup) FetchTopicsByID(_ context.Context, ids []int) ([]*model.Topic, error) {
	g.calls = append(g.calls, "temas por ID")
	var topics []*model.Topic
	for _, id := range ids {
		if topic := g.topics[id]; topic != nil {
			topics = append(topics, topic)
		}
	}
	return topics, nil
}

func (g *fakeGroup) FindOldestDocumentDate(context.Context) (int, error) { return 1, nil }

func (g *fakeGroup) SearchFiles(_ context.Context, extension string, start, cutoff int, _ func(int, int) bool, onRange func(int, int, []*model.FileItem) error) error {
	g.calls = append(g.calls, "búsqueda")
	if g.searchErr != nil {
		return g.searchErr
	}
	var files []*model.FileItem
	for _, file := range g.messages {
		if strings.HasSuffix(file.FileName, extension) {
			files = append(files, file)
		}
	}
	if g.onSearch != nil {
		g.onSearch()
	}
	return onRange(start, cutoff-1, files)
}

func newTestSync(g *fakeGroup, dir string, movieMode bool) *librarySync {
	store := cache.NewMetadataStore(dir)
	if err := store.LoadFromDisk(); err != nil {
		panic(err)
	}
	return &librarySync{source: g, store: store, extensions: []string{".mkv"}, movieMode: movieMode, key: "config", busy: true, wake: make(chan struct{}, 1)}
}

// tree devuelve lo que se ve en el montaje.
func tree(store *cache.MetadataStore, movieMode bool) string {
	var paths []string
	for _, topic := range store.TopicEntries() {
		for _, file := range store.TopicFileEntries(topic.Topic.ID) {
			paths = append(paths, topic.Name+"/"+file.Name)
		}
	}
	if movieMode {
		for _, file := range store.RootFileEntries() {
			paths = append(paths, file.Name)
		}
	}
	slices.Sort(paths)
	return strings.Join(paths, " ")
}

func mustCycle(t *testing.T, l *librarySync) {
	t.Helper()
	if err := l.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func requireCalls(t *testing.T, g *fakeGroup, want ...string) {
	t.Helper()
	if !slices.Equal(g.calls, want) {
		t.Fatalf("peticiones %q, se esperaban %q", g.calls, want)
	}
	g.calls = nil
}

var fullCalls = []string{"punto", "temas", "búsqueda", "cambios"}

// Tras cada cambio, el montaje debe quedar igual que con una búsqueda completa.
func TestChangesMatchFullSync(t *testing.T) {
	for _, movieMode := range []bool{false, true} {
		t.Run(fmt.Sprintf("movies=%v", movieMode), func(t *testing.T) {
			g := newFakeGroup()
			g.addTopic(5, "Serie")
			g.addTopic(6, "Vacío")
			g.post(10, 5, 100, "uno.mkv")
			g.post(11, 5, 101, "saga part1.mkv")
			g.post(12, 12, 102, "general.mkv")
			dir := t.TempDir()
			l := newTestSync(g, dir, movieMode)
			mustCycle(t, l)
			requireCalls(t, g, fullCalls...)

			for _, step := range []struct {
				name   string
				change func()
			}{
				{"sin cambios", func() {}},
				{"fichero nuevo", func() { g.post(20, 5, 103, "dos.mkv") }},
				{"primer fichero de un tema", func() { g.post(21, 6, 104, "saga part2.mkv") }},
				{"tema nuevo", func() { g.addTopic(30, "Nuevo"); g.post(31, 30, 105, "tres part1.mkv") }},
				{"fichero en general", func() { g.post(32, 32, 106, "suelto part1.mkv") }},
				{"tema renombrado", func() { g.renameTopic(5, "Serie buena") }},
				{"fichero reemplazado", func() { g.post(20, 5, 107, "dos bis.mkv") }},
				{"copia en otro tema", func() { g.post(40, 6, 101, "saga part1.mkv") }},
				{"copia borrada", func() { g.delete(40) }},
				{"copia y borrado del original", func() { g.post(41, 6, 100, "uno.mkv"); g.delete(10) }},
				{"tema con un solo fichero", func() { g.addTopic(50, "Solo"); g.post(51, 50, 200, "solo part1.mkv") }},
				{"su copia en otro tema", func() { g.post(52, 5, 200, "solo part1.mkv") }},
				{"su copia borrada", func() { g.delete(52) }},
				{"tema borrado", func() { g.delete(30, 31) }},
				{"tema vaciado", func() { g.delete(21, 41) }},
			} {
				step.change()
				mustCycle(t, l)
				if slices.Contains(g.calls, "búsqueda") {
					t.Fatalf("%s: hizo una búsqueda completa", step.name)
				}
				if step.name == "sin cambios" && len(g.calls) != 1 {
					t.Fatalf("un ciclo sin cambios hizo %q", g.calls)
				}

				reference := &fakeGroup{point: 1, topics: g.topics, messages: g.messages}
				reference.resetChanges()
				full := newTestSync(reference, t.TempDir(), movieMode)
				mustCycle(t, full)
				want := tree(full.store, movieMode)
				if got := tree(l.store, movieMode); got != want {
					t.Fatalf("%s:\n  por cambios: %s\n  completa:    %s", step.name, got, want)
				}
				// Al reiniciar se continúa desde lo guardado.
				g.calls = nil
				l = newTestSync(g, dir, movieMode)
				if got := tree(l.store, movieMode); got != want {
					t.Fatalf("%s: tras reiniciar: %s, se esperaba %s", step.name, got, want)
				}
			}
		})
	}
}

func TestFullSyncOnlyWhenNeeded(t *testing.T) {
	g := newFakeGroup()
	g.addTopic(5, "Serie")
	g.post(10, 5, 100, "uno.mkv")
	dir := t.TempDir()
	l := newTestSync(g, dir, false)
	mustCycle(t, l)
	requireCalls(t, g, fullCalls...)

	l = newTestSync(g, dir, false)
	mustCycle(t, l)
	requireCalls(t, g, "cambios")

	point := l.store.SyncPoint()
	point.FullSyncAt = time.Now().Add(-fullSyncInterval).Unix()
	l.store.SetSyncPoint(point)
	mustCycle(t, l)
	requireCalls(t, g, fullCalls...)

	l.key = "otra configuración"
	mustCycle(t, l)
	requireCalls(t, g, fullCalls...)

	l.requestFull()
	mustCycle(t, l)
	requireCalls(t, g, fullCalls...)
	mustCycle(t, l)
	requireCalls(t, g, "cambios")

	// Si los cambios fallan, la búsqueda completa evita quedarse atrás, y una
	// sola vez por ciclo aunque sigan fallando.
	g.changesErr = telegram.ErrTooManyChanges
	mustCycle(t, l)
	requireCalls(t, g, append([]string{"cambios"}, fullCalls...)...)
	g.changesErr = nil
	mustCycle(t, l)
	requireCalls(t, g, fullCalls...)
}

func TestFailedChangesSpaceOutFullSyncs(t *testing.T) {
	g := newFakeGroup()
	g.addTopic(5, "Serie")
	g.post(10, 5, 100, "uno.mkv")
	l := newTestSync(g, t.TempDir(), false)
	mustCycle(t, l)
	g.calls = nil

	failedCycle := func(want ...string) {
		t.Helper()
		if err := l.cycle(context.Background()); !errors.Is(err, errChangesFailed) {
			t.Fatalf("error: %v", err)
		}
		requireCalls(t, g, want...)
	}
	g.changesErr = errors.New("respuesta desconocida")
	g.onSearch = func() { time.Sleep(10 * time.Millisecond) }
	failedCycle(append([]string{"cambios"}, fullCalls...)...)
	if wait := time.Until(l.nextFallback); wait < 50*time.Millisecond {
		t.Fatalf("espera de %s tras la búsqueda", wait)
	}
	l.nextFallback = time.Now().Add(time.Hour)
	g.post(11, 5, 101, "dos.mkv")
	failedCycle("cambios")

	// Pasada la espera, busca otra vez y no se pierde nada.
	l.nextFallback = time.Now()
	failedCycle(append([]string{"cambios"}, fullCalls...)...)
	if got := tree(l.store, false); !strings.Contains(got, "dos.mkv") {
		t.Fatalf("montaje: %s", got)
	}

	// Durante la espera, los cambios se recogen en cuanto vuelven a llegar.
	l.nextFallback = time.Now().Add(time.Hour)
	g.changesErr = nil
	g.post(12, 5, 102, "tres.mkv")
	mustCycle(t, l)
	requireCalls(t, g, "cambios")
	if got := tree(l.store, false); !strings.Contains(got, "tres.mkv") {
		t.Fatalf("montaje: %s", got)
	}
}

func TestFullSyncAddsChangesMadeMeanwhile(t *testing.T) {
	g := newFakeGroup()
	g.addTopic(5, "Serie")
	g.post(10, 5, 100, "uno.mkv")
	g.onSearch = func() { g.post(11, 5, 101, "dos.mkv"); g.delete(10) }
	l := newTestSync(g, t.TempDir(), false)
	mustCycle(t, l)
	if got := tree(l.store, false); got != "Serie/dos.mkv" {
		t.Fatalf("montaje: %s", got)
	}
}

func TestInterruptedFullSyncIsRepeated(t *testing.T) {
	g := newFakeGroup()
	g.addTopic(5, "Serie")
	g.post(10, 5, 100, "uno.mkv")
	l := newTestSync(g, t.TempDir(), false)
	mustCycle(t, l)
	g.calls = nil

	l.requestFull()
	g.searchErr = errors.New("conexión perdida")
	if err := l.cycle(context.Background()); err == nil {
		t.Fatal("se esperaba el error de la búsqueda")
	}
	if got := tree(l.store, false); got != "Serie/uno.mkv" {
		t.Fatalf("una búsqueda fallida no debe cambiar el montaje: %s", got)
	}
	g.calls, g.searchErr = nil, nil
	// Continúa desde el progreso guardado, sin pedir un punto nuevo.
	mustCycle(t, l)
	requireCalls(t, g, "temas", "búsqueda", "cambios")
}

func TestNextCycleDelay(t *testing.T) {
	flood := &floodwait.Error{Wait: time.Hour}
	for _, tc := range []struct {
		interval, want time.Duration
		err            error
	}{
		{time.Hour, time.Hour, nil},
		{time.Hour, failedCycleRetry, errors.New("conexión perdida")},
		{time.Minute, time.Minute, errors.New("conexión perdida")},
		{2 * time.Hour, 2 * time.Hour, flood},
		{5 * time.Minute, time.Hour, fmt.Errorf("fallo obteniendo temas: %w", flood)},
	} {
		if got := nextCycleDelay(tc.interval, tc.err); got != tc.want {
			t.Fatalf("nextCycleDelay(%s, %v) = %s, se esperaba %s", tc.interval, tc.err, got, tc.want)
		}
	}
}

func TestResyncCommand(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	if code, _ := captureResync(t); code != 1 {
		t.Fatalf("sin sgmount en marcha el código es %d, se esperaba 1", code)
	}

	g := newFakeGroup()
	l := newTestSync(g, t.TempDir(), false)
	stop := serveControl(l.requestFull)
	defer stop()
	if code, out := captureResync(t); code != 0 || !strings.Contains(out, "en cola") {
		t.Fatalf("durante una sincronización: código %d, %q", code, out)
	}
	_, _ = captureResync(t)
	mustCycle(t, l)
	if l.requested || len(l.wake) != 0 {
		t.Fatal("varias peticiones pendientes deben contar como una")
	}
	l.finishCycle()
	if code, out := captureResync(t); code != 0 || !strings.Contains(out, "iniciada") {
		t.Fatalf("en reposo: código %d, %q", code, out)
	}
	if !l.requested || len(l.wake) != 1 {
		t.Fatal("la petición no despierta la sincronización")
	}
}

func captureResync(t *testing.T) (int, string) {
	t.Helper()
	stdout, stderr := os.Stdout, os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = w, w
	code := resync()
	os.Stdout, os.Stderr = stdout, stderr
	_ = w.Close()
	var out bytes.Buffer
	_, _ = io.Copy(&out, r)
	return code, out.String()
}

func TestFailedChangesStillIndexArchives(t *testing.T) {
	g := newFakeGroup()
	g.addTopic(5, "Película")
	g.post(10, 5, 100, "peli.zip.001")
	g.post(11, 5, 101, "peli.zip.002")
	g.changesErr = errors.New("respuesta desconocida")
	l := newTestSync(g, t.TempDir(), false)
	l.extensions = []string{".001", ".002"}
	fetched := 0
	l.fetchArchive = func(context.Context, *model.FileItem, int, int) ([]byte, error) {
		fetched++
		return nil, errors.New("sin datos")
	}
	if err := l.cycle(context.Background()); !errors.Is(err, errChangesFailed) {
		t.Fatalf("error: %v", err)
	}
	if fetched == 0 {
		t.Fatal("no se ha intentado analizar el zip partido")
	}
}
