package main

import (
	"bufio"
	"os"
	"strings"
	"testing"
)

// Sin terminal (pipe o contenedor sin -t), la contraseña se lee como línea.
func TestReadPasswordNotTerminal(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	w.Close()
	got, err := readPassword(bufio.NewReader(strings.NewReader("  secreta \n")), r)
	if err != nil || got != "secreta" {
		t.Fatalf("readPassword = %q, %v", got, err)
	}
	if _, err := readPassword(bufio.NewReader(strings.NewReader("")), r); err == nil {
		t.Fatal("sin entrada debe devolver error")
	}
}
