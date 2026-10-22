package fshttp

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
	"github.com/stretchr/testify/require"
)

func testNICs() []nicInterface {
	return []nicInterface{
		{ID: "{aaaaaaaa-0000-0000-0000-000000000001}", Name: "Wi-Fi", Index: 24, IP: net.ParseIP("192.0.2.1"), Up: true},
		{ID: "{aaaaaaaa-0000-0000-0000-000000000002}", Name: "Wi-Fi 2", Index: 34, IP: net.ParseIP("192.0.2.2"), Up: true},
	}
}

func testMultiNIC(t *testing.T, weights []string) *multiNIC {
	t.Helper()
	c := &fs.ConfigInfo{MultiNIC: true, MultiNICInterfaces: []string{"Wi-Fi", "Wi-Fi 2"}, MultiNICPolicy: "round-robin"}
	if weights != nil {
		c.MultiNICPolicy, c.MultiNICWeights = "weighted-round-robin", weights
	}
	m, err := newMultiNIC(c, func() ([]nicInterface, error) { return testNICs(), nil })
	require.NoError(t, err)
	return m
}

func TestMultiNICDistribution(t *testing.T) {
	for _, weights := range [][]string{nil, {"3", "1"}} {
		m := testMultiNIC(t, weights)
		counts := map[string]int{}
		for range 400 {
			nic, err := m.selectNIC(nil)
			require.NoError(t, err)
			counts[nic.ID]++
		}
		want := 200
		if weights != nil {
			want = 300
		}
		require.Equal(t, want, counts[testNICs()[0].ID])
		require.Equal(t, 400-want, counts[testNICs()[1].ID])
	}
}

func TestMultiNICResolution(t *testing.T) {
	for _, tc := range []struct {
		names []string
		want  string
	}{
		{[]string{"missing"}, "not found"},
		{[]string{"Wi-Fi", testNICs()[0].ID}, "same adapter"},
	} {
		_, err := newMultiNIC(&fs.ConfigInfo{MultiNICInterfaces: tc.names, MultiNICPolicy: "round-robin"}, func() ([]nicInterface, error) { return testNICs(), nil })
		require.ErrorContains(t, err, tc.want)
	}
	m := testMultiNIC(t, nil)
	s := m.stats()
	require.Equal(t, testNICs()[0].ID, s[0].ID)
	require.Equal(t, "192.0.2.1", s[0].Address)
}

func TestMultiNICConcurrentDials(t *testing.T) {
	m := testMultiNIC(t, nil)
	m.connect = func(ctx context.Context, d net.Dialer, nic nicInterface, address string) (net.Conn, error) {
		a, b := net.Pipe()
		go func() { defer b.Close(); _, _ = io.Copy(b, b) }()
		return a, nil
	}
	var wg sync.WaitGroup
	errs := make(chan error, 100)
	for range 100 {
		wg.Go(func() {
			c, err := m.dialContext(context.Background(), net.Dialer{}, "tcp", "example.invalid:80")
			if err == nil {
				_, err = c.Write([]byte("hello"))
				if err == nil {
					_, err = io.ReadFull(c, make([]byte, 5))
				}
				_ = c.Close()
				_ = c.Close()
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	for _, s := range m.stats() {
		require.EqualValues(t, 50, s.Connections)
		require.EqualValues(t, 0, s.Active)
		require.EqualValues(t, 250, s.RxBytes)
		require.EqualValues(t, 250, s.TxBytes)
	}
}

func TestMultiNICFailureFallback(t *testing.T) {
	m := testMultiNIC(t, nil)
	m.connect = func(ctx context.Context, d net.Dialer, nic nicInterface, address string) (net.Conn, error) {
		if nic.Index == 24 {
			return nil, errors.New("interface unavailable")
		}
		a, b := net.Pipe()
		_ = b.Close()
		return a, nil
	}
	c, err := m.dialContext(context.Background(), net.Dialer{}, "tcp", "example.invalid:80")
	require.NoError(t, err)
	require.NoError(t, c.Close())
	s := m.stats()
	require.EqualValues(t, 1, s[0].Failures)
	require.False(t, s[0].Available)
	require.EqualValues(t, 1, s[1].Connections)
	for range 10 {
		nic, err := m.selectNIC(nil)
		require.NoError(t, err)
		require.EqualValues(t, 34, nic.Index)
	}
}

func TestMultiNICCancelled(t *testing.T) {
	m := testMultiNIC(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := m.dialContext(ctx, net.Dialer{}, "tcp", "example.invalid:80")
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, m.stats()[0].Attempts)
	for _, network := range []string{"tcp6", "udp", "unix"} {
		_, err := m.dialContext(context.Background(), net.Dialer{}, network, "example.invalid:80")
		require.ErrorContains(t, err, "IPv4 TCP")
	}
}

func TestDialerBindCompatibility(t *testing.T) {
	ctx, ci := fs.AddConfig(context.Background())
	ci.BindAddr = net.IPv4(127, 0, 0, 1)
	ci.ConnectTimeout = fs.Duration(time.Second)
	d := NewDialer(ctx)
	require.Equal(t, ci.BindAddr, d.LocalAddr.(*net.TCPAddr).IP)
	require.Nil(t, d.multiNIC)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	c, err := d.DialContext(ctx, "tcp", l.Addr().String())
	require.NoError(t, err)
	defer c.Close()
	require.True(t, c.LocalAddr().(*net.TCPAddr).IP.Equal(ci.BindAddr))
}

func TestMultiNICIPv4Eligibility(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "0.0.0.0", "169.254.3.4", "224.0.0.1", "::1", "2001:db8::1"} {
		require.False(t, usableNICIPv4(net.ParseIP(ip)), ip)
	}
	for _, ip := range []string{"192.0.2.1", "10.32.222.46"} {
		require.True(t, usableNICIPv4(net.ParseIP(ip)), ip)
	}
}

func TestMultiNICHTTP2Pooling(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "hello") }))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	m := testMultiNIC(t, nil)
	m.connect = func(ctx context.Context, d net.Dialer, nic nicInterface, address string) (net.Conn, error) {
		return d.DialContext(ctx, "tcp4", address)
	}
	ctx, _ := fs.AddConfig(context.Background())
	tr := NewTransportCustom(ctx, func(tr *http.Transport) {
		// DefaultTransport may already contain another transport's HTTP/2 state.
		tr.TLSNextProto = nil
		d := NewDialer(ctx)
		d.multiNIC = m
		tr.DialContext = d.DialContext
		tr.Proxy = nil
		tr.TLSClientConfig.RootCAs = x509.NewCertPool()
		tr.TLSClientConfig.RootCAs.AddCert(srv.Certificate())
	})
	defer tr.CloseIdleConnections()
	require.True(t, tr.ForceAttemptHTTP2)
	require.False(t, tr.DisableKeepAlives)
	require.False(t, tr.TLSClientConfig.InsecureSkipVerify)
	client := &http.Client{Transport: tr}
	for range 10 {
		resp, err := client.Get(srv.URL)
		require.NoError(t, err)
		require.Equal(t, 2, resp.ProtoMajor)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}
	s := m.stats()
	require.EqualValues(t, 1, s[0].Connections+s[1].Connections, "requests reuse one HTTP/2 TCP connection")
}

func TestMultiNICRefresh(t *testing.T) {
	m := testMultiNIC(t, nil)
	now := time.Now()
	m.now = func() time.Time { return now }
	inventory := testNICs()
	var enumErr error
	m.enumerate = func() ([]nicInterface, error) { return inventory, enumErr }
	advance := func() { now = now.Add(2 * time.Second) }
	// A down interface is excluded without disturbing the other one.
	inventory[0].Up = false
	advance()
	for range 5 {
		nic, err := m.selectNIC(nil)
		require.NoError(t, err)
		require.EqualValues(t, 34, nic.Index)
	}
	// Recovery keeps the GUID even if the alias, address and index change.
	inventory[0].Up, inventory[0].Name, inventory[0].Index = true, "renamed", 42
	inventory[0].IP = net.ParseIP("192.0.2.99")
	advance()
	s := m.stats()
	require.True(t, s[0].Available)
	require.Equal(t, testNICs()[0].ID, s[0].ID)
	require.Equal(t, "192.0.2.99", s[0].Address)
	require.EqualValues(t, 42, s[0].Index)
	// A removed USB adapter and failed enumeration fail closed.
	inventory = inventory[1:]
	advance()
	require.False(t, m.stats()[0].Available)
	enumErr = errors.New("inventory unavailable")
	advance()
	_, err := m.selectNIC(nil)
	require.Error(t, err)
	// The same identity can be reintroduced automatically.
	enumErr, inventory = nil, testNICs()
	advance()
	require.True(t, m.stats()[0].Available)
	require.True(t, m.stats()[1].Available)
}

func TestMultiNICRefreshBounded(t *testing.T) {
	m := testMultiNIC(t, nil)
	now := time.Now()
	m.now = func() time.Time { return now }
	calls := 0
	m.enumerate = func() ([]nicInterface, error) { calls++; return testNICs(), nil }
	for range 100 {
		_, err := m.selectNIC(nil)
		require.NoError(t, err)
	}
	require.Zero(t, calls)
	now = now.Add(2 * time.Second)
	for range 100 {
		_, _ = m.selectNIC(nil)
	}
	require.Equal(t, 1, calls)
}

func TestMultiNICBackoffAndDHCP(t *testing.T) {
	m := testMultiNIC(t, nil)
	now := time.Now()
	m.now = func() time.Time { return now }
	inventory := testNICs()
	m.enumerate = func() ([]nicInterface, error) { return inventory, nil }
	calls := 0
	m.connect = func(ctx context.Context, d net.Dialer, nic nicInterface, address string) (net.Conn, error) {
		calls++
		return nil, errors.New("no route")
	}
	for attempt := range 8 {
		_, err := m.dialContext(context.Background(), net.Dialer{}, "tcp", "example.invalid:80")
		require.Error(t, err)
		require.Equal(t, 2*(attempt+1), calls, "at most one attempt per interface")
		s := m.stats()
		require.LessOrEqual(t, s[0].RetryAt.Sub(now), 30*time.Second)
		_, err = m.dialContext(context.Background(), net.Dialer{}, "tcp", "example.invalid:80")
		require.Error(t, err)
		require.Equal(t, 2*(attempt+1), calls, "no busy retry during backoff")
		now = s[0].RetryAt.Add(time.Millisecond)
	}
	// DHCP recovery resets backoff without waiting for its full duration.
	inventory[0].IP = net.ParseIP("192.0.2.55")
	now = now.Add(2 * time.Second)
	require.True(t, m.stats()[0].Available)
}

func TestMultiNICAbsentGUID(t *testing.T) {
	inventory := []nicInterface{}
	m, err := newMultiNIC(&fs.ConfigInfo{MultiNICInterfaces: []string{testNICs()[0].ID}}, func() ([]nicInterface, error) { return inventory, nil })
	require.NoError(t, err)
	require.False(t, m.stats()[0].Available)
	inventory = testNICs()
	m.now = func() time.Time { return time.Now().Add(2 * time.Second) }
	nic, err := m.selectNIC(nil)
	require.NoError(t, err)
	require.Equal(t, inventory[0].ID, nic.ID)
}

func TestMultiNICSingleInterface(t *testing.T) {
	m, err := newMultiNIC(&fs.ConfigInfo{MultiNICInterfaces: []string{"Wi-Fi"}}, func() ([]nicInterface, error) { return testNICs(), nil })
	require.NoError(t, err)
	for range 10 {
		nic, err := m.selectNIC(nil)
		require.NoError(t, err)
		require.Equal(t, testNICs()[0].ID, nic.ID)
	}
}

func TestMultiNICConnectDeadline(t *testing.T) {
	m := testMultiNIC(t, nil)
	m.connect = func(ctx context.Context, d net.Dialer, nic nicInterface, address string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	start := time.Now()
	_, err := m.dialContext(context.Background(), net.Dialer{Timeout: 30 * time.Millisecond}, "tcp", "example.invalid:80")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), time.Second)
	for _, s := range m.stats() {
		require.Zero(t, s.Failures)
	}
}

func TestMultiNICConcurrentRefresh(t *testing.T) {
	m := testMultiNIC(t, nil)
	var tick atomic.Int64
	m.now = func() time.Time { return time.Now().Add(time.Duration(tick.Add(1)) * 2 * time.Second) }
	m.enumerate = func() ([]nicInterface, error) {
		inventory := testNICs()
		inventory[0].Index += uint32(tick.Load() % 2)
		return inventory, nil
	}
	m.connect = func(ctx context.Context, d net.Dialer, nic nicInterface, address string) (net.Conn, error) {
		a, b := net.Pipe()
		_ = b.Close()
		return a, nil
	}
	var wg sync.WaitGroup
	errs := make(chan error, 100)
	for range 100 {
		wg.Go(func() {
			c, err := m.dialContext(context.Background(), net.Dialer{}, "tcp", "example.invalid:80")
			if err == nil {
				err = c.Close()
			}
			_ = m.stats()
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	s := m.stats()
	require.EqualValues(t, 100, s[0].Connections+s[1].Connections)
	require.Zero(t, s[0].Active+s[1].Active)
}

func TestMultiNICHTTPProxy(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "origin.invalid" {
			http.Error(w, "wrong proxy target", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, "proxied")
	}))
	defer proxy.Close()
	m := testMultiNIC(t, nil)
	m.connect = func(ctx context.Context, d net.Dialer, nic nicInterface, address string) (net.Conn, error) {
		return d.DialContext(ctx, "tcp4", address)
	}
	ctx, ci := fs.AddConfig(context.Background())
	ci.HTTPProxy = proxy.URL
	client := NewClientCustom(ctx, func(tr *http.Transport) {
		d := NewDialer(ctx)
		d.multiNIC = m
		tr.DialContext = d.DialContext
	})
	defer client.CloseIdleConnections()
	resp, err := client.Get("http://origin.invalid/download")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "proxied", string(body))
	s := m.stats()
	require.EqualValues(t, 1, s[0].Connections+s[1].Connections)
}

func TestMultiNICStatsDisabled(t *testing.T) {
	ctx, ci := fs.AddConfig(context.Background())
	ci.MultiNIC, ci.MultiNICInterfaces, ci.MultiNICWeights = false, nil, nil
	ci.MultiNICPolicy = "round-robin"
	call := rc.Calls.Get("multi-nic/stats")
	require.NotNil(t, call)
	require.False(t, call.NoAuth)
	out, err := call.Fn(ctx, rc.Params{})
	require.NoError(t, err)
	require.Empty(t, out["interfaces"])
}
