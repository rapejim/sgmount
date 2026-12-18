package stream

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/model"
)

// recordingFetcher cuenta las descargas y el máximo de descargas simultáneas.
type recordingFetcher struct {
	mu        sync.Mutex
	parts     []int
	active    atomic.Int64
	maxActive atomic.Int64
	delay     time.Duration
	block     chan struct{} // si no es nil, cada descarga espera a que se cierre
}

func (f *recordingFetcher) fetch(ctx context.Context, _ *model.FileItem, part int, size int) ([]byte, error) {
	n := f.active.Add(1)
	defer f.active.Add(-1)
	for {
		m := f.maxActive.Load()
		if n <= m || f.maxActive.CompareAndSwap(m, n) {
			break
		}
	}
	f.mu.Lock()
	f.parts = append(f.parts, part)
	f.mu.Unlock()
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	return make([]byte, size), nil
}

func (f *recordingFetcher) fetched() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.parts...)
}

// Con lecturas aleatorias (cabecera y cola, como ffprobe) no hay precarga.
func TestRandomReadsDoNotPrefetch(t *testing.T) {
	const chunk = 64
	file := &model.FileItem{ID: 20, FileName: "r.mkv", FileSize: chunk * 100}
	f := &recordingFetcher{}
	reader := NewFileReader(file, chunk, 8, cache.NewMemoryChunkCache(1), f.fetch)

	for _, off := range []int64{0, chunk * 99, chunk * 50, chunk * 10, chunk*99 + 10} {
		if _, err := reader.ReadAtContext(context.Background(), make([]byte, 16), off); err != nil {
			t.Fatalf("ReadAtContext(%d) error = %v", off, err)
		}
	}
	time.Sleep(50 * time.Millisecond) // margen por si se hubiera lanzado una precarga
	got := f.fetched()
	want := map[int]bool{0: true, 99: true, 50: true, 10: true}
	if len(got) != len(want) {
		t.Fatalf("descargas = %v, se esperaban solo los chunks leídos %v", got, want)
	}
	for _, p := range got {
		if !want[p] {
			t.Fatalf("se descargó el chunk %d, que no se leyó: hubo precarga con lecturas aleatorias", p)
		}
	}
}

// La ventana de precarga crece con la racha secuencial hasta PREFETCH_CHUNKS.
func TestAccessObserveRamp(t *testing.T) {
	const chunk = 100
	var a Access
	steps := []struct {
		off, end int64
		want     int
	}{
		{0, 50, 0},          // primera lectura: no es secuencial todavía
		{50, 150, 0},        // 1,5 chunks de racha
		{150, 200, 2},       // 2 chunks: empieza la precarga
		{200, 400, 4},       // 4 chunks
		{400, 1200, 8},      // tope maxChunks
		{180, 200, 8},       // lectura algo atrás (asíncrona): sigue la racha
		{1250, 1300, 8},     // algo por delante: sigue la racha
		{50_000, 50_100, 0}, // salto: racha nueva
		{50_100, 50_200, 2}, // 2 chunks de racha: precarga de 2
		{50_200, 50_300, 3}, // 3 chunks
		{0, 10, 0},          // salto atrás: racha nueva
		{10_000_000, 10_000_000 + chunk*20, 8},
	}
	for i, s := range steps {
		if got := a.observe(s.off, s.end, chunk, 8); got != s.want {
			t.Fatalf("paso %d observe(%d, %d) = %d, se esperaba %d", i, s.off, s.end, got, s.want)
		}
	}
	var nilAccess *Access
	if got := nilAccess.observe(0, 1000, chunk, 8); got != 0 {
		t.Fatalf("un Access nil no debe precargar, observe() = %d", got)
	}
}

// Cada descriptor tiene su propio patrón: dos lectores secuenciales del mismo
// fichero en posiciones distintas no se anulan entre sí.
func TestAccessPerHandle(t *testing.T) {
	const chunk = 100
	var a, b Access
	for i := int64(0); i < 4; i++ {
		a.observe(i*chunk, (i+1)*chunk, chunk, 8)
		b.observe(5000+i*chunk, 5000+(i+1)*chunk, chunk, 8)
	}
	if got := a.observe(4*chunk, 5*chunk, chunk, 8); got != 5 {
		t.Fatalf("lector A: ventana = %d, se esperaba 5", got)
	}
	if got := b.observe(5400, 5500, chunk, 8); got != 5 {
		t.Fatalf("lector B: ventana = %d, se esperaba 5", got)
	}
}

// Las descargas simultáneas de todo el proceso no superan el máximo
// configurado, aunque se lean muchos ficheros a la vez.
func TestLimiterCapsConcurrentDownloads(t *testing.T) {
	const (
		chunk   = 64
		max     = 3
		readers = 12
	)
	f := &recordingFetcher{delay: 20 * time.Millisecond}
	limiter := NewLimiter(max)
	c := cache.NewMemoryChunkCache(64)
	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		file := &model.FileItem{ID: int64(100 + i), FileName: "f.mkv", FileSize: chunk * 32}
		reader := NewFileReader(file, chunk, 8, c, f.fetch, func() int { return 4 })
		reader.SetLimiter(limiter)
		wg.Add(1)
		go func() {
			defer wg.Done()
			var acc Access
			for off := int64(0); off < chunk*6; off += chunk {
				if _, err := reader.ReadAtAccess(context.Background(), make([]byte, chunk), off, &acc); err != nil {
					t.Errorf("ReadAtAccess(%d) error = %v", off, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	waitFor(t, func() bool { return limiter.inUse() == 0 && limiter.prefetches.Load() == 0 })
	if got := f.maxActive.Load(); got > max {
		t.Fatalf("descargas simultáneas = %d, el máximo configurado es %d", got, max)
	}
}

// La precarga nunca ocupa el último hueco: una lectura en primer plano puede
// descargar aunque las precargas estén en marcha.
func TestPrefetchLeavesSlotForReads(t *testing.T) {
	l := NewLimiter(2)
	ok, _ := l.acquire(context.Background(), true)
	if !ok {
		t.Fatal("la primera precarga debería obtener hueco")
	}
	if ok, _ := l.acquire(context.Background(), true); ok {
		t.Fatal("una segunda precarga no debe ocupar el último hueco")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if ok, err := l.acquire(ctx, false); !ok || err != nil {
		t.Fatalf("la lectura en primer plano debería obtener el hueco reservado: ok=%v err=%v", ok, err)
	}
	// Lleno: la lectura espera hasta que se cancele su contexto.
	short, cancelShort := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelShort()
	if ok, err := l.acquire(short, false); ok || err == nil {
		t.Fatalf("con el límite lleno la lectura debe esperar y fallar al cancelarse: ok=%v err=%v", ok, err)
	}
	l.release()
	l.release()
	if l.inUse() != 0 {
		t.Fatalf("huecos en uso = %d tras liberar", l.inUse())
	}

	if ok, _ := NewLimiter(1).acquire(context.Background(), true); ok {
		t.Fatal("con un único hueco no debe haber precarga")
	}
}

// Un fichero tiene como mucho un prefetcher: muchas lecturas secuenciales
// mientras la precarga está bloqueada no lanzan más goroutines de precarga.
func TestSinglePrefetcherPerFile(t *testing.T) {
	const chunk = 64
	block := make(chan struct{})
	var prefetchCalls atomic.Int64
	file := &model.FileItem{ID: 30, FileName: "s.mkv", FileSize: chunk * 200}
	c := cache.NewMemoryChunkCache(64)
	limiter := NewLimiter(8)
	reader := NewFileReader(file, chunk, 2, c, func(ctx context.Context, _ *model.FileItem, part int, size int) ([]byte, error) {
		if isPrefetch(ctx) {
			prefetchCalls.Add(1)
			<-block
		}
		return make([]byte, size), nil
	})
	reader.SetLimiter(limiter)

	// Dos chunks seguidos: se lanza la precarga, que se bloquea en el chunk 2.
	var acc Access
	if _, err := reader.ReadAtAccess(context.Background(), make([]byte, chunk*2), 0, &acc); err != nil {
		t.Fatalf("ReadAtAccess() error = %v", err)
	}
	waitFor(t, func() bool { return prefetchCalls.Load() == 1 })
	if got := limiter.prefetches.Load(); got != 1 {
		t.Fatalf("prefetchers activos = %d, se esperaba 1", got)
	}
	// Más lecturas secuenciales en otro tramo, mientras la precarga sigue
	// bloqueada: solo dejan una petición pendiente.
	var acc2 Access
	for off := int64(chunk * 100); off < chunk*110; off += chunk {
		if _, err := reader.ReadAtAccess(context.Background(), make([]byte, chunk), off, &acc2); err != nil {
			t.Fatalf("ReadAtAccess(%d) error = %v", off, err)
		}
	}
	if got := limiter.prefetches.Load(); got != 1 {
		t.Fatalf("prefetchers activos = %d tras más lecturas, se esperaba 1", got)
	}
	if got := prefetchCalls.Load(); got != 1 {
		t.Fatalf("descargas de precarga simultáneas = %d, se esperaba 1", got)
	}
	close(block)
	waitFor(t, func() bool { return limiter.prefetches.Load() == 0 })
}

// El número de ficheros que precargan a la vez está acotado.
func TestPrefetcherGlobalCap(t *testing.T) {
	l := NewLimiter(2)
	for i := 0; i < 2; i++ {
		if !l.startPrefetcher() {
			t.Fatalf("debería admitirse el prefetcher %d de 2", i+1)
		}
	}
	if l.startPrefetcher() {
		t.Fatal("un tercer prefetcher supera el máximo")
	}
	l.stopPrefetcher()
	if !l.startPrefetcher() {
		t.Fatal("tras liberar uno debería admitirse otro")
	}
}

// Una precarga omitida por el límite no deja el chunk marcado como fallido: la
// lectura en primer plano lo descarga después.
func TestForegroundRetriesSkippedPrefetch(t *testing.T) {
	const chunk = 64
	file := &model.FileItem{ID: 40, FileName: "k.mkv", FileSize: chunk * 2}
	l := NewLimiter(1) // con un hueco, la precarga siempre se omite
	reader := NewFileReader(file, chunk, 0, cache.NewMemoryChunkCache(1), func(context.Context, *model.FileItem, int, int) ([]byte, error) {
		return make([]byte, chunk), nil
	})
	reader.SetLimiter(l)
	if _, err := reader.getOrFetchChunk(prefetchContext(context.Background()), 0); err == nil {
		t.Fatal("la precarga debería omitirse con un único hueco")
	}
	if _, err := reader.getOrFetchChunk(context.Background(), 0); err != nil {
		t.Fatalf("la lectura en primer plano debería descargar el chunk: %v", err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("tiempo de espera agotado")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// La precarga deja libre la cuarta parte de los huecos y reparte el resto
// entre los ficheros que precargan a la vez.
func TestPrefetchReserveAndShare(t *testing.T) {
	l := NewLimiter(8)
	if got := l.readReserve(); got != 2 {
		t.Fatalf("readReserve() = %d, se esperaban 2 de 8", got)
	}
	if got := l.prefetchWorkers(16); got != 6 {
		t.Fatalf("con un fichero precargando: %d descargas, se esperaban 6", got)
	}
	for i := 0; i < 4; i++ {
		l.startPrefetcher()
	}
	if got := l.prefetchWorkers(16); got != 1 {
		t.Fatalf("con 4 ficheros precargando: %d descargas, se esperaba 1", got)
	}
	ok := 0
	for i := 0; i < 8; i++ {
		if got, _ := l.acquire(context.Background(), true); got {
			ok++
		}
	}
	if ok != 6 {
		t.Fatalf("huecos de precarga = %d, se esperaban 6 (2 reservados a lecturas)", ok)
	}
	if NewLimiter(2).readReserve() != 1 {
		t.Fatal("con pocos huecos se reserva al menos uno")
	}
}
