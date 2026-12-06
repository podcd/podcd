//go:build unix

package secrets

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// caCert comes from Git: naming a named pipe must be refused, not block the reconcile.
func TestVaultCACertDoesNotBlockOnANamedPipe(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "ca.pem")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("mkfifo unavailable:", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := NewVaultProvider(VaultOptions{Address: "http://127.0.0.1:1", CACert: fifo, Token: func(context.Context) (string, error) { return "t", nil }})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a named pipe was accepted as caCert")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("NewVaultProvider blocked opening a named pipe named as caCert")
	}
}
