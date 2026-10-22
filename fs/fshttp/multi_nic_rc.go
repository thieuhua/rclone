package fshttp

import (
	"context"

	"github.com/rclone/rclone/fs/rc"
)

func init() {
	rc.Add(rc.Call{
		Path:  "multi-nic/stats",
		Title: "Show configured Multi-NIC adapters and TCP counters",
		Help: `Returns interfaces with their GUID, alias, IPv4 address, availability,
dial backoff, last dial error, attempted/established/active connections, failed
connection attempts, and bytes read/written at the TCP layer. Counters are
shared by dialers with identical Multi-NIC options. Byte counts include TLS
records and exclude link overhead. Empty when Multi-NIC is disabled.
Adapter state is refreshed on demand, at most once per second.`,
		Fn: func(ctx context.Context, in rc.Params) (rc.Params, error) {
			stats, err := MultiNICStats(ctx)
			return rc.Params{"interfaces": stats}, err
		},
	})
}
