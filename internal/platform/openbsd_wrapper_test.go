package platform

import (
	"errors"
	"runtime"
	"testing"

	"github.com/go-openbsd/kernel/ifnet"
)

// A failure to watch must not come back as a Watcher holding a nil pointer.
func TestOpenBSDKernelWatch(t *testing.T) {
	old := watchConn
	t.Cleanup(func() { watchConn = old })
	refused := errors.New("refused")
	watchConn = func(*ifnet.Conn) (*ifnet.Watcher, error) { return nil, refused }
	if w, err := (openbsdKernel{}).Watch(); w != nil || err != refused {
		t.Errorf("Watch = %#v, %v", w, err)
	}
	opened := &ifnet.Watcher{}
	watchConn = func(*ifnet.Conn) (*ifnet.Watcher, error) { return opened, nil }
	if w, err := (openbsdKernel{}).Watch(); w != Watcher(opened) || err != nil {
		t.Errorf("Watch = %#v, %v", w, err)
	}
}

// Off OpenBSD there is no kernel to open, and no Kernel may come of it.
func TestOpenBSDKernelOpenElsewhere(t *testing.T) {
	if runtime.GOOS == "openbsd" {
		t.Skip("opens there")
	}
	if k, err := OpenBSDNetwork().Open(); k != nil || !errors.Is(err, ifnet.ErrUnsupported) {
		t.Errorf("Open = %#v, %v", k, err)
	}
}
