package main

import (
	"os/exec"
	"testing"
)

func TestExitCode(t *testing.T) {
	if got := exitCode(nil); got != 0 {
		t.Fatalf("exitCode(nil) = %d", got)
	}
	err := exec.Command("sh", "-c", "exit 3").Run()
	if got := exitCode(err); got != 3 {
		t.Fatalf("exit 3 -> %d", got)
	}
	err = exec.Command("sh", "-c", "kill -9 $$").Run()
	if got := exitCode(err); got != 137 {
		t.Fatalf("kill -9 -> %d, quiero 137", got)
	}
}
