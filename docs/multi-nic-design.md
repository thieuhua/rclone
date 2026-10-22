# Multi-NIC transport (Windows IPv4)

Implementation, test results and remaining hardware checks are recorded in
[multi-nic-validation.md](multi-nic-validation.md).

## Repository inspection (2026-10-22)

Base: `master`, commit `0c9826d34`; version `v1.76.0-DEV`
(`fs/versiontag.go`, `fs/versionsuffix.go`). Work branch:
`feature/multi-nic-transport`. The worktree was clean before this work.
The installed compiler is Go 1.27.0 on windows/amd64; go.mod requires 1.26.0.

* `fs/fshttp/http.go:NewTransportCustom` builds the shared HTTP transport.
  It inherits Go transport defaults, configures environment/explicit proxies,
  TLS verification, client certificates, CA certificates, compression,
  keep-alive, and timeouts. Its DialContext creates an fshttp dialer per TCP
  connection. `NewClient` creates transports; `NewTransport` uses sync.Once.
* `fs/fshttp/dialer.go:NewDialer` configures net.Dialer, --bind, connect timeout,
  and TCP keep-alive. `DialContext` sets DSCP and wraps connections with idle
  deadlines and transport bandwidth accounting. There is no existing
  platform-specific physical-interface binding in this path.
* `fs/config/configflags/configflags.go:SetFlags` resolves --bind once into
  `fs.ConfigInfo.BindAddr`; the dialer sets net.Dialer.LocalAddr. Unspecified
  bind addresses also select IPv4/IPv6 explicitly in DialContext.
* HTTP pooling is Go's http.Transport pool. MaxIdleConnsPerHost is
  `2*(Checkers+Transfers+1)`; total idle limit is twice that; idle timeout is
  60 seconds. The inherited ForceAttemptHTTP2 is true. --disable-http2 and
  --disable-http-keep-alives already exist. Requests/streams are not TCP
  connections: one HTTP/2 connection may carry an entire workload.
* Go transport performs its normal safe connection retries. Backend pacers
  (`fs/pacer.go`, `lib/pacer`) and `fs/fserrors` control low-level retries;
  `cmd/cmd.go` handles operation retries. Multi-NIC must only retry connection
  establishment, never replay a request body or a transfer itself.
* Direct shared HTTP users include azureblob, b2, box, cloudinary, doi, dosya,
  drime, drive, fichier, filefabric, filelu, filescom, gofile,
  googlecloudstorage, googlephotos, http, iclouddrive, imagekit,
  internetarchive, internxt, jottacloud, koofr, linkbox, mailru, mega,
  netstorage, onedrive, opendrive, oracleobjectstorage, pcloud, pikpak,
  pixeldrain, premiumizeme, protondrive, putio, qingstor, quatrix, s3,
  seafile, shade, sia, sugarsync, swift, ulozto and webdav. Additional users
  inherit it through `lib/oauthutil` (including dropbox, hidrive,
  huaweidrive, sharefile, yandex and zoho). Inspect with
  `rg -n 'fshttp|oauthutil' backend lib/oauthutil`.
* FTP, internal SFTP and SMB use NewDialer directly, so the common dialer
  integration also covers their TCP connections. External SSH, third-party
  SDKs using their own clients, QUIC/UDP, local and Unix sockets are outside
  the feature. Proxies select the physical path to the proxy, not its onward
  path. DNS remains the system resolver's responsibility.
* Backend customizations matter: pcloud.newSingleConnClient deliberately sets
  MaxConnsPerHost=1 because file descriptors belong to a single connection.
  WebDAV NTLM is also connection-oriented. Splitting every HTTP transport into
  per-interface pools would change these semantics.

## Integration decisions

Keep one HTTP transport and its existing pool. Add an opt-in scheduler below
HTTP/TLS at the common TCP dialer. Each *new TCP connection* chooses one
available adapter. Keep-alive and HTTP/2 stay enabled; existing connections
retain their adapter. There is no request-level scheduling, forced connection
churn, per-request reconnect, extra pool, or bandwidth optimizer. Therefore
single-origin HTTP/2 may use only one adapter until another TCP connection is
needed. One large sequential download cannot be striped by this feature.
Multiple files/origins or parallel TCP transfers can use both adapters.
Bandwidth improvement is a measured outcome, not a guarantee.

Use these global ConfigOptionsInfo options (no existing name conflicts):

```
--multi-nic
--multi-nic-interfaces "Wi-Fi,Wi-Fi 2"
--multi-nic-policy round-robin
--multi-nic-weights "1,1"
```

Also accept Windows adapter GUIDs in the interfaces list. GUIDs are preferred
for scripts: aliases may be renamed, interface indices and DHCP addresses may
change. Resolve an alias to its GUID at startup and retain that identity on
refresh. Never select an unconfigured adapter or silently use default routing.
Reject duplicate identities, missing adapters at initial resolution, invalid
weights/policy, --bind conflicts and dependent options without --multi-nic.
An adapter present but down is valid; a GUID absent at startup can be retained
for later hotplug. Feature support is initially Windows IPv4 only; other OSes
reject opt-in with a clear error. IPv6 and non-TCP dials fail explicitly when
opted in. Disabled configuration follows the original path.

## Windows socket binding

Enumerate adapters using x/sys/windows.GetAdaptersAddresses(AF_INET), using
AdapterName (GUID), FriendlyName, IfIndex, OperStatus and preferred unicast
IPv4 addresses. Exclude loopback, unspecified, multicast and APIPA addresses.
No shell execution or IP configuration changes are needed by the transport.

Set IPPROTO_IP/IP_UNICAST_IF in net.Dialer.ControlContext before connect, in
addition to LocalAddr set to the freshly resolved IPv4 address. The option's
setter takes the interface index in **network byte order**; its getter returns
**host byte order**. Fail closed if socket configuration fails. Test the option
on a real socket; do not treat a source address as proof of physical egress.

References: [Microsoft IPPROTO_IP socket options](https://learn.microsoft.com/en-us/windows/win32/winsock/ipproto-ip-socket-options),
[GetAdaptersAddresses](https://learn.microsoft.com/en-us/windows/win32/api/iphlpapi/nf-iphlpapi-getadaptersaddresses),
[Go net.Dialer](https://pkg.go.dev/net#Dialer).

## Scheduler and recovery plan

Share scheduler state across dialers with identical interface/policy/weight
configuration, since NewDialer is created on every HTTP dial. Serialize
selection and state updates; never hold the scheduler lock across a dial.
Use smooth weighted round-robin (unit weights for round-robin), retaining
connection attempts, established/active connections, failures, receive/transmit
bytes and current health per interface. Byte counters measure socket payload
(including TLS when applicable), not link overhead or rclone file bytes.

After the basic dialer and tests pass, refresh enumeration on demand at most
once per second. No persistent monitoring goroutine is needed. A changed
address/index or recovered link clears backoff. Quarantine failed dial paths
with bounded exponential backoff; distinguish context cancellation from a
path failure. Try each available configured adapter at most once per dial,
under the original overall connect deadline and bounded per-attempt timeout.
Never terminate the process because all paths temporarily disappear. Existing
connections may fail when an adapter disconnects; normal backend retry policy
still applies. Polling detects changes when new connections are requested,
not while an otherwise idle HTTP/2 connection is reused.

## Validation sequence

1. Pure tests: configuration, resolution/identity, round-robin and weighted
   distribution, concurrent dials, failure/fallback, counters, cancellation
   and disabled/--bind compatibility. Inject inventory, clock and connector.
2. Real Windows socket test: IP_UNICAST_IF setter/getter byte order.
3. Add recovery tests: link down/up, DHCP and index change, unknown GUID
   returning, enumeration failure, bounded backoff and exhausted interfaces.
4. Opt-in integration: controlled external IPv4 endpoint, concurrent sockets,
   source addresses and selected socket option plus physical adapter octet
   deltas (GetIfEntry2Ex/Get-NetAdapterStatistics). Counter deltas include other
   processes; isolate the run and use a capture for definitive attribution if
   production traffic is significant. Never claim that HTTP success proves
   physical distribution. Interactive unplug/replug is manual, because it may
   interrupt the production mount. Do not disable either production adapter.
5. Benchmarks: separate scratch process/config/cache/destination; four cases
   (each adapter alone, RR, weighted RR), multi-file and large download. Record
   aggregate/file and per-interface/socket throughput, connection/failure
   counts, rclone errors/retries, CPU and peak memory. Include repeat runs,
   endpoint/protocol and contention notes. No assumed 2x Wi-Fi speedup.

## Operational boundary

No edits to RcloneMountG, G:, production rclone configuration, VFS caches,
routes, interface metrics or firewall rules. Do not restart the running mount.
Build outputs stay in ignored scratch storage and are never committed. Hardware
hotplug and real transfer benchmarks must be reported separately from simulated
tests; pending hardware exercises are not acceptance evidence.
