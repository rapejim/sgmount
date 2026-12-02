package telegram

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// defaultReadyTimeout es el tiempo máximo que una lectura espera a que el
// cliente de Telegram esté listo cuando no se configura otro valor.
const defaultReadyTimeout = 30 * time.Second

// ErrNotReady indica que el cliente de Telegram no está disponible: o bien no
// terminó de conectarse a tiempo, o bien el arranque falló o la sesión terminó.
// Los errores concretos se envuelven junto a este valor.
var ErrNotReady = errors.New("cliente Telegram no listo")

// readyState representa una generación de readiness. Se publica una sola vez:
// la escritura de err ocurre antes del cierre de done, por lo que cualquier
// lector que haya observado done cerrado puede leer err sin más sincronización.
type readyState struct {
	done chan struct{}
	once sync.Once
	err  error
}

func newReadyState() *readyState {
	return &readyState{done: make(chan struct{})}
}

// publish fija el resultado de esta generación. Solo la primera llamada tiene efecto.
func (s *readyState) publish(err error) {
	s.once.Do(func() {
		s.err = err
		close(s.done)
	})
}

// result devuelve nil si la generación terminó correctamente, o el error
// publicado envuelto junto a ErrNotReady. Solo debe llamarse con done cerrado.
func (s *readyState) result() error {
	if s.err != nil {
		return fmt.Errorf("%w: %w", ErrNotReady, s.err)
	}
	return nil
}

// readiness sincroniza el arranque del cliente con los lectores concurrentes
// (FUSE). Su valor cero es utilizable.
//
// Una generación empieza pendiente y pasa a lista (publish(nil)) o fallida
// (publish(err)). reset inicia una generación nueva tras una generación ya
// publicada, y fail invalida una generación que estaba lista.
type readiness struct {
	mu      sync.Mutex
	state   *readyState
	timeout time.Duration
}

func (r *readiness) current() *readyState {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state == nil {
		r.state = newReadyState()
	}
	return r.state
}

// publish fija el resultado de la generación actual (solo la primera vez).
func (r *readiness) publish(err error) {
	r.current().publish(err)
}

// fail marca la sesión como perdida. Si la generación actual está pendiente,
// se publica con err; si ya estaba lista, se sustituye por una generación
// fallida, de modo que las lecturas posteriores fallen rápido en lugar de usar
// una conexión terminada. Si ya había fallado, conserva el error original.
func (r *readiness) fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state == nil {
		r.state = newReadyState()
	}
	select {
	case <-r.state.done:
		if r.state.err == nil {
			r.state = newReadyState()
			r.state.publish(err)
		}
	default:
		r.state.publish(err)
	}
}

// reset inicia una generación nueva si la actual ya estaba publicada. Si sigue
// pendiente no hace nada, para no abandonar a quienes ya la esperan.
func (r *readiness) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state == nil {
		return
	}
	select {
	case <-r.state.done:
		r.state = newReadyState()
	default:
	}
}

// setTimeout configura el tiempo máximo de wait. Un valor <= 0 restaura el valor por defecto.
func (r *readiness) setTimeout(d time.Duration) {
	r.mu.Lock()
	r.timeout = d
	r.mu.Unlock()
}

func (r *readiness) waitTimeout() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.timeout <= 0 {
		return defaultReadyTimeout
	}
	return r.timeout
}

// isReady informa sin bloquear de si la generación actual está lista y sin error.
func (r *readiness) isReady() bool {
	state := r.current()
	select {
	case <-state.done:
		return state.err == nil
	default:
		return false
	}
}

// wait bloquea hasta que la generación actual se publique, el contexto se
// cancele o venza el timeout. Devuelve nil solo si el cliente está listo.
func (r *readiness) wait(ctx context.Context) error {
	state := r.current()
	timeout := r.waitTimeout()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-state.done:
		return state.result()
	case <-timer.C:
		return fmt.Errorf("%w: tiempo de espera agotado (%s) esperando la conexión con Telegram", ErrNotReady, timeout)
	case <-ctx.Done():
		// Si el estado se publicó a la vez que se canceló el contexto, se
		// prefiere el resultado publicado (p. ej. el error real de arranque).
		select {
		case <-state.done:
			return state.result()
		default:
		}
		return ctx.Err()
	}
}
