//go:build unix

package cronet

import (
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func newTestSocketPair(t *testing.T) (*net.TCPConn, net.Conn) {
	t.Helper()
	fd, server, err := createSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	// FileConn duplicates the descriptor; close our original on every path.
	file := os.NewFile(uintptr(fd), "cronet-test-socket")
	defer file.Close()
	address, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := address.(*syscall.SockaddrInet4); !ok {
		t.Fatalf("expected IPv4 TCP socket, got %T", address)
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil {
		t.Fatal(err)
	}
	if flags&unix.FD_CLOEXEC == 0 {
		t.Fatal("Cronet descriptor is not close-on-exec")
	}
	if err := syscall.SetsockoptInt(fd, syscall.IPPROTO_TCP, syscall.TCP_NODELAY, 1); err != nil {
		t.Fatal(err)
	}
	conn, err := net.FileConn(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	deadline := time.Now().Add(5 * time.Second)
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := server.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	client, ok := conn.(*net.TCPConn)
	if !ok {
		t.Fatalf("expected TCP connection, got %T", conn)
	}
	return client, server
}

func TestSocketPairHalfClose(t *testing.T) {
	client, server := newTestSocketPair(t)
	transfer := func(dst, src net.Conn, message string) {
		t.Helper()
		if _, err := io.WriteString(src, message); err != nil {
			t.Fatal(err)
		}
		data := make([]byte, len(message))
		if _, err := io.ReadFull(dst, data); err != nil {
			t.Fatal(err)
		}
		if string(data) != message {
			t.Fatalf("expected %q, got %q", message, data)
		}
	}
	transfer(server, client, "client to proxy")
	transfer(client, server, "proxy to client")
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if _, err := server.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("expected proxy EOF, got %v", err)
	}
	transfer(client, server, "still writable after client half-close")
	if err := server.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("expected client EOF, got %v", err)
	}
}

func TestSocketPairClose(t *testing.T) {
	for _, side := range []string{"client", "proxy"} {
		t.Run(side, func(t *testing.T) {
			client, proxy := newTestSocketPair(t)
			var closed, peer net.Conn = client, proxy
			if side == "proxy" {
				closed, peer = proxy, client
			}
			if err := closed.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
				t.Fatalf("expected EOF, got %v", err)
			}
		})
	}
}
