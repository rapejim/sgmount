package telegram

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestReadinessWaitReturnsAfterPublish(t *testing.T) {
	var r readiness
	result := make(chan error, 1)
	go func() { result <- r.wait(context.Background()) }()

	r.publish(nil)

	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("wait() = %v, se esperaba nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wait() no volvió tras publicar el estado")
	}
	if !r.isReady() {
		t.Fatal("isReady() = false tras publicar nil")
	}
}

func TestReadinessWaitTimeout(t *testing.T) {
	var r readiness
	r.setTimeout(10 * time.Millisecond)

	err := r.wait(context.Background())
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("wait() = %v, se esperaba ErrNotReady", err)
	}
	if r.isReady() {
		t.Fatal("isReady() = true sin haber publicado")
	}
}

func TestReadinessWaitHonorsContext(t *testing.T) {
	var r readiness
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	err := r.wait(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait() = %v, se esperaba context.DeadlineExceeded", err)
	}
}

func TestReadinessPublishedErrorWrapsCause(t *testing.T) {
	var r readiness
	cause := errors.New("autenticación fallida")
	r.publish(cause)

	err := r.wait(context.Background())
	if !errors.Is(err, ErrNotReady) || !errors.Is(err, cause) {
		t.Fatalf("wait() = %v, se esperaba ErrNotReady envolviendo la causa", err)
	}
	if r.isReady() {
		t.Fatal("isReady() = true con un error de arranque publicado")
	}
}

func TestReadinessPrefersPublishedResultOverCancelledContext(t *testing.T) {
	var r readiness
	cause := errors.New("autenticación fallida")
	r.publish(cause)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for i := 0; i < 100; i++ {
		if err := r.wait(ctx); !errors.Is(err, cause) {
			t.Fatalf("wait() = %v, se esperaba el error publicado aunque el contexto esté cancelado", err)
		}
	}
}

func TestReadinessPublishOnlyOncePerGeneration(t *testing.T) {
	var r readiness
	r.publish(nil)
	r.publish(errors.New("tardío"))

	if err := r.wait(context.Background()); err != nil {
		t.Fatalf("wait() = %v; la segunda publicación no debería tener efecto", err)
	}
}

func TestReadinessResetStartsNewGeneration(t *testing.T) {
	var r readiness
	r.publish(errors.New("primer intento fallido"))

	r.reset()
	if r.isReady() {
		t.Fatal("isReady() = true justo después de reset")
	}

	r.publish(nil)
	if err := r.wait(context.Background()); err != nil {
		t.Fatalf("wait() = %v tras reiniciar y publicar nil", err)
	}
}

func TestReadinessResetKeepsPendingGeneration(t *testing.T) {
	var r readiness
	result := make(chan error, 1)
	go func() { result <- r.wait(context.Background()) }()

	// La generación sigue pendiente: reset no debe abandonar a quien la espera.
	r.reset()
	r.publish(nil)

	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("wait() = %v, se esperaba nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wait() no volvió tras publicar después de reset")
	}
}

func TestReadinessFailInvalidatesReadyGeneration(t *testing.T) {
	var r readiness
	r.publish(nil)
	cause := errors.New("sesión terminada")

	r.fail(cause)

	if r.isReady() {
		t.Fatal("isReady() = true tras fail")
	}
	if err := r.wait(context.Background()); !errors.Is(err, cause) {
		t.Fatalf("wait() = %v, se esperaba el error de fail", err)
	}
}

func TestReadinessFailKeepsOriginalError(t *testing.T) {
	var r readiness
	original := errors.New("fallo original")
	r.publish(original)

	r.fail(errors.New("otro fallo"))

	if err := r.wait(context.Background()); !errors.Is(err, original) {
		t.Fatalf("wait() = %v, se esperaba conservar el error original", err)
	}
}

func TestReadinessFailPublishesPendingGeneration(t *testing.T) {
	var r readiness
	cause := errors.New("se detuvo antes de estar listo")

	r.fail(cause)

	if err := r.wait(context.Background()); !errors.Is(err, cause) {
		t.Fatalf("wait() = %v, se esperaba el error de fail", err)
	}
}

// Los datos escritos antes de publish deben ser visibles para todos los
// lectores que vuelven de wait. Con -race falla si falta el happens-before.
func TestReadinessPublishesWritesToConcurrentWaiters(t *testing.T) {
	var r readiness
	var value int
	const waiters = 8

	var wg sync.WaitGroup
	seen := make([]int, waiters)
	errs := make([]error, waiters)
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = r.wait(context.Background())
			seen[i] = value
		}(i)
	}

	value = 42
	r.publish(nil)
	wg.Wait()

	for i := 0; i < waiters; i++ {
		if errs[i] != nil {
			t.Fatalf("waiter %d: wait() = %v", i, errs[i])
		}
		if seen[i] != 42 {
			t.Fatalf("waiter %d vio %d, se esperaba 42", i, seen[i])
		}
	}
}
