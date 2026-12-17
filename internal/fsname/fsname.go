// Package fsname convierte nombres elegidos por terceros (títulos de temas y
// nombres de fichero de Telegram) en nombres de entrada de directorio válidos y
// únicos para el montaje FUSE (SGM-012).
//
// Quien sube contenido al grupo controla DocumentAttributeFilename.FileName y
// ForumTopic.Title. Publicarlos tal cual rompe el listado: un nombre con "/",
// NUL, "." o ".." o de más de 255 bytes no es una entrada válida, y dos
// entradas con el mismo nombre en un directorio dejan una inaccesible. Este
// paquete no construye rutas del host: solo nombres de entrada FUSE.
package fsname

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxNameBytes es la longitud máxima de un nombre de entrada en Linux (NAME_MAX).
const MaxNameBytes = 255

// maxExtBytes limita lo que se trata como extensión al recortar: una
// "extensión" más larga es parte del nombre y puede recortarse.
const maxExtBytes = 32

// replacement sustituye cada carácter no válido o peligroso.
const replacement = '_'

// Sanitize devuelve un nombre de entrada válido para name: sustituye "/", NUL,
// los caracteres de control, los de control bidireccional (que permiten
// disfrazar la extensión) y los bytes UTF-8 inválidos por "_", recorta los
// espacios de los extremos y limita el resultado a MaxNameBytes sin cortar un
// carácter UTF-8, conservando la extensión si keepExt es true. Si el resultado
// queda vacío o es "." o "..", devuelve fallback, que debe ser ya válido.
func Sanitize(name, fallback string, keepExt bool) string {
	var b strings.Builder
	b.Grow(len(name))
	for i := 0; i < len(name); {
		r, size := utf8.DecodeRuneInString(name[i:])
		i += size
		if r == utf8.RuneError && size <= 1 {
			b.WriteRune(replacement)
			continue
		}
		if r == '/' || unicode.IsControl(r) || isBidiControl(r) {
			b.WriteRune(replacement)
			continue
		}
		b.WriteRune(r)
	}
	clean := strings.TrimSpace(b.String())
	if clean == "" || clean == "." || clean == ".." {
		return fallback
	}
	return truncate(clean, MaxNameBytes, keepExt)
}

// WithSuffix añade suffix al final de name (antes de la extensión si keepExt
// es true) recortando lo necesario para no superar MaxNameBytes. name debe
// venir ya saneado.
func WithSuffix(name, suffix string, keepExt bool) string {
	base, ext := name, ""
	if keepExt {
		base, ext = splitExt(name)
	}
	room := MaxNameBytes - len(suffix) - len(ext)
	if room < 0 {
		room = 0
	}
	return cutUTF8(base, room) + suffix + ext
}

// Item es una entrada candidata a un directorio.
type Item struct {
	// Raw es el nombre tal cual lo publica Telegram.
	Raw string
	// Fallback sustituye un nombre que queda vacío, "." o ".." tras sanear.
	Fallback string
	// Order fija qué entrada conserva el nombre en una colisión (la menor) y el
	// orden en que se resuelven las demás. Debe ser estable entre
	// sincronizaciones, p. ej. el ID del mensaje o del tema.
	Order int64
	// Tiebreak desempata dos entradas con el mismo Order (p. ej. el Document ID).
	Tiebreak int64
	// Suffix distingue la entrada en una colisión, p. ej. " (1234)".
	Suffix string
}

// Assign devuelve un nombre válido y único para cada item, en el mismo orden.
// Ningún nombre devuelto coincide con uno de reserved (nombres ya ocupados en
// el mismo directorio). keepExt conserva la extensión al recortar y al añadir
// sufijos (ficheros), y debe ser false para carpetas.
//
// El resultado depende solo del conjunto de items, no de su orden: en cada
// grupo de nombres iguales tras sanear, la entrada con menor (Order, Tiebreak)
// conserva el nombre y las demás reciben su Suffix. Así una entrada nueva con
// un nombre repetido no renombra la que ya estaba (Plex no la pierde).
func Assign(items []Item, reserved map[string]bool, keepExt bool) []string {
	names := make([]string, len(items))
	for i, item := range items {
		names[i] = Sanitize(item.Raw, item.Fallback, keepExt)
	}

	order := make([]int, len(items))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		ia, ib := items[order[a]], items[order[b]]
		if ia.Order != ib.Order {
			return ia.Order < ib.Order
		}
		if ia.Tiebreak != ib.Tiebreak {
			return ia.Tiebreak < ib.Tiebreak
		}
		return names[order[a]] < names[order[b]]
	})

	used := make(map[string]bool, len(items)+len(reserved))
	for name := range reserved {
		used[name] = true
	}
	result := make([]string, len(items))
	assigned := make([]bool, len(items))
	// Primera pasada: el primero de cada grupo conserva su nombre saneado.
	// Los nombres saneados de grupos distintos son distintos entre sí, así que
	// solo pueden chocar con un nombre reservado.
	for _, i := range order {
		if used[names[i]] {
			continue
		}
		used[names[i]] = true
		result[i] = names[i]
		assigned[i] = true
	}
	// Segunda pasada, en orden estable: el resto recibe su sufijo y, si aun así
	// choca (p. ej. con un fichero llamado literalmente "x (5).mkv"), un
	// contador adicional.
	for _, i := range order {
		if assigned[i] {
			continue
		}
		suffix := items[i].Suffix
		candidate := WithSuffix(names[i], suffix, keepExt)
		for n := 2; used[candidate]; n++ {
			candidate = WithSuffix(names[i], fmt.Sprintf("%s (%d)", suffix, n), keepExt)
		}
		used[candidate] = true
		result[i] = candidate
	}
	return result
}

// isBidiControl indica los caracteres de control bidireccional (U+202A-U+202E,
// U+2066-U+2069, U+200E, U+200F, U+061C), que permiten que "pelicula<U+202E>vkm.exe"
// se vea como "pelicula.exe" invertido.
func isBidiControl(r rune) bool {
	switch {
	case r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069:
		return true
	case r == 0x200E, r == 0x200F, r == 0x061C:
		return true
	}
	return false
}

// truncate limita name a max bytes sin cortar un carácter UTF-8. Si keepExt
// es true y la extensión es razonable, recorta la base y conserva la extensión.
func truncate(name string, max int, keepExt bool) string {
	if len(name) <= max {
		return name
	}
	if keepExt {
		base, ext := splitExt(name)
		if ext != "" && len(ext) < max {
			return cutUTF8(base, max-len(ext)) + ext
		}
	}
	return cutUTF8(name, max)
}

// splitExt separa la extensión (".mkv") si existe y no es demasiado larga. Un
// nombre que es solo extensión (".mkv") no tiene base que separar.
func splitExt(name string) (string, string) {
	ext := filepath.Ext(name)
	if ext == "" || ext == name || len(ext) > maxExtBytes {
		return name, ""
	}
	return name[:len(name)-len(ext)], ext
}

// cutUTF8 devuelve el prefijo más largo de s de como mucho max bytes que no
// corta un carácter UTF-8.
func cutUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
