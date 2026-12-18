package config

import "testing"

func TestResolveMountPath(t *testing.T) {
	t.Setenv("MOUNT_PATH", "")
	if got := ResolveMountPath(); got != DefaultMountPath {
		t.Fatalf("ResolveMountPath() = %q, quiero %q", got, DefaultMountPath)
	}
	t.Setenv("MOUNT_PATH", " /mnt/otra ")
	if got := ResolveMountPath(); got != "/mnt/otra" {
		t.Fatalf("ResolveMountPath() = %q, quiero /mnt/otra", got)
	}
}
