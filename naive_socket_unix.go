//go:build unix

package cronet

import (
	"net"
	"syscall"
	"time"

	E "github.com/sagernet/sing/common/exceptions"
)

func dupSocketFD(syscallConn syscall.Conn) (int, error) {
	rawConn, err := syscallConn.SyscallConn()
	if err != nil {
		return -1, E.Cause(err, "get syscall conn")
	}
	var fd int
	var controlError error
	err = rawConn.Control(func(fdPtr uintptr) {
		newFD, dupError := syscall.Dup(int(fdPtr))
		if dupError != nil {
			controlError = E.Cause(dupError, "dup socket fd")
			return
		}
		syscall.CloseOnExec(newFD)
		fd = newFD
	})
	if err != nil {
		return -1, E.Cause(err, "control raw conn")
	}
	if controlError != nil {
		return -1, controlError
	}
	return fd, nil
}

// createSocketPair supplies a TCP socket because Cronet applies TCP options to it.
func createSocketPair() (cronetFD int, proxyConn net.Conn, err error) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return -1, nil, E.Cause(err, "create loopback listener")
	}
	defer listener.Close()
	deadline := time.Now().Add(3 * time.Second)
	if err = listener.SetDeadline(deadline); err != nil {
		return -1, nil, err
	}
	client, err := (&net.Dialer{Deadline: deadline}).Dial("tcp4", listener.Addr().String())
	if err != nil {
		return -1, nil, E.Cause(err, "connect loopback socket")
	}
	defer client.Close()
	server, err := listener.AcceptTCP()
	if err != nil {
		return -1, nil, E.Cause(err, "accept loopback connection")
	}
	// Never hand a racing local connector the DNS or relayed traffic.
	if server.RemoteAddr().String() != client.LocalAddr().String() {
		server.Close()
		return -1, nil, E.New("unexpected loopback peer")
	}
	fd, err := dupSocketFD(client.(syscall.Conn))
	if err != nil {
		server.Close()
		return -1, nil, err
	}
	return fd, server, nil
}
