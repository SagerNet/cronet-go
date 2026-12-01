package cronet

import (
	"syscall"
	"testing"
)

func TestSocketPairTCPKeepIdle(t *testing.T) {
	client, _ := newTestSocketPair(t)
	raw, err := client.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var optionError error
	if err := raw.Control(func(fd uintptr) {
		optionError = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_KEEPIDLE, 45)
	}); err != nil {
		t.Fatal(err)
	}
	if optionError != nil {
		t.Fatalf("TCP_KEEPIDLE failed: %v", optionError)
	}
}
