package cache

import (
	"fmt"
	"testing"

	"github.com/rapejim/sgmount/internal/model"
)

// Benchmarks de SGM-018: con 100 000 archivos, una búsqueda por nombre debe
// costar lo mismo que con 1 000 (búsqueda en mapa, no recorrido lineal).

func benchFiles(n, topicID int) []*model.FileItem {
	files := make([]*model.FileItem, n)
	for i := range files {
		files[i] = &model.FileItem{
			ID:        int64(i + 1),
			MessageID: i + 1,
			TopicID:   topicID,
			FileName:  fmt.Sprintf("Pelicula %06d (2024).mkv", i),
			FileSize:  1,
		}
	}
	return files
}

var benchSizes = []int{1_000, 100_000}

func BenchmarkLookupRootFileFlat(b *testing.B) {
	for _, n := range benchSizes {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			store := NewMetadataStore("")
			store.SyncFlatFiles(benchFiles(n, 0))
			name := fmt.Sprintf("Pelicula %06d (2024).mkv", n/2)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, ok := store.LookupRootFile(name); !ok {
					b.Fatal("no encontrado")
				}
			}
		})
	}
}

// Raíz sin índice plano: caché de modo shows publicada como movies.
func BenchmarkLookupRootFileFallback(b *testing.B) {
	for _, n := range benchSizes {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			store := NewMetadataStore("")
			store.SyncState([]*model.Topic{{ID: 7, Title: "Tema"}}, map[int][]*model.FileItem{7: benchFiles(n, 7)})
			name := fmt.Sprintf("Pelicula %06d (2024).mkv", n/2)
			if _, ok := store.LookupRootFile(name); !ok { // construye el índice
				b.Fatal("no encontrado")
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, ok := store.LookupRootFile(name); !ok {
					b.Fatal("no encontrado")
				}
			}
		})
	}
}

func BenchmarkGetFileByNameInTopic(b *testing.B) {
	for _, n := range benchSizes {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			store := NewMetadataStore("")
			store.SyncState([]*model.Topic{{ID: 7, Title: "Tema"}}, map[int][]*model.FileItem{7: benchFiles(n, 7)})
			name := fmt.Sprintf("Pelicula %06d (2024).mkv", n/2)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, ok := store.GetFileByNameInTopic(7, name); !ok {
					b.Fatal("no encontrado")
				}
			}
		})
	}
}

// El índice de la raíz sin índice plano coincide con RootFileEntries y se
// invalida cuando cambia el contenido.
func TestRootFallbackIndex(t *testing.T) {
	store := NewMetadataStore("")
	store.SyncState([]*model.Topic{{ID: 7, Title: "Tema"}}, map[int][]*model.FileItem{7: benchFiles(3, 7)})

	entries := store.RootFileEntries()
	if len(entries) != 3 {
		t.Fatalf("entradas = %d, quiero 3", len(entries))
	}
	for _, e := range entries {
		f, ok := store.LookupRootFile(e.Name)
		if !ok || f != e.File {
			t.Fatalf("LookupRootFile(%q) no coincide con RootFileEntries", e.Name)
		}
	}

	nuevo := &model.FileItem{ID: 99, MessageID: 99, TopicID: 7, FileName: "Nueva.mkv", FileSize: 1}
	store.SetFilesForTopic(7, append(store.GetFilesForTopic(7), nuevo))
	if f, ok := store.LookupRootFile("Nueva.mkv"); !ok || f != nuevo {
		t.Fatal("el índice de la raíz no se actualizó tras SetFilesForTopic")
	}
	if len(store.RootFileEntries()) != 4 {
		t.Fatal("RootFileEntries no se actualizó tras SetFilesForTopic")
	}
}
