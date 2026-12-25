package app

import (
	"context"
	"net"
	"testing"

	"github.com/aslafy-z/hauth/internal/kiosk"
)

func TestReadyOnceThePageListens(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := taken.Addr().String()
	ready := false
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := newApp(t, Config{Home: t.TempDir(), StateDir: t.TempDir(), Logf: t.Logf, Ready: func() {
		ready = true
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Errorf("ready, but nobody listens: %v", err)
		} else {
			_ = c.Close()
		}
		cancel()
	}})
	if err := a.RunAgent(ctx, kiosk.Options{Listen: addr}, false); err == nil || ready {
		t.Errorf("the port is taken: %v, ready %v", err, ready)
	}
	_ = taken.Close()
	if err := a.RunAgent(ctx, kiosk.Options{Listen: addr}, false); err != nil || !ready {
		t.Errorf("the port is free: %v, ready %v", err, ready)
	}
}
