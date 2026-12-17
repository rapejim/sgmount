package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// La sesión de usuario da control total de la cuenta de Telegram (SGM-009):
// por defecto se guarda en un fichero 0600 y nunca se imprime, salvo con
// -print en una terminal interactiva.

// defaultSessionFile es el destino de la sesión si no se indica -o ni
// TELEGRAM_STRING_SESSION_FILE.
const defaultSessionFile = "telegram_session"

// options son las opciones de línea de comandos de auth.
type options struct {
	output string // fichero donde se guarda la sesión
	force  bool   // sobrescribir el fichero si ya existe
	print  bool   // imprimir la sesión por pantalla en lugar de guardarla
}

// parseOptions interpreta los argumentos. Sin -o, el destino es
// TELEGRAM_STRING_SESSION_FILE (la misma ruta que leerá sgmount) o
// defaultSessionFile.
func parseOptions(args []string, getenv func(string) string, errOut io.Writer) (options, error) {
	var opts options
	fs := flag.NewFlagSet("auth", flag.ContinueOnError)
	fs.SetOutput(errOut)
	defaultOutput := strings.TrimSpace(getenv("TELEGRAM_STRING_SESSION_FILE"))
	if defaultOutput == "" {
		defaultOutput = defaultSessionFile
	}
	fs.StringVar(&opts.output, "o", defaultOutput, "fichero donde guardar la sesión (permisos 0600)")
	fs.BoolVar(&opts.force, "force", false, "sobrescribir el fichero de sesión si ya existe")
	fs.BoolVar(&opts.print, "print", false, "imprimir la sesión por pantalla en lugar de guardarla (solo en una terminal interactiva)")
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	if fs.NArg() > 0 {
		return options{}, fmt.Errorf("argumentos no reconocidos: %v", fs.Args())
	}
	return opts, nil
}

// isTerminal indica si f es una terminal interactiva, y no un pipe, un
// fichero o la salida de un contenedor ejecutado sin -t.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// checkOutput valida el destino antes de iniciar sesión, para no crear en
// Telegram una sesión que luego no se pueda guardar.
func checkOutput(opts options, stdoutIsTerminal bool) error {
	if opts.print {
		if !stdoutIsTerminal {
			return errors.New("-print solo se permite en una terminal interactiva: la sesión quedaría en logs o ficheros. Usa -o para guardarla en un fichero (o ejecuta docker run con -it)")
		}
		return nil
	}
	if opts.output == "" {
		return errors.New("la ruta de -o no puede estar vacía")
	}
	if info, err := os.Stat(opts.output); err == nil {
		if info.IsDir() {
			return fmt.Errorf("%s es un directorio; indica la ruta de un fichero con -o", opts.output)
		}
		if !opts.force {
			return fmt.Errorf("%s ya existe; usa -force para sobrescribirlo o -o para elegir otra ruta", opts.output)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no se puede comprobar %s: %w", opts.output, err)
	}
	if info, err := os.Stat(filepath.Dir(opts.output)); err != nil || !info.IsDir() {
		return fmt.Errorf("el directorio de %s no existe", opts.output)
	}
	return nil
}

// writeSessionFile guarda la sesión con permisos 0600. Escribe en un fichero
// temporal del mismo directorio (que os.CreateTemp crea ya con 0600) y lo
// renombra, de modo que la sesión nunca queda legible por otros ni a medio
// escribir. Sin force no sustituye un fichero existente.
func writeSessionFile(path, session string, force bool) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".telegram_session-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no hace nada si el rename ya se hizo
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(session + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if !force {
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("%s ya existe", path)
		}
	}
	return os.Rename(tmpName, path)
}

// printSession muestra la sesión por pantalla (solo con -print).
func printSession(out io.Writer, session string) {
	fmt.Fprintln(out)
	fmt.Fprintln(out, "----------------------------------------------------------------")
	fmt.Fprintln(out, "SESIÓN DE USUARIO (equivale a acceso total a la cuenta):")
	fmt.Fprintln(out, "----------------------------------------------------------------")
	fmt.Fprintf(out, "TELEGRAM_STRING_SESSION=%s\n", session)
	fmt.Fprintln(out, "----------------------------------------------------------------")
	fmt.Fprintln(out, "Se recomienda guardarla en un fichero con permisos 0600 y usar")
	fmt.Fprintln(out, "TELEGRAM_STRING_SESSION_FILE en lugar de la variable de entorno.")
}

// saveSession guarda la sesión en opts.output e indica dónde, sin mostrarla.
func saveSession(out io.Writer, opts options, session string) error {
	if err := writeSessionFile(opts.output, session, opts.force); err != nil {
		return fmt.Errorf("no se pudo guardar la sesión en %s: %w (la sesión creada sigue activa: revócala en Telegram, Ajustes → Dispositivos, y vuelve a ejecutar auth)", opts.output, err)
	}
	path := opts.output
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	fmt.Fprintln(out)
	fmt.Fprintf(out, "Sesión guardada en %s (permisos 0600).\n", path)
	fmt.Fprintln(out, "Configura sgmount con TELEGRAM_STRING_SESSION_FILE apuntando a ese fichero")
	fmt.Fprintln(out, "(ruta dentro del contenedor). Mantenlo a salvo: equivale a acceso total a la cuenta.")
	return nil
}
