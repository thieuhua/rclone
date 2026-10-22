package fshttp

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const ipUnicastIF = 31

func enumerateNICs() ([]nicInterface, error) {
	size := uint32(15000)
	for range 3 {
		buf := make([]byte, size)
		head := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
		err := windows.GetAdaptersAddresses(windows.AF_INET, windows.GAA_FLAG_INCLUDE_ALL_INTERFACES|windows.GAA_FLAG_SKIP_ANYCAST|windows.GAA_FLAG_SKIP_MULTICAST|windows.GAA_FLAG_SKIP_DNS_SERVER, 0, head, &size)
		if err == windows.ERROR_BUFFER_OVERFLOW {
			continue
		}
		if err == windows.ERROR_NO_DATA {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var out []nicInterface
		for a := head; a != nil; a = a.Next {
			nic := nicInterface{
				ID: nicGUID(windows.BytePtrToString(a.AdapterName)), Name: windows.UTF16PtrToString(a.FriendlyName),
				Index: a.IfIndex, Up: a.OperStatus == windows.IfOperStatusUp,
			}
			for u := a.FirstUnicastAddress; u != nil; u = u.Next {
				ip := net.IP(u.Address.IP()).To4()
				if u.DadState == windows.IpDadStatePreferred && usableNICIPv4(ip) {
					if nic.IP == nil || bytes.Compare(ip, nic.IP) < 0 {
						nic.IP = append(net.IP(nil), ip...)
					}
				}
			}
			if nic.ID != "" && nic.Index != 0 {
				out = append(out, nic)
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("adapter inventory changed during three enumeration attempts")
}

func bindNIC(c syscall.RawConn, index uint32) error {
	if index == 0 || index > 0xffffff {
		return fmt.Errorf("invalid IPv4 interface index %d", index)
	}
	// IP_UNICAST_IF takes a network-order index, unlike its host-order getter.
	var value [4]byte
	binary.BigEndian.PutUint32(value[:], index)
	var sockErr error
	err := c.Control(func(fd uintptr) {
		sockErr = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IP, ipUnicastIF, int(binary.NativeEndian.Uint32(value[:])))
	})
	if err != nil {
		return err
	}
	if sockErr != nil {
		return fmt.Errorf("set IP_UNICAST_IF(%d): %w", index, sockErr)
	}
	return nil
}
