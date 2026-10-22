package fshttp

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

type nicTrafficResult struct {
	ID, Source string
	Index      uint32
	Bytes      int64
	Error      string
}

func physicalNICStats(index uint32) (windows.MibIfRow2, error) {
	row := windows.MibIfRow2{InterfaceIndex: index}
	err := windows.GetIfEntry2Ex(windows.MibIfEntryNormal, &row)
	return row, err
}

// TestMultiNICWindowsTraffic requires explicit adapter selectors and a bounded HTTPS download URL.
// It observes physical counters but does not change adapter state or Windows configuration.
func TestMultiNICWindowsTraffic(t *testing.T) {
	names, target := os.Getenv("RCLONE_MULTI_NIC_TEST_INTERFACES"), os.Getenv("RCLONE_MULTI_NIC_TEST_URL")
	if names == "" || target == "" {
		t.Skip("set RCLONE_MULTI_NIC_TEST_INTERFACES and RCLONE_MULTI_NIC_TEST_URL")
	}
	u, err := url.Parse(target)
	require.NoError(t, err)
	require.Equal(t, "https", u.Scheme)
	ctx, ci := fs.AddConfig(context.Background())
	ci.MultiNIC, ci.MultiNICInterfaces, ci.MultiNICPolicy = true, strings.Split(names, ","), "round-robin"
	ci.MultiNICWeights, ci.BindAddr = nil, nil
	ci.ConnectTimeout, ci.Timeout = fs.Duration(15*time.Second), fs.Duration(30*time.Second)
	d := NewDialer(ctx)
	require.NoError(t, d.multiNICErr)
	initial, err := MultiNICStats(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(initial), 2)
	before := make(map[string]windows.MibIfRow2)
	for _, s := range initial {
		require.True(t, s.Available, s.Name)
		row, err := physicalNICStats(s.Index)
		require.NoError(t, err)
		require.NotZero(t, row.InterfaceAndOperStatusFlags&1, "%s must be a hardware interface", s.Name)
		before[s.ID] = row
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	address := u.Host
	if u.Port() == "" {
		address = net.JoinHostPort(u.Hostname(), "443")
	}
	workers := 2 * len(initial)
	connected := make(chan struct{}, workers)
	start := make(chan struct{})
	results := make(chan nicTrafficResult, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			result := nicTrafficResult{}
			defer func() { results <- result }()
			c, err := d.DialContext(ctx, "tcp", address)
			if err != nil {
				result.Error = err.Error()
				connected <- struct{}{}
				return
			}
			defer c.Close()
			result.Source = c.LocalAddr().(*net.TCPAddr).IP.String()
			for _, s := range initial {
				if s.Address == result.Source {
					result.ID = s.ID
					result.Index = s.Index
				}
			}
			// Inspect the raw TCP socket below accounting and idle timeout wrappers.
			raw, err := c.(*timeoutConn).Conn.(syscall.Conn).SyscallConn()
			var observed int
			if err == nil {
				var sockErr error
				err = raw.Control(func(fd uintptr) {
					observed, sockErr = windows.GetsockoptInt(windows.Handle(fd), windows.IPPROTO_IP, ipUnicastIF)
				})
				if err == nil {
					err = sockErr
				}
			}
			if err != nil || observed != int(result.Index) {
				result.Error = fmt.Sprintf("IP_UNICAST_IF=%d expected=%d error=%v", observed, result.Index, err)
				connected <- struct{}{}
				return
			}
			connected <- struct{}{}
			select {
			case <-start:
			case <-ctx.Done():
				result.Error = ctx.Err().Error()
				return
			}
			tlsConn := tls.Client(c, &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12})
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
			if err == nil {
				err = req.Write(tlsConn)
			}
			if err != nil {
				result.Error = err.Error()
				return
			}
			resp, err := http.ReadResponse(bufio.NewReader(tlsConn), req)
			if err != nil {
				result.Error = err.Error()
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				result.Error = resp.Status
				return
			}
			result.Bytes, err = io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<20))
			if err != nil {
				result.Error = err.Error()
			}
		})
	}
	for range workers {
		select {
		case <-connected:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(start)
	wg.Wait()
	close(results)
	bytesByID := make(map[string]int64)
	for r := range results {
		t.Logf("socket: %+v", r)
		require.Empty(t, r.Error)
		require.NotEmpty(t, r.ID)
		require.GreaterOrEqual(t, r.Bytes, int64(1<<20), "use a download of at least 1 MiB")
		bytesByID[r.ID] += r.Bytes
	}
	for _, s := range initial {
		require.Positive(t, bytesByID[s.ID], "both adapters must carry payload")
		after, err := physicalNICStats(s.Index)
		require.NoError(t, err)
		b := before[s.ID]
		require.GreaterOrEqual(t, after.InOctets-b.InOctets, uint64(bytesByID[s.ID]), "physical receive counter must include the payload on %s", s.Name)
		t.Logf("physical %s (%s): RX=%d TX=%d payload=%d", s.Name, s.ID, after.InOctets-b.InOctets, after.OutOctets-b.OutOctets, bytesByID[s.ID])
	}
	stats, err := MultiNICStats(ctx)
	require.NoError(t, err)
	data, err := json.Marshal(stats)
	require.NoError(t, err)
	t.Logf("multi-nic counters: %s", data)
}

func downloadNICProbe(ctx context.Context, d *Dialer, target string) (string, int64, error) {
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "https" {
		return "", 0, fmt.Errorf("probe requires an HTTPS URL: %v", err)
	}
	address := u.Host
	if u.Port() == "" {
		address = net.JoinHostPort(u.Hostname(), "443")
	}
	c, err := d.DialContext(ctx, "tcp", address)
	if err != nil {
		return "", 0, err
	}
	defer c.Close()
	source := c.LocalAddr().(*net.TCPAddr).IP.String()
	tlsConn := tls.Client(c, &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err == nil {
		err = req.Write(tlsConn)
	}
	if err != nil {
		return source, 0, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(tlsConn), req)
	if err != nil {
		return source, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return source, 0, fmt.Errorf("probe: %s", resp.Status)
	}
	n, err := io.CopyN(io.Discard, resp.Body, 1<<20)
	return source, n, err
}

// TestMultiNICWindowsHotplug observes an externally arranged unplug/replug and DHCP change.
// It never disconnects adapters itself and requires an explicitly selected GUID.
func TestMultiNICWindowsHotplug(t *testing.T) {
	selector := os.Getenv("RCLONE_MULTI_NIC_HOTPLUG_GUID")
	if selector == "" {
		t.Skip("set RCLONE_MULTI_NIC_HOTPLUG_GUID only during a safe manual hardware test window")
	}
	id := nicGUID(selector)
	require.NotEmpty(t, id, "RCLONE_MULTI_NIC_HOTPLUG_GUID must be a valid adapter GUID")
	names, target := os.Getenv("RCLONE_MULTI_NIC_TEST_INTERFACES"), os.Getenv("RCLONE_MULTI_NIC_TEST_URL")
	require.NotEmpty(t, names)
	require.NotEmpty(t, target)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	ctx, ci := fs.AddConfig(ctx)
	ci.MultiNIC, ci.MultiNICInterfaces, ci.MultiNICPolicy = true, strings.Split(names, ","), "round-robin"
	ci.BindAddr, ci.MultiNICWeights = nil, nil
	ci.ConnectTimeout, ci.Timeout = fs.Duration(10*time.Second), fs.Duration(10*time.Second)
	d := NewDialer(ctx)
	require.NoError(t, d.multiNICErr)
	initial, err := MultiNICStats(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(initial), 2)
	var oldAddress string
	for _, s := range initial {
		if strings.EqualFold(s.ID, id) {
			require.True(t, s.Available)
			oldAddress = s.Address
		}
	}
	require.NotEmpty(t, oldAddress, "hotplug GUID must be in the configured list")
	t.Logf("waiting for externally arranged removal of %s; original IPv4 %s", id, oldAddress)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	removed := false
	for {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("manual hotplug/DHCP exercise timed out")
		}
		stats, err := MultiNICStats(ctx)
		require.NoError(t, err)
		var current MultiNICInterfaceStats
		for _, s := range stats {
			if strings.EqualFold(s.ID, id) {
				current = s
			}
		}
		if !removed && !current.Available {
			inventory, err := enumerateNICs()
			require.NoError(t, err)
			linkUp := false
			for _, nic := range inventory {
				if strings.EqualFold(nic.ID, id) {
					linkUp = nic.Up
				}
			}
			if linkUp {
				continue
			}
			beforeHealthy := make(map[string]windows.MibIfRow2)
			for _, s := range stats {
				if s.Available && !strings.EqualFold(s.ID, id) {
					row, err := physicalNICStats(s.Index)
					require.NoError(t, err)
					beforeHealthy[s.Address] = row
				}
			}
			source, n, err := downloadNICProbe(ctx, d, target)
			require.NoError(t, err, "a new download must succeed through a healthy adapter")
			require.NotEqual(t, oldAddress, source)
			require.EqualValues(t, 1<<20, n)
			before, ok := beforeHealthy[source]
			require.True(t, ok, "source must belong to a healthy configured adapter")
			after, err := physicalNICStats(before.InterfaceIndex)
			require.NoError(t, err)
			require.GreaterOrEqual(t, after.InOctets-before.InOctets, uint64(n))
			removed = true
			t.Logf("healthy adapter download succeeded from %s; waiting for recovery with a different DHCP address", source)
		}
		if removed && current.Available && current.Address != oldAddress {
			before, err := physicalNICStats(current.Index)
			require.NoError(t, err)
			for range len(stats) {
				source, n, err := downloadNICProbe(ctx, d, target)
				require.NoError(t, err)
				if source == current.Address {
					after, err := physicalNICStats(current.Index)
					require.NoError(t, err)
					require.GreaterOrEqual(t, after.InOctets-before.InOctets, uint64(n))
					t.Logf("recovered GUID %s at %s index %d; payload=%d physical RX=%d", id, source, current.Index, n, after.InOctets-before.InOctets)
					return
				}
			}
			t.Fatal("recovered interface was not selected")
		}
	}
}
