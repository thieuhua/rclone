package fshttp

import (
	"context"
	"net"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestMultiNICWindowsEnumeration(t *testing.T) {
	inventory, err := enumerateNICs()
	require.NoError(t, err)
	for _, nic := range inventory {
		require.NotEmpty(t, nicGUID(nic.ID))
		require.NotZero(t, nic.Index)
		if nic.IP != nil {
			require.True(t, usableNICIPv4(nic.IP))
		}
	}
}

func TestMultiNICWindowsSocketOption(t *testing.T) {
	inventory, err := enumerateNICs()
	require.NoError(t, err)
	var selected nicInterface
	for _, nic := range inventory {
		if nic.Up && nic.IP != nil {
			selected = nic
			break
		}
	}
	if selected.ID == "" {
		t.Skip("no available IPv4 adapter")
	}
	var observed int
	lc := net.ListenConfig{Control: func(network, address string, c syscall.RawConn) error {
		if err := bindNIC(c, selected.Index); err != nil {
			return err
		}
		var sockErr error
		err := c.Control(func(fd uintptr) {
			observed, sockErr = windows.GetsockoptInt(windows.Handle(fd), windows.IPPROTO_IP, ipUnicastIF)
		})
		if err != nil {
			return err
		}
		return sockErr
	}}
	l, err := lc.Listen(context.Background(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	require.EqualValues(t, selected.Index, observed, "the getter returns host byte order")
}
