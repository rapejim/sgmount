package fsname

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// validEntryName comprueba lo que exige el kernel a un nombre de entrada.
func validEntryName(t *testing.T, name string) {
	t.Helper()
	if name == "" || name == "." || name == ".." {
		t.Fatalf("nombre inválido %q", name)
	}
	if len(name) > MaxNameBytes {
		t.Fatalf("nombre de %d bytes, máximo %d: %q", len(name), MaxNameBytes, name)
	}
	if strings.ContainsAny(name, "/\x00") {
		t.Fatalf("nombre con '/' o NUL: %q", name)
	}
	if !utf8.ValidString(name) {
		t.Fatalf("nombre con UTF-8 inválido: %q", name)
	}
}

func TestSanitizeHostileNames(t *testing.T) {
	cases := []struct {
		name, raw, want string
	}{
		{"normal", "Pelicula (2020).mkv", "Pelicula (2020).mkv"},
		{"barra", "../../etc/passwd.mkv", ".._.._etc_passwd.mkv"},
		{"solo barra", "/", "_"},
		{"NUL", "a\x00b.mkv", "a_b.mkv"},
		{"controles", "a\nb\tc\x7f\u0085.mkv", "a_b_c__.mkv"},
		{"bidi", "peli\u202evkm.exe", "peli_vkm.exe"},
		{"utf8 inválido", "a\xffb.mkv", "a_b.mkv"},
		{"punto", ".", "FALLBACK"},
		{"dos puntos", "..", "FALLBACK"},
		{"vacío", "", "FALLBACK"},
		{"espacios", "   ", "FALLBACK"},
		{"dos puntos con espacios", " .. ", "FALLBACK"},
		{"emoji", "Serie 🎬 – T1", "Serie 🎬 – T1"},
		{"tres puntos", "...", "..."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Sanitize(tc.raw, "FALLBACK", true)
			if got != tc.want {
				t.Fatalf("Sanitize(%q) = %q, se esperaba %q", tc.raw, got, tc.want)
			}
			validEntryName(t, got)
		})
	}
}

func TestSanitizeTruncatesWithoutBreakingUTF8(t *testing.T) {
	// "ñ" ocupa 2 bytes: 300 de ellas son 600 bytes.
	long := strings.Repeat("ñ", 300) + ".mkv"
	got := Sanitize(long, "x", true)
	validEntryName(t, got)
	if !strings.HasSuffix(got, ".mkv") {
		t.Fatalf("el recorte debe conservar la extensión: %q", got)
	}
	if len(got) < MaxNameBytes-1 {
		t.Fatalf("recorte excesivo: %d bytes", len(got))
	}

	folder := Sanitize(strings.Repeat("€", 200), "x", false)
	validEntryName(t, folder)

	// Una "extensión" enorme no se conserva: se recorta como el resto.
	weird := Sanitize("a."+strings.Repeat("b", 400), "x", true)
	validEntryName(t, weird)
}

func TestWithSuffixStaysWithinLimit(t *testing.T) {
	name := Sanitize(strings.Repeat("a", 300)+".mkv", "x", true)
	got := WithSuffix(name, " (123456789)", true)
	validEntryName(t, got)
	if !strings.HasSuffix(got, " (123456789).mkv") {
		t.Fatalf("WithSuffix() = %q, debe acabar en sufijo + extensión", got)
	}
	if got := WithSuffix("Temporada 1.5", " (7)", false); got != "Temporada 1.5 (7)" {
		t.Fatalf("WithSuffix(carpeta) = %q", got)
	}
}

func TestAssignDeduplicatesDeterministically(t *testing.T) {
	items := []Item{
		{Raw: "peli.mkv", Fallback: "f3", Order: 30, Suffix: " (30)"},
		{Raw: "peli.mkv", Fallback: "f1", Order: 10, Suffix: " (10)"},
		{Raw: "peli (20).mkv", Fallback: "f9", Order: 90, Suffix: " (90)"},
		{Raw: "peli.mkv", Fallback: "f2", Order: 20, Suffix: " (20)"},
		{Raw: "a/b.mkv", Fallback: "f4", Order: 40, Suffix: " (40)"},
		{Raw: "a_b.mkv", Fallback: "f5", Order: 50, Suffix: " (50)"},
		{Raw: "..", Fallback: "file_6", Order: 60, Suffix: " (60)"},
	}
	want := []string{"peli (30).mkv", "peli.mkv", "peli (20).mkv", "peli (20) (2).mkv", "a_b.mkv", "a_b (50).mkv", "file_6"}
	got := Assign(items, nil, true)
	assertNames(t, got, want)

	// El resultado no depende del orden de entrada.
	reversed := make([]Item, len(items))
	for i := range items {
		reversed[len(items)-1-i] = items[i]
	}
	gotReversed := Assign(reversed, nil, true)
	for i := range items {
		if gotReversed[len(items)-1-i] != got[i] {
			t.Fatalf("Assign depende del orden: %q frente a %q", gotReversed[len(items)-1-i], got[i])
		}
	}
}

func TestAssignRespectsReservedNames(t *testing.T) {
	items := []Item{{Raw: "Saga", Fallback: "x", Order: 5, Suffix: " (5)"}}
	got := Assign(items, map[string]bool{"Saga": true}, true)
	assertNames(t, got, []string{"Saga (5)"})
}

func assertNames(t *testing.T, got, want []string) {
	t.Helper()
	seen := make(map[string]bool, len(got))
	for i, name := range got {
		validEntryName(t, name)
		if seen[name] {
			t.Fatalf("nombre repetido %q en %q", name, got)
		}
		seen[name] = true
		if name != want[i] {
			t.Fatalf("nombre %d = %q, se esperaba %q (todos: %q)", i, name, want[i], got)
		}
	}
}
