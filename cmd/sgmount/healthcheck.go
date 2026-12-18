package main

import (
	"fmt"
	"os"

	"github.com/rapejim/sgmount/internal/config"
	fusefs "github.com/rapejim/sgmount/internal/fuse"
)

// healthcheck es la orden del HEALTHCHECK de la imagen (SGM-021): sano si
// MOUNT_PATH es un montaje de sgmount y responde. Un proceso colgado hace que
// el stat no vuelva y Docker lo marca unhealthy por tiempo agotado.
func healthcheck() int {
	mountPath, _ := config.ResolveMountPath()
	if !fusefs.IsMounted(mountPath) {
		fmt.Fprintf(os.Stderr, "unhealthy: %s no está montado\n", mountPath)
		return 1
	}
	if _, err := os.Stat(mountPath); err != nil { // #nosec G703 -- MOUNT_PATH lo fija el administrador
		fmt.Fprintf(os.Stderr, "unhealthy: %v\n", err)
		return 1
	}
	fmt.Println("ok")
	return 0
}
