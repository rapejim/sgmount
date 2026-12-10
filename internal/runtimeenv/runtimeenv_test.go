package runtimeenv

import (
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
)

func TestCheckWritableDir(t *testing.T) {
	dir := t.TempDir()
	if err := CheckWritableDir("caché", dir); err != nil {
		t.Fatalf("directorio escribible rechazado: %v", err)
	}

	missing := filepath.Join(dir, "no-existe")
	if err := CheckWritableDir("caché", missing); err == nil || !strings.Contains(err.Error(), "no existe") {
		t.Fatalf("se esperaba error de inexistencia, obtenido: %v", err)
	}

	file := filepath.Join(dir, "fichero")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckWritableDir("caché", file); err == nil || !strings.Contains(err.Error(), "no es un directorio") {
		t.Fatalf("se esperaba error de no directorio, obtenido: %v", err)
	}
}

func TestCheckWritableDirReadOnly(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignora los permisos de escritura")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	err := CheckWritableDir("montaje", dir)
	if err == nil || !strings.Contains(err.Error(), "chown") {
		t.Fatalf("se esperaba error con la orden chown, obtenido: %v", err)
	}
}

func TestPermissionHintMentionsIDs(t *testing.T) {
	hint := PermissionHint("/cache")
	if !strings.Contains(hint, "chown") || !strings.Contains(hint, "/cache") {
		t.Fatalf("pista incompleta: %s", hint)
	}
}

func writeLimit(t *testing.T, content string) {
	t.Helper()
	dir := t.TempDir()
	v2 := filepath.Join(dir, "memory.max")
	if content != "" {
		if err := os.WriteFile(v2, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	oldV2, oldV1 := cgroupV2MemoryMax, cgroupV1MemoryMax
	cgroupV2MemoryMax, cgroupV1MemoryMax = v2, filepath.Join(dir, "v1-no-existe")
	t.Cleanup(func() { cgroupV2MemoryMax, cgroupV1MemoryMax = oldV2, oldV1 })
}

func TestContainerMemoryLimit(t *testing.T) {
	cases := map[string]int64{
		"1610612736\n":        1610612736,
		"max\n":               0,
		"":                    0,
		"basura":              0,
		"9223372036854771712": 0, // "sin límite" de cgroup v1
	}
	for content, want := range cases {
		writeLimit(t, content)
		if got := containerMemoryLimit(); got != want {
			t.Errorf("contenido %q: obtenido %d, esperado %d", content, got, want)
		}
	}
}

func TestApplyMemoryLimit(t *testing.T) {
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })

	writeLimit(t, "1610612736")
	t.Setenv("GOMEMLIMIT", "")
	got := ApplyMemoryLimit()
	limit := int64(1610612736)
	want := int64(float64(limit) * memoryLimitShare)
	if got != want || debug.SetMemoryLimit(-1) != want {
		t.Fatalf("límite aplicado %d, esperado %d", got, want)
	}

	debug.SetMemoryLimit(math.MaxInt64)
	t.Setenv("GOMEMLIMIT", "500MiB")
	if got := ApplyMemoryLimit(); got != 0 {
		t.Fatalf("con GOMEMLIMIT definido no debe cambiarse el límite, obtenido %d", got)
	}

	writeLimit(t, "max")
	t.Setenv("GOMEMLIMIT", "")
	if got := ApplyMemoryLimit(); got != 0 {
		t.Fatalf("sin límite de contenedor no debe cambiarse nada, obtenido %d", got)
	}
}
