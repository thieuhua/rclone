package fshttp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/fs"
)

const (
	nicRefreshInterval = time.Second
	nicAttemptTimeout  = 5 * time.Second
)

type nicInterface struct {
	ID, Name string
	Index    uint32
	IP       net.IP
	Up       bool
}

func usableNICIPv4(ip net.IP) bool {
	return ip.To4() != nil && ip.IsGlobalUnicast() && !ip.IsLinkLocalUnicast()
}

type nicCounters struct {
	attempts, connections, active, failures, rx, tx atomic.Int64
}

type nicState struct {
	nicInterface
	weight, current int64
	counters        nicCounters
	backoff         time.Duration
	retryAt         time.Time
	lastError       string
}

type multiNIC struct {
	mu        sync.Mutex
	nics      []*nicState
	enumerate func() ([]nicInterface, error)
	now       func() time.Time
	connect   func(context.Context, net.Dialer, nicInterface, string) (net.Conn, error)
	refreshed time.Time
}

var multiNICRegistry = struct {
	sync.Mutex
	entries map[string]*multiNIC
}{entries: make(map[string]*multiNIC)}

// MultiNICInterfaceStats describes a configured adapter and its TCP socket counters.
type MultiNICInterfaceStats struct {
	ID          string    // ID is the persistent Windows adapter GUID.
	Name        string    // Name is the current Windows adapter alias.
	Index       uint32    // Index is the current IPv4 interface index.
	Address     string    // Address is the current source IPv4 address, or empty if unavailable.
	Available   bool      // Available indicates eligibility for new connections.
	RetryAt     time.Time // RetryAt is the end of the dial failure backoff.
	LastError   string    // LastError is the most recent dial or enumeration error.
	Attempts    int64     // Attempts counts connection attempts.
	Connections int64     // Connections counts established TCP connections.
	Active      int64     // Active counts established connections not yet closed by callers.
	Failures    int64     // Failures counts failed connection attempts, excluding caller cancellation.
	RxBytes     int64     // RxBytes counts bytes read from TCP sockets, including TLS records.
	TxBytes     int64     // TxBytes counts bytes written to TCP sockets, including TLS records.
}

// MultiNICStats returns counters shared by dialers with the context's Multi-NIC options.
// It returns an empty slice when Multi-NIC is disabled and an error for invalid options.
func MultiNICStats(ctx context.Context) ([]MultiNICInterfaceStats, error) {
	m, err := getMultiNIC(fs.GetConfig(ctx))
	if err != nil || m == nil {
		return []MultiNICInterfaceStats{}, err
	}
	return m.stats(), nil
}

func getMultiNIC(ci *fs.ConfigInfo) (*multiNIC, error) {
	if err := ci.ValidateMultiNIC(); err != nil {
		return nil, err
	}
	if !ci.MultiNIC {
		return nil, nil
	}
	key := fmt.Sprintf("%q/%q/%q", ci.MultiNICInterfaces, ci.MultiNICPolicy, ci.MultiNICWeights)
	multiNICRegistry.Lock()
	defer multiNICRegistry.Unlock()
	if m := multiNICRegistry.entries[key]; m != nil {
		return m, nil
	}
	m, err := newMultiNIC(ci, enumerateNICs)
	if err != nil {
		return nil, err
	}
	multiNICRegistry.entries[key] = m
	return m, nil
}

func nicGUID(name string) string {
	id, err := uuid.Parse(name)
	if err != nil {
		return ""
	}
	return "{" + id.String() + "}"
}

func newMultiNIC(ci *fs.ConfigInfo, enumerate func() ([]nicInterface, error)) (*multiNIC, error) {
	inventory, err := enumerate()
	if err != nil {
		return nil, fmt.Errorf("multi-nic: enumerate adapters: %w", err)
	}
	m := &multiNIC{enumerate: enumerate, now: time.Now, connect: dialNIC}
	m.refreshed = m.now()
	seen := make(map[string]bool)
	for i, name := range ci.MultiNICInterfaces {
		name = strings.TrimSpace(name)
		id := nicGUID(name)
		var nic nicInterface
		for _, candidate := range inventory {
			if (id != "" && strings.EqualFold(id, candidate.ID)) || (id == "" && strings.EqualFold(name, candidate.Name)) {
				nic = candidate
				break
			}
		}
		if nic.ID == "" {
			if id == "" {
				return nil, fmt.Errorf("multi-nic: interface %q not found; use a GUID for an unplugged adapter", name)
			}
			nic = nicInterface{ID: id, Name: name}
		}
		id = strings.ToLower(nic.ID)
		if seen[id] {
			return nil, fmt.Errorf("multi-nic: multiple selectors resolve to the same adapter %s", id)
		}
		seen[id] = true
		weight := int64(1)
		if len(ci.MultiNICWeights) != 0 {
			if i >= len(ci.MultiNICWeights) {
				return nil, errors.New("multi-nic: requires one weight per interface")
			}
			weight, err = strconv.ParseInt(ci.MultiNICWeights[i], 10, 32)
			if err != nil || weight < 1 || weight > 10000 {
				return nil, errors.New("multi-nic: weights must be in 1..10000")
			}
		}
		m.nics = append(m.nics, &nicState{nicInterface: nic, weight: weight})
	}
	return m, nil
}

func (m *multiNIC) selectNIC(excluded map[string]bool) (nicInterface, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshLocked()
	now := m.now()
	var best *nicState
	var total int64
	for _, n := range m.nics {
		if !n.Up || n.IP == nil || now.Before(n.retryAt) || excluded[n.ID] {
			n.current = 0
			continue
		}
		n.current += n.weight
		total += n.weight
		if best == nil || n.current > best.current {
			best = n
		}
	}
	if best == nil {
		return nicInterface{}, errors.New("multi-nic: no available configured IPv4 interface (links down or dial backoff active)")
	}
	best.current -= total
	return best.nicInterface, nil
}

func sameNIC(a, b nicInterface) bool {
	return a.Index == b.Index && a.Up == b.Up && a.IP.Equal(b.IP)
}

func (m *multiNIC) refreshLocked() {
	now := m.now()
	if now.Sub(m.refreshed) < nicRefreshInterval {
		return
	}
	m.refreshed = now
	inventory, err := m.enumerate()
	for _, n := range m.nics {
		fresh := nicInterface{ID: n.ID, Name: n.Name}
		if err == nil {
			for _, candidate := range inventory {
				if strings.EqualFold(candidate.ID, n.ID) {
					fresh = candidate
					fresh.ID = n.ID
					break
				}
			}
		}
		if !sameNIC(n.nicInterface, fresh) {
			fs.Debugf(nil, "multi-nic: %s (%s) up=%t IPv4=%s index=%d", fresh.Name, fresh.ID, fresh.Up, fresh.IP, fresh.Index)
			n.current, n.backoff, n.retryAt, n.lastError = 0, 0, time.Time{}, ""
		}
		n.nicInterface = fresh
		if err != nil {
			n.lastError = fmt.Sprintf("enumerate adapters: %v", err)
		}
	}
}

func (m *multiNIC) state(id string) *nicState {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, n := range m.nics {
		if n.ID == id {
			return n
		}
	}
	panic("multi-nic: selected unknown adapter")
}

func (m *multiNIC) dialContext(ctx context.Context, base net.Dialer, network, address string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" {
		return nil, fmt.Errorf("multi-nic: IPv4 TCP required, got %q", network)
	}
	if base.LocalAddr != nil {
		return nil, errors.New("multi-nic: cannot combine an explicit local address with interface scheduling")
	}
	if base.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, base.Timeout)
		defer cancel()
	}
	if !base.Deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, base.Deadline)
		defer cancel()
	}
	excluded := make(map[string]bool)
	var failures []error
	for range len(m.nics) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		nic, err := m.selectNIC(excluded)
		if err != nil {
			return nil, errors.Join(append(failures, err)...)
		}
		excluded[nic.ID] = true
		n := m.state(nic.ID)
		n.counters.attempts.Add(1)
		attemptCtx, cancel := context.WithTimeout(ctx, nicAttemptTimeout)
		c, err := m.connect(attemptCtx, base, nic, address)
		cancel()
		if err == nil {
			m.mu.Lock()
			if sameNIC(n.nicInterface, nic) {
				n.backoff, n.retryAt, n.lastError = 0, time.Time{}, ""
			}
			m.mu.Unlock()
			n.counters.connections.Add(1)
			n.counters.active.Add(1)
			fs.Debugf(nil, "multi-nic: %s (%s), index %d, TCP %s -> %s", nic.Name, nic.ID, nic.Index, c.LocalAddr(), c.RemoteAddr())
			return &nicConn{Conn: c, counters: &n.counters}, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var dnsErr *net.DNSError
		var addrErr *net.AddrError
		if errors.As(err, &dnsErr) || errors.As(err, &addrErr) {
			return nil, err
		}
		n.counters.failures.Add(1)
		m.mu.Lock()
		if sameNIC(n.nicInterface, nic) {
			n.backoff = min(max(time.Second, 2*n.backoff), 30*time.Second)
			n.retryAt, n.lastError = m.now().Add(n.backoff), err.Error()
		}
		m.mu.Unlock()
		failures = append(failures, fmt.Errorf("multi-nic: %s: %w", nic.Name, err))
		fs.Debugf(nil, "multi-nic: dial via %s failed: %v", nic.Name, err)
	}
	return nil, errors.Join(failures...)
}

func dialNIC(ctx context.Context, d net.Dialer, nic nicInterface, address string) (net.Conn, error) {
	d.LocalAddr = &net.TCPAddr{IP: nic.IP}
	controlContext, control := d.ControlContext, d.Control
	d.ControlContext = func(ctx context.Context, network, address string, c syscall.RawConn) error {
		if controlContext != nil {
			if err := controlContext(ctx, network, address, c); err != nil {
				return err
			}
		} else if control != nil {
			if err := control(network, address, c); err != nil {
				return err
			}
		}
		return bindNIC(c, nic.Index)
	}
	return d.DialContext(ctx, "tcp4", address)
}

func (m *multiNIC) stats() []MultiNICInterfaceStats {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshLocked()
	out := make([]MultiNICInterfaceStats, 0, len(m.nics))
	for _, n := range m.nics {
		address := ""
		if n.IP != nil {
			address = n.IP.String()
		}
		out = append(out, MultiNICInterfaceStats{
			ID: n.ID, Name: n.Name, Index: n.Index, Address: address,
			Available: n.Up && n.IP != nil && !m.now().Before(n.retryAt),
			RetryAt:   n.retryAt, LastError: n.lastError,
			Attempts: n.counters.attempts.Load(), Connections: n.counters.connections.Load(),
			Active: n.counters.active.Load(), Failures: n.counters.failures.Load(),
			RxBytes: n.counters.rx.Load(), TxBytes: n.counters.tx.Load(),
		})
	}
	return out
}

type nicConn struct {
	net.Conn
	counters  *nicCounters
	closeOnce sync.Once
	closeErr  error
}

// SyscallConn preserves access to socket options such as DSCP.
func (c *nicConn) SyscallConn() (syscall.RawConn, error) {
	if conn, ok := c.Conn.(syscall.Conn); ok {
		return conn.SyscallConn()
	}
	return nil, errors.New("multi-nic: connection has no raw socket")
}

func (c *nicConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.counters.rx.Add(int64(n))
	return n, err
}

func (c *nicConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.counters.tx.Add(int64(n))
	return n, err
}

func (c *nicConn) Close() error {
	c.closeOnce.Do(func() {
		c.closeErr = c.Conn.Close()
		c.counters.active.Add(-1)
	})
	return c.closeErr
}
