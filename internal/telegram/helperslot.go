package telegram

import (
	"context"
	"sync"
)

// helperSlot son los turnos de descarga de un bot ayudante: tantos
// upload.getFile a la vez como indique limit (downloadParallelism). Las lecturas en primer plano pasan por delante de la precarga, de modo
// que una lectura (p. ej. tras un salto) no se queda en cola detrás de los
// chunks que precargan otros ficheros con el mismo bot. El valor cero es válido.
type helperSlot struct {
	mu       sync.Mutex
	held     int
	reads    []chan struct{}
	prefetch []chan struct{}
}

// acquire espera el turno. read indica si es una lectura en primer plano. Si
// ctx se cancela antes, devuelve su error sin quedarse con el turno.
func (s *helperSlot) acquire(ctx context.Context, read bool, limit int) error {
	s.mu.Lock()
	if s.held < limit {
		s.held++
		s.mu.Unlock()
		return nil
	}
	ch := make(chan struct{})
	if read {
		s.reads = append(s.reads, ch)
	} else {
		s.prefetch = append(s.prefetch, ch)
	}
	s.mu.Unlock()
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		if s.remove(ch) {
			s.mu.Unlock()
			return ctx.Err()
		}
		s.mu.Unlock()
		// El turno llegó a la vez que la cancelación: se cede al siguiente.
		s.release(limit)
		return ctx.Err()
	}
}

// remove quita ch de las colas; devuelve false si ya recibió el turno.
func (s *helperSlot) remove(ch chan struct{}) bool {
	for _, queue := range []*[]chan struct{}{&s.reads, &s.prefetch} {
		for i, waiting := range *queue {
			if waiting == ch {
				*queue = append((*queue)[:i], (*queue)[i+1:]...)
				return true
			}
		}
	}
	return false
}

// release libera un turno y lo cede a la primera lectura en espera, o si no hay
// ninguna, a la primera precarga. Si limit ha bajado, no lo cede hasta que
// queden menos turnos ocupados que limit.
func (s *helperSlot) release(limit int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held--
	for s.held < limit {
		queue := &s.reads
		if len(*queue) == 0 {
			queue = &s.prefetch
		}
		if len(*queue) == 0 {
			return
		}
		next := (*queue)[0]
		*queue = (*queue)[1:]
		s.held++
		close(next)
	}
}
