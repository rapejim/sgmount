package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"golang.org/x/term"
)

// TerminalAuth implementa los callbacks interactivos para login de usuario por consola.
type TerminalAuth struct {
	reader *bufio.Reader
}

func (t *TerminalAuth) Phone(ctx context.Context) (string, error) {
	fmt.Print("Introduzca su número de teléfono con prefijo internacional (ej: +34600112233): ")
	phone, _ := t.reader.ReadString('\n')
	return strings.TrimSpace(phone), nil
}

// Password pide la contraseña 2FA sin mostrarla en pantalla (SGM-010). Si
// stdin no es una terminal (pipe, contenedor sin -t), la lee como una línea.
func (t *TerminalAuth) Password(ctx context.Context) (string, error) {
	fmt.Print("Introduzca su contraseña de verificación en dos pasos (2FA, no se mostrará): ")
	return readPassword(t.reader, os.Stdin)
}

func readPassword(reader *bufio.Reader, stdin *os.File) (string, error) {
	if isTerminal(stdin) && reader.Buffered() == 0 {
		pass, err := term.ReadPassword(int(stdin.Fd()))
		fmt.Println()
		if err != nil {
			return "", fmt.Errorf("lectura de la contraseña 2FA: %w", err)
		}
		return strings.TrimSpace(string(pass)), nil
	}
	pass, err := reader.ReadString('\n')
	if err != nil && pass == "" {
		return "", fmt.Errorf("lectura de la contraseña 2FA: %w", err)
	}
	return strings.TrimSpace(pass), nil
}

func (t *TerminalAuth) Code(ctx context.Context, sentCode *tg.AuthSentCode) (string, error) {
	fmt.Print("Introduzca el código de verificación recibido por Telegram/SMS: ")
	code, _ := t.reader.ReadString('\n')
	return strings.TrimSpace(code), nil
}

func (t *TerminalAuth) AcceptTermsOfService(ctx context.Context, tos tg.HelpTermsOfService) error {
	return nil
}

func (t *TerminalAuth) SignUp(ctx context.Context) (auth.UserInfo, error) {
	return auth.UserInfo{}, fmt.Errorf("el registro de cuentas nuevas no está soportado")
}

func main() {
	opts, err := parseOptions(os.Args[1:], os.Getenv, os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(2)
	}
	// Se valida antes del login: si el destino no sirve, no se crea una
	// sesión en Telegram que luego no se pueda guardar.
	if err := checkOutput(opts, isTerminal(os.Stdout)); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	reader := bufio.NewReader(os.Stdin)

	fmt.Println("================================================================")
	fmt.Println("      Generador de TELEGRAM_STRING_SESSION para sgmount         ")
	fmt.Println("================================================================")
	fmt.Println("Este asistente te guiará para iniciar sesión en tu cuenta de")
	fmt.Println("Telegram y guardar la sesión que usará sgmount.")
	fmt.Println()

	// 1. Obtener API ID
	apiIDStr := os.Getenv("TELEGRAM_API_ID")
	if apiIDStr == "" {
		fmt.Print("Introduzca su TELEGRAM_API_ID (de my.telegram.org): ")
		apiIDStr, _ = reader.ReadString('\n')
		apiIDStr = strings.TrimSpace(apiIDStr)
	}

	apiID, err := strconv.Atoi(apiIDStr)
	if err != nil || apiID <= 0 {
		fmt.Printf("Error: API ID inválido: %s\n", apiIDStr)
		os.Exit(1)
	}

	// 2. Obtener API HASH
	apiHash := os.Getenv("TELEGRAM_API_HASH")
	if apiHash == "" {
		fmt.Print("Introduzca su TELEGRAM_API_HASH (de my.telegram.org): ")
		apiHash, _ = reader.ReadString('\n')
		apiHash = strings.TrimSpace(apiHash)
	}

	if apiHash == "" {
		fmt.Println("Error: API HASH no puede estar vacío.")
		os.Exit(1)
	}

	// 3. Iniciar cliente en memoria para capturar la sesión
	storage := &session.StorageMemory{}
	client := telegram.NewClient(apiID, apiHash, telegram.Options{
		SessionStorage: storage,
	})

	ctx := context.Background()

	err = client.Run(ctx, func(ctx context.Context) error {
		termAuth := &TerminalAuth{reader: reader}
		flow := auth.NewFlow(termAuth, auth.SendCodeOptions{})

		if err := client.Auth().IfNecessary(ctx, flow); err != nil {
			return fmt.Errorf("error durante el flujo de autenticación: %w", err)
		}

		user, err := client.Self(ctx)
		if err != nil {
			return fmt.Errorf("error obteniendo información de usuario: %w", err)
		}

		fmt.Println()
		fmt.Printf("¡Autenticación exitosa! Conectado como: %s %s (@%s, ID: %d)\n",
			user.FirstName, user.LastName, user.Username, user.ID)

		// Extraer datos de sesión serializados en bytes
		sessionData, err := storage.LoadSession(ctx)
		if err != nil {
			return fmt.Errorf("error extrayendo datos de sesión: %w", err)
		}

		// Codificar en Base64 estándar
		strSession := base64.StdEncoding.EncodeToString(sessionData)

		if opts.print {
			printSession(os.Stdout, strSession)
			return nil
		}
		return saveSession(os.Stdout, opts, strSession)
	})

	if err != nil {
		fmt.Printf("\nOcurrió un error: %v\n", err)
		os.Exit(1)
	}
}
