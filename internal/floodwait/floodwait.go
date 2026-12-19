// Package floodwait reúne lo necesario para acotar las esperas por FLOOD_WAIT
// de Telegram:
//
//   - Error y ErrExceeded: el error que devuelve una petición cuando la espera
//     que pide Telegram no cabe en el tope disponible.
//   - Gate: recuerda hasta cuándo dura el último FLOOD_WAIT para rechazar en el
//     acto las peticiones nuevas que no puedan esperar tanto.
//   - Marcas de contexto: WithoutWait (la petición no debe esperar, p. ej. la
//     precarga) y WithStart (instante en que empezó la lectura, para que el tope
//     se aplique a la lectura completa y no a cada bloque por separado).
package floodwait

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrExceeded indica que una petición no se completó porque Telegram exigía
// esperar más de lo permitido. Se comprueba con errors.Is.
var ErrExceeded = errors.New("FLOOD_WAIT de Telegram supera el tope de espera")

// Error describe un FLOOD_WAIT que no se esperó.
type Error struct {
	// Wait es la espera pendiente que pedía Telegram.
	Wait time.Duration
	// Budget es lo que quedaba del tope cuando se tomó la decisión.
	Budget time.Duration
	// Skipped indica que la petición no admitía esperas (WithoutWait). Quien
	// comparta la descarga y sí pueda esperar debe reintentarla por su cuenta.
	Skipped bool
	// Err es el error original de Telegram, si lo hubo.
	Err error
}

func (e *Error) Error() string {
	if e.Skipped {
		return fmt.Sprintf("%s: la petición no admite esperas (espera pendiente %s)", ErrExceeded, e.Wait)
	}
	return fmt.Sprintf("%s: espera pendiente %s, tope disponible %s", ErrExceeded, e.Wait, e.Budget)
}

// Is permite errors.Is(err, ErrExceeded).
func (e *Error) Is(target error) bool { return target == ErrExceeded }

// Unwrap expone el error original de Telegram.
func (e *Error) Unwrap() error { return e.Err }

// IsSkipped informa de si err es un FLOOD_WAIT que no se esperó solo porque la
// petición no admitía esperas, o un error temporal que esa petición cedió sin
// reintentar (Defer).
func IsSkipped(err error) bool {
	var floodErr *Error
	if errors.As(err, &floodErr) && floodErr.Skipped {
		return true
	}
	var deferred *deferredError
	return errors.As(err, &deferred)
}

// deferredError es un error temporal que una petición sin esperas (precarga)
// no reintentó: quien comparta la descarga y pueda esperar debe reintentarla.
type deferredError struct{ err error }

func (e *deferredError) Error() string {
	return e.err.Error() + " (la petición no admite esperas para reintentarlo)"
}

func (e *deferredError) Unwrap() error { return e.err }

// Defer marca err como un error temporal que no se reintentó porque la
// petición no admitía esperas. IsSkipped y RetryableBy lo reconocen.
func Defer(err error) error {
	if err == nil {
		return nil
	}
	return &deferredError{err: err}
}

// RetryableBy informa de si quien llama con ctx debe reintentar como líder una
// descarga compartida que terminó con err: el líder no esperó porque no podía
// (precarga), pero ctx sí admite esperar y sigue vivo.
func RetryableBy(ctx context.Context, err error) bool {
	return ctx.Err() == nil && WaitAllowed(ctx) && IsSkipped(err)
}

type noWaitKey struct{}
type startKey struct{}
type maxWaitKey struct{}

// WithMaxWait marca ctx para que las peticiones hechas con él esperen solo los
// FLOOD_WAIT de menos de d: con uno de d o más fallan en el acto con un *Error
// (sin Skipped), para que quien llama pueda pedir el dato por otra vía.
func WithMaxWait(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, maxWaitKey{}, d)
}

// WithoutWait marca ctx para que las peticiones hechas con él no esperen
// ningún FLOOD_WAIT y fallen en el acto con un *Error con Skipped = true.
func WithoutWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, noWaitKey{}, true)
}

// WaitAllowed informa de si ctx admite esperar un FLOOD_WAIT.
func WaitAllowed(ctx context.Context) bool {
	noWait, _ := ctx.Value(noWaitKey{}).(bool)
	return !noWait
}

// WithStart registra en ctx el instante en que empezó la operación, salvo que
// ya hubiera uno: así el tope se cuenta desde el principio de la lectura,
// aunque esta descargue varios bloques.
func WithStart(ctx context.Context, start time.Time) context.Context {
	if _, ok := Start(ctx); ok {
		return ctx
	}
	return context.WithValue(ctx, startKey{}, start)
}

// Start devuelve el instante registrado con WithStart.
func Start(ctx context.Context) (time.Time, bool) {
	start, ok := ctx.Value(startKey{}).(time.Time)
	return start, ok
}

// Gate recuerda hasta cuándo dura el último FLOOD_WAIT recibido. Su valor cero
// es utilizable y es seguro para uso concurrente.
type Gate struct {
	mu    sync.Mutex
	until time.Time
	now   func() time.Time // para tests; nil = time.Now
}

func (g *Gate) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

// Note registra un FLOOD_WAIT de duración wait recibido ahora. Nunca acorta un
// FLOOD_WAIT anterior más largo.
func (g *Gate) Note(wait time.Duration) {
	if wait <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if until := g.clock().Add(wait); until.After(g.until) {
		g.until = until
	}
}

// Remaining devuelve cuánto queda del FLOOD_WAIT activo (0 si no hay ninguno).
func (g *Gate) Remaining() time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if remaining := g.until.Sub(g.clock()); remaining > 0 {
		return remaining
	}
	return 0
}

// Admit decide si una petición puede lanzarse ahora. Si no hay FLOOD_WAIT
// activo devuelve nil sin esperar. Si lo hay:
//
//   - con ctx marcado WithoutWait, devuelve un *Error con Skipped = true;
//   - con ctx marcado WithMaxWait y una espera pendiente de ese valor o más,
//     devuelve un *Error sin esperar;
//   - si la espera pendiente supera deadline, devuelve un *Error sin esperar
//     (no tiene sentido dormir para fallar después);
//   - si no, espera lo pendiente (cancelable con ctx) y vuelve a comprobar.
func (g *Gate) Admit(ctx context.Context, deadline time.Time) error {
	for {
		remaining := g.Remaining()
		if remaining <= 0 {
			return nil
		}
		if !WaitAllowed(ctx) {
			return &Error{Wait: remaining, Skipped: true}
		}
		if limit, ok := ctx.Value(maxWaitKey{}).(time.Duration); ok && remaining >= limit {
			return &Error{Wait: remaining, Budget: limit}
		}
		now := g.clock()
		if now.Add(remaining).After(deadline) {
			budget := deadline.Sub(now)
			if budget < 0 {
				budget = 0
			}
			return &Error{Wait: remaining, Budget: budget}
		}
		if err := Sleep(ctx, remaining); err != nil {
			return err
		}
	}
}

// Sleep espera d o hasta que ctx se cancele.
func Sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
