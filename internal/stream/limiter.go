package stream

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// Limiter acota las descargas de chunks de todo el proceso (SGM-016).
//
// Las lecturas en primer plano esperan un hueco libre (o a que se cancele su
// contexto). La precarga es solo una optimización: nunca espera y siempre deja
// libre una cuarta parte de los huecos (al menos uno) para las lecturas, de
// modo que ni un escaneo de la biblioteca ni varias reproducciones precargando
// a la vez bloquean una lectura (p. ej. tras un salto). También limita cuántos
// ficheros precargan a la vez (una goroutine de precarga por fichero como
// máximo) y reparte entre ellos los huecos de precarga (prefetchWorkers).
//
// Un *Limiter nil no limita nada (útil en tests).
type Limiter struct {
	slots         chan struct{}
	maxPrefetches int64
	prefetches    atomic.Int64

	stats limiterStats
}

// limiterStats son contadores acumulados desde el último resumen.
type limiterStats struct {
	readChunks     atomic.Int64
	prefetchChunks atomic.Int64
	bytes          atomic.Int64
	skipped        atomic.Int64
}

// NewLimiter crea un limitador con maxDownloads descargas simultáneas como
// máximo. maxDownloads < 1 se trata como 1 (en ese caso no hay precarga,
// porque el único hueco queda reservado para las lecturas).
func NewLimiter(maxDownloads int) *Limiter {
	if maxDownloads < 1 {
		maxDownloads = 1
	}
	return &Limiter{
		slots:         make(chan struct{}, maxDownloads),
		maxPrefetches: int64(maxDownloads),
	}
}

// MaxDownloads devuelve el máximo de descargas simultáneas.
func (l *Limiter) MaxDownloads() int {
	if l == nil {
		return 0
	}
	return cap(l.slots)
}

// acquire reserva un hueco de descarga. Con prefetch=true no espera: devuelve
// false si no queda hueco libre para la precarga. Sin prefetch espera hasta que
// haya hueco o se cancele ctx.
func (l *Limiter) acquire(ctx context.Context, prefetch bool) (bool, error) {
	if l == nil {
		return true, nil
	}
	if prefetch {
		// Se dejan siempre huecos libres para las lecturas. La comprobación y
		// el envío no son atómicos, pero el canal nunca supera su capacidad.
		if len(l.slots) >= cap(l.slots)-l.readReserve() {
			l.stats.skipped.Add(1)
			return false, nil
		}
		select {
		case l.slots <- struct{}{}:
			return true, nil
		default:
			l.stats.skipped.Add(1)
			return false, nil
		}
	}
	select {
	case l.slots <- struct{}{}:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// readReserve es cuántos huecos no puede ocupar la precarga: la cuarta parte,
// y al menos uno.
func (l *Limiter) readReserve() int {
	if reserve := cap(l.slots) / 4; reserve > 1 {
		return reserve
	}
	return 1
}

// prefetchWorkers acota a want las descargas paralelas de precarga de un
// fichero para repartir los huecos de precarga entre los ficheros que precargan
// a la vez: con varias reproducciones, ninguna acapara los huecos.
func (l *Limiter) prefetchWorkers(want int) int {
	if l == nil || want <= 1 {
		return want
	}
	active := l.prefetches.Load()
	if active < 1 {
		active = 1
	}
	share := int64(cap(l.slots)-l.readReserve()) / active
	if share < 1 {
		share = 1
	}
	if int64(want) > share {
		return int(share)
	}
	return want
}

// release libera un hueco reservado con acquire.
func (l *Limiter) release() {
	if l == nil {
		return
	}
	<-l.slots
}

// inUse devuelve las descargas en curso.
func (l *Limiter) inUse() int {
	if l == nil {
		return 0
	}
	return len(l.slots)
}

// startPrefetcher reserva una de las goroutines de precarga globales.
func (l *Limiter) startPrefetcher() bool {
	if l == nil {
		return true
	}
	if l.prefetches.Add(1) > l.maxPrefetches {
		l.prefetches.Add(-1)
		l.stats.skipped.Add(1)
		return false
	}
	return true
}

// stopPrefetcher libera la reserva de startPrefetcher.
func (l *Limiter) stopPrefetcher() {
	if l == nil {
		return
	}
	l.prefetches.Add(-1)
}

// recordDownload anota un chunk descargado de Telegram.
func (l *Limiter) recordDownload(prefetch bool, n int) {
	if l == nil {
		return
	}
	if prefetch {
		l.stats.prefetchChunks.Add(1)
	} else {
		l.stats.readChunks.Add(1)
	}
	l.stats.bytes.Add(int64(n))
}

// LogStats registra cada interval un resumen INFO de las descargas, solo si
// hubo actividad, hasta que se cancele ctx.
func (l *Limiter) LogStats(ctx context.Context, interval time.Duration) {
	if l == nil || interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.logStats(interval)
		}
	}
}

func (l *Limiter) logStats(interval time.Duration) {
	read := l.stats.readChunks.Swap(0)
	prefetch := l.stats.prefetchChunks.Swap(0)
	bytes := l.stats.bytes.Swap(0)
	skipped := l.stats.skipped.Swap(0)
	if read == 0 && prefetch == 0 && skipped == 0 {
		return
	}
	slog.Info("Resumen de descargas de Telegram",
		"periodo", interval,
		"chunks_lectura", read,
		"chunks_precarga", prefetch,
		"mb", bytes/(1024*1024),
		"precargas_omitidas_por_limite", skipped,
		"max_descargas_simultaneas", cap(l.slots))
}
