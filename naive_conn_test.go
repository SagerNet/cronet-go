package cronet

import (
	"io"
	"net"
	"testing"

	N "github.com/sagernet/sing/common/network"
)

func TestUnwrapReaderAtLastPaddedFrame(t *testing.T) {
	t.Parallel()

	for _, size := range []int{1, 2} {
		local, peer := net.Pipe()
		defer local.Close()
		go func() {
			defer peer.Close()
			// The last frame contains "ab" and one padding byte, followed by raw "c".
			_, _ = peer.Write([]byte{0, 2, 1, 'a', 'b', 0, 'c'})
		}()
		conn := &naiveConn{Conn: local, paddingConn: paddingConn{readPadding: paddingCount - 1}}
		first := make([]byte, size)
		if _, err := io.ReadFull(conn, first); err != nil {
			t.Fatal(err)
		}
		rest, err := io.ReadAll(N.UnwrapReader(conn))
		if err != nil {
			t.Fatal(err)
		}
		if got := string(first) + string(rest); got != "abc" {
			t.Errorf("after reading %d bytes, got %q, want %q", size, got, "abc")
		}
		if N.UnwrapReader(conn) != local {
			t.Error("reader still wrapped after the padding was consumed")
		}
	}
}
