package floodwait

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestErrorIsExceededAndUnwrapsCause(t *testing.T) {
	cause := errors.New("rpc error code 420: FLOOD_WAIT (3600)")
	err := error(&Error{Wait: time.Hour, Budget: time.Minute, Err: cause})
	if !errors.Is(err, ErrExceeded) {
		t.Fatal("errors.Is(err, ErrExceeded) = false")
	}
	if !errors.Is(err, cause) {
		t.Fatal("el error original de Telegram no es accesible con errors.Is")
	}
	if IsSkipped(err) {
		t.Fatal("un tope agotado no es una espera omitida")
	}
}

func TestContextMarks(t *testing.T) {
	ctx := context.Background()
	if !WaitAllowed(ctx) {
		t.Fatal("un contexto sin marcar debe admitir esperas")
	}
	if WaitAllowed(WithoutWait(ctx)) {
		t.Fatal("WithoutWait debe impedir las esperas")
	}

	first := time.Unix(100, 0)
	ctx = WithStart(ctx, first)
	ctx = WithStart(ctx, time.Unix(200, 0))
	if got, ok := Start(ctx); !ok || !got.Equal(first) {
		t.Fatalf("Start() = (%v, %v); WithStart no debe sobrescribir el inicio original %v", got, ok, first)
	}
}

func TestRetryableBy(t *testing.T) {
	skipped := &Error{Wait: time.Second, Skipped: true}
	exceeded := &Error{Wait: time.Hour}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	cases := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"lector que puede esperar tras precarga omitida", context.Background(), skipped, true},
		{"otra precarga tras precarga omitida", WithoutWait(context.Background()), skipped, false},
		{"tope agotado", context.Background(), exceeded, false},
		{"contexto cancelado", cancelled, skipped, false},
		{"otro error", context.Background(), errors.New("x"), false},
	}
	for _, tc := range cases {
		if got := RetryableBy(tc.ctx, tc.err); got != tc.want {
			t.Errorf("%s: RetryableBy() = %v, se esperaba %v", tc.name, got, tc.want)
		}
	}
}

// fakeClock es un reloj controlado por el test.
type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }

func TestGateNoteKeepsLongestWait(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1000, 0)}
	gate := &Gate{now: clock.Now}
	if gate.Remaining() != 0 {
		t.Fatal("una Gate nueva no debe tener FLOOD_WAIT activo")
	}
	gate.Note(100 * time.Second)
	gate.Note(10 * time.Second)
	if got := gate.Remaining(); got != 100*time.Second {
		t.Fatalf("Remaining() = %s, se esperaba 100s: un FLOOD_WAIT corto no debe acortar uno largo", got)
	}
	clock.now = clock.now.Add(40 * time.Second)
	if got := gate.Remaining(); got != 60*time.Second {
		t.Fatalf("Remaining() = %s, se esperaba 60s", got)
	}
	clock.now = clock.now.Add(time.Hour)
	if got := gate.Remaining(); got != 0 {
		t.Fatalf("Remaining() = %s, se esperaba 0 tras expirar", got)
	}
}

func TestGateAdmitRejectsWaitBeyondDeadlineWithoutSleeping(t *testing.T) {
	gate := &Gate{}
	gate.Note(time.Hour)
	started := time.Now()
	err := gate.Admit(context.Background(), time.Now().Add(time.Minute))
	if !errors.Is(err, ErrExceeded) {
		t.Fatalf("Admit() = %v, se esperaba ErrExceeded", err)
	}
	if IsSkipped(err) {
		t.Fatal("un lector que puede esperar no debe recibir una espera omitida")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("Admit() tardó %s: debe rechazar sin dormir", elapsed)
	}
}

func TestGateAdmitSkipsWhenContextForbidsWaiting(t *testing.T) {
	gate := &Gate{}
	gate.Note(time.Second)
	err := gate.Admit(WithoutWait(context.Background()), time.Now().Add(time.Hour))
	if !IsSkipped(err) {
		t.Fatalf("Admit() = %v, se esperaba una espera omitida", err)
	}
}

func TestGateAdmitWaitsWhenItFits(t *testing.T) {
	gate := &Gate{}
	gate.Note(30 * time.Millisecond)
	started := time.Now()
	if err := gate.Admit(context.Background(), time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("Admit() = %v, se esperaba nil", err)
	}
	if elapsed := time.Since(started); elapsed < 20*time.Millisecond {
		t.Fatalf("Admit() volvió en %s: debía esperar el FLOOD_WAIT pendiente", elapsed)
	}
}

func TestGateAdmitHonorsContextCancellation(t *testing.T) {
	gate := &Gate{}
	gate.Note(time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := gate.Admit(ctx, time.Now().Add(2*time.Hour)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Admit() = %v, se esperaba context.Canceled", err)
	}
}

func TestGateAdmitWithoutActiveFloodWaitReturnsImmediately(t *testing.T) {
	var gate Gate
	if err := gate.Admit(WithoutWait(context.Background()), time.Now()); err != nil {
		t.Fatalf("Admit() = %v, se esperaba nil", err)
	}
}

func TestDeferIsSkipped(t *testing.T) {
	base := errors.New("rpc error code -503: Timeout")
	err := Defer(base)
	if !IsSkipped(err) || !errors.Is(err, base) {
		t.Fatalf("Defer(%v) debe reconocerse como cedido y envolver el original", base)
	}
	if RetryableBy(WithoutWait(context.Background()), err) {
		t.Fatal("otra precarga no debe reintentarlo")
	}
	if !RetryableBy(context.Background(), err) {
		t.Fatal("una lectura que puede esperar debe reintentarlo")
	}
	if Defer(nil) != nil {
		t.Fatal("Defer(nil) debe ser nil")
	}
}

// Con WithMaxWait se esperan los FLOOD_WAIT cortos y se rechazan en el acto
// los de ese valor o más, aunque quepan en el tope.
func TestGateAdmitMaxWait(t *testing.T) {
	gate := &Gate{}
	gate.Note(30 * time.Millisecond)
	ctx := WithMaxWait(context.Background(), 10*time.Second)
	if err := gate.Admit(ctx, time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("Admit() con espera corta = %v, se esperaba nil", err)
	}
	gate.Note(12 * time.Second)
	started := time.Now()
	err := gate.Admit(ctx, time.Now().Add(time.Minute))
	if !errors.Is(err, ErrExceeded) || IsSkipped(err) {
		t.Fatalf("Admit() con espera larga = %v, se esperaba ErrExceeded sin Skipped", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("Admit() tardó %s: debe rechazar sin dormir", elapsed)
	}
}
