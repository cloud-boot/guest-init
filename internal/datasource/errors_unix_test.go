//go:build unix

package datasource

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestConfigDriveUnreadableDeviceSurfaces(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission failures cannot be provoked as root")
	}
	dev := filepath.Join(t.TempDir(), "dev")
	if err := os.WriteFile(dev, []byte("x"), 0o000); err != nil {
		t.Fatal(err)
	}
	_, err := (&ConfigDrive{Devices: []string{dev}}).Fetch(context.Background())
	if !errors.Is(err, syscall.EACCES) {
		t.Fatalf("error = %v, want EACCES (not \"no device labelled\")", err)
	}
	mustContain(t, err, dev)
	mustContain(t, err, "config-drive:")
}

func TestConfigDriveSeekErrorSurfaces(t *testing.T) {
	// A FIFO opens but cannot seek: the device size cannot be learned.
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	hold, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Skip(err)
	}
	defer hold.Close()
	_, err = (&ConfigDrive{Devices: []string{fifo}}).Fetch(context.Background())
	if !errors.Is(err, syscall.ESPIPE) {
		t.Fatalf("error = %v, want ESPIPE", err)
	}
}
