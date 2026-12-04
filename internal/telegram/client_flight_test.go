package telegram

import (
	"errors"
	"testing"

	"github.com/rapejim/sgmount/internal/config"
)

// Si la descarga del líder entra en pánico, el pánico se propaga (lo recupera el
// borde FUSE o la precarga), pero el flight debe quedar liberado: sin esto la
// clave quedaba ocupada para siempre y toda lectura posterior de ese chunk se
// bloqueaba esperando un flight que nadie iba a cerrar.
func TestLeadChunkFlightPanicReleasesFlight(t *testing.T) {
	client := NewClient(&config.Config{})
	key := chunkRequestKey{fileID: 1, partIndex: 0, chunkSize: 1024}
	flight := &chunkFlight{done: make(chan struct{})}
	client.chunkFlights[key] = flight

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("el pánico debía propagarse a quien llama")
			}
		}()
		client.leadChunkFlight(key, flight, func() ([]byte, error) {
			panic("fallo simulado en la descarga")
		})
	}()

	select {
	case <-flight.done:
	default:
		t.Fatal("el flight no se cerró tras el pánico: los seguidores quedarían bloqueados")
	}
	if !errors.Is(flight.err, errChunkFetchAborted) {
		t.Fatalf("flight.err = %v, se esperaba errChunkFetchAborted", flight.err)
	}
	client.chunkMu.Lock()
	_, stillRegistered := client.chunkFlights[key]
	client.chunkMu.Unlock()
	if stillRegistered {
		t.Fatal("el flight sigue registrado: la clave quedaría envenenada")
	}
}

func TestLeadChunkFlightPublishesResultAndReleasesFlight(t *testing.T) {
	client := NewClient(&config.Config{})
	key := chunkRequestKey{fileID: 2, partIndex: 3, chunkSize: 1024}
	flight := &chunkFlight{done: make(chan struct{})}
	client.chunkFlights[key] = flight
	want := []byte{1, 2, 3}

	data, err := client.leadChunkFlight(key, flight, func() ([]byte, error) { return want, nil })
	if err != nil || len(data) != len(want) {
		t.Fatalf("leadChunkFlight() = (%v, %v), se esperaba (%v, nil)", data, err, want)
	}
	select {
	case <-flight.done:
	default:
		t.Fatal("el flight no se cerró")
	}
	if flight.err != nil || len(flight.data) != len(want) {
		t.Fatalf("flight = (%v, %v), se esperaba (%v, nil)", flight.data, flight.err, want)
	}
	client.chunkMu.Lock()
	_, stillRegistered := client.chunkFlights[key]
	client.chunkMu.Unlock()
	if stillRegistered {
		t.Fatal("el flight sigue registrado tras completarse")
	}
}

func TestLeadChunkFlightPublishesFetchError(t *testing.T) {
	client := NewClient(&config.Config{})
	key := chunkRequestKey{fileID: 3, partIndex: 0, chunkSize: 1024}
	flight := &chunkFlight{done: make(chan struct{})}
	client.chunkFlights[key] = flight
	fetchErr := errors.New("fallo de red")

	if _, err := client.leadChunkFlight(key, flight, func() ([]byte, error) { return nil, fetchErr }); !errors.Is(err, fetchErr) {
		t.Fatalf("leadChunkFlight() error = %v, se esperaba %v", err, fetchErr)
	}
	<-flight.done
	if !errors.Is(flight.err, fetchErr) {
		t.Fatalf("flight.err = %v, se esperaba el error de la descarga (no errChunkFetchAborted)", flight.err)
	}
}
