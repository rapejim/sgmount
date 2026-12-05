package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testSession = "c2Vzc2lvbi1zZWNyZXRh"

func envMap(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestParseOptionsDefaults(t *testing.T) {
	opts, err := parseOptions(nil, envMap(nil), io.Discard)
	if err != nil || opts.output != defaultSessionFile || opts.print || opts.force {
		t.Fatalf("parseOptions() = (%+v, %v), se esperaba guardar en %q", opts, err, defaultSessionFile)
	}
	// Sin -o se usa la misma ruta que leerá sgmount.
	opts, err = parseOptions(nil, envMap(map[string]string{"TELEGRAM_STRING_SESSION_FILE": "/secrets/s"}), io.Discard)
	if err != nil || opts.output != "/secrets/s" {
		t.Fatalf("parseOptions() = (%+v, %v), se esperaba TELEGRAM_STRING_SESSION_FILE", opts, err)
	}
	opts, err = parseOptions([]string{"-o", "x", "-force", "-print"}, envMap(nil), io.Discard)
	if err != nil || opts.output != "x" || !opts.force || !opts.print {
		t.Fatalf("parseOptions(flags) = (%+v, %v)", opts, err)
	}
	if _, err := parseOptions([]string{"sobrante"}, envMap(nil), io.Discard); err == nil {
		t.Fatal("un argumento posicional debe ser un error")
	}
}

// -print solo en una terminal interactiva: nunca acaba en logs.
func TestCheckOutputPrintRequiresTerminal(t *testing.T) {
	if err := checkOutput(options{print: true}, false); err == nil {
		t.Fatal("-print sin terminal debe rechazarse antes del login")
	}
	if err := checkOutput(options{print: true}, true); err != nil {
		t.Fatalf("-print en una terminal debe permitirse: %v", err)
	}
}

func TestCheckOutputValidatesDestination(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "existente")
	if err := os.WriteFile(existing, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		opts    options
		wantErr bool
	}{
		{"nuevo", options{output: filepath.Join(dir, "nuevo")}, false},
		{"existente sin -force", options{output: existing}, true},
		{"existente con -force", options{output: existing, force: true}, false},
		{"directorio", options{output: dir, force: true}, true},
		{"directorio padre inexistente", options{output: filepath.Join(dir, "no", "s")}, true},
		{"vacío", options{output: ""}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkOutput(tc.opts, false); (err != nil) != tc.wantErr {
				t.Fatalf("checkOutput() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestSaveSessionWritesPrivateFileWithoutPrinting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "telegram_session")
	var out bytes.Buffer
	if err := saveSession(&out, options{output: path}, testSession); err != nil {
		t.Fatalf("saveSession() error = %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("permisos = %o, se esperaba 600", perm)
	}
	data, _ := os.ReadFile(path)
	if strings.TrimSpace(string(data)) != testSession {
		t.Fatal("el fichero no contiene la sesión")
	}
	if strings.Contains(out.String(), testSession) {
		t.Fatal("la sesión no debe aparecer en la salida")
	}
	if !strings.Contains(out.String(), path) {
		t.Fatalf("la salida debe indicar la ruta: %q", out.String())
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".telegram_session-*"))
	if len(leftovers) != 0 {
		t.Fatalf("quedaron temporales: %v", leftovers)
	}
}

func TestWriteSessionFileRespectsForce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	if err := os.WriteFile(path, []byte("anterior"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeSessionFile(path, testSession, false); err == nil {
		t.Fatal("sin -force no debe sobrescribirse un fichero existente")
	}
	if data, _ := os.ReadFile(path); string(data) != "anterior" {
		t.Fatal("el fichero existente no debe modificarse sin -force")
	}
	if err := writeSessionFile(path, testSession, true); err != nil {
		t.Fatalf("writeSessionFile(force) error = %v", err)
	}
	info, _ := os.Stat(path)
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("al sobrescribir, los permisos deben quedar en 600, son %o", perm)
	}
}
