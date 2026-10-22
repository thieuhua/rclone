# Multi-NIC implementation and validation

Date: 2026-10-22 (Asia/Saigon). Branch: `feature/multi-nic-transport`.
Base: `0c9826d34`, rclone v1.76.0-DEV, Go 1.27.0, Windows 11 amd64.
See [the design](multi-nic-design.md) for source inspection and architecture.

## Changes by phase

| Phase | Files | Decision and result |
| --- | --- | --- |
| 1 | `docs/multi-nic-design.md` | Inspect common dialer, pooling, backend coverage, Windows API and safety boundaries before transport edits. |
| 2–3 | `fs/config.go`, `fs/multi_nic.go`, `fs/fshttp/dialer.go`, `fs/fshttp/multi_nic.go`, `multi_nic_windows.go`, `multi_nic_other.go` | Disabled by default. Schedule new IPv4 TCP connections, bind both current source address and physical interface with IP_UNICAST_IF. Keep HTTP/TLS/proxy/pool behavior. Smooth weighted RR; atomic socket counters. |
| 4 | `fs/fshttp/multi_nic.go` and its tests | Refresh adapter GUID → alias/index/preferred IPv4 on demand, at most once per second. Exclude down/absent/addressless adapters. Dial failures back off 1, 2, 4, 8, 16, 30 seconds. Changes in link/address/index reset backoff. |
| 5 | `fs/config.go`, `fs/multi_nic.go`, `fs/fshttp/multi_nic_rc.go` | Use rclone's CommaSepList flags; validate policy, weights, duplicates and --bind conflict. Authenticated `multi-nic/stats` reports adapter status and counters. |
| 6 | `fs/multi_nic_test.go`, `fs/fshttp/multi_nic_test.go`, `multi_nic_windows_test.go`, `multi_nic_integration_windows_test.go` | Automated unit/race/Windows socket tests and opt-in physical traffic / manual hotplug integration tests. |
| 7 | `bin/multi-nic-benchmark.ps1`, this report | Isolated rcd processes perform concurrent copyurl jobs or one larger copyurl download; collect CPU, peak memory, file bytes, TCP counters, physical counters, job errors and retry log events. |

No backend-specific changes. No production task, mount, configuration, route,
interface metric, firewall or VFS cache changes. Builds, downloads, raw results
and the detached baseline checkout are under ignored `_junk/multi-nic/`.
No binary is part of the source changes.

## Usage

For Windows mounting, build with the same settings as this repository's Windows CI:

```powershell
$env:CGO_ENABLED = '0'
go build -tags cmount -o _junk/multi-nic/rclone-mount.exe .
```

The mount-capable binary and mount command were verified, and the installed
WinFsp runtime was detected.
The plain `go build` binary used for transport benchmarks does not include
the Windows mount command. Build outputs remain in ignored scratch storage.

```
rclone <command> <arguments> --multi-nic --multi-nic-interfaces "Wi-Fi,Wi-Fi 2"
rclone <command> <arguments> --multi-nic --multi-nic-interfaces "{GUID-1},{GUID-2}" --multi-nic-policy weighted-round-robin --multi-nic-weights "3,1"
```

Use real adapter GUIDs from `Get-NetAdapter | Select Name,InterfaceGuid`.
Aliases resolve to GUIDs when the scheduler is initialized. A GUID can refer
to an adapter absent at startup; an unknown alias is an error. Selectors that
resolve to the same adapter are rejected. One adapter is also supported for
an enforced physical-interface baseline. `--bind` remains unchanged when the
feature is off and conflicts with enabling it.

Connect attempts try each eligible adapter at most once. Each attempt has a
5-second cap within the original overall connect timeout/deadline. A dial
error can quarantine a path even if the remote destination caused the error;
this is a conservative reachability heuristic. DNS/address errors and caller
cancellation do not quarantine adapters. All-unavailable returns a dial error;
it does not stop rclone. Normal backend/operation retry policy still applies.

Counters are available through an explicitly enabled RC server:
`rclone rc multi-nic/stats` (with that server's address/authentication options).
An RC stats query also refreshes inventory. The implementation does not start
an RC server or a monitoring goroutine itself.

## Automated checks

The tests were written and run before implementing the missing scheduler APIs.
Recovery tests then reproduced stale link/address state before refresh was
implemented. Checks executed:

* `go build -o _junk/multi-nic/rclone.exe .` — passed.
* `go test -race ./fs ./fs/fshttp ./fs/config/configflags ./fs/rc` — passed.
  Covers CSV configuration, invalid/conflicting settings, adapter resolution,
  alias/GUID duplicates, equal and weighted distribution, 100 concurrent
  connections, concurrent refresh, counters, single healthy interface,
  cancellation/deadlines, bounded retries/backoff, enumeration failure,
  removal/recovery, DHCP/index/alias change, absent GUID recovery, --bind,
  proxy behavior, RC stats and HTTP/2 reuse.
* `go vet ./fs ./fs/fshttp ./fs/config/configflags` — passed.
* `GOOS=linux CGO_ENABLED=0 go test -c -o _junk/multi-nic/fshttp-linux.test ./fs/fshttp`
  — cross-compilation passed; Linux execution was not performed.
* Real Windows enumeration and IP_UNICAST_IF socket setter/getter tests — passed.
* CLI smoke checks — default disabled stats empty; CSV aliases/GUIDs/weights
  parse; --multi-nic with --bind returns a clear configuration error.

The HTTP/2 test confirms ten sequential requests reuse one TCP connection.
It explicitly initializes an independent HTTP/2 fixture: the existing
NewTransportCustom copies public fields from http.DefaultTransport, which
may already contain another transport's initialized TLSNextProto map. That
pre-existing default-copy behavior is outside this change.

The full quicktest equivalent, `RCLONE_CONFIG=<nonexistent scratch path>
go test -p 4 ./...`, was attempted and **did not pass**. Failing packages:
ftp, hdfs, seafile, sftp, sia, smb, swift, webdav, fs/config, fs/logger and
fs/sync. The backend harness attempts to execute Unix test-server scripts;
SFTP shell tests require Unix commands; password-command tests cannot find
an external `echo`; logger tests invoke Windows `sort` with Unix arguments.
The sync failure is a local directory modification-time difference of
630.5 microseconds against a 100-nanosecond precision assertion. The full run
passed fs/fshttp, fs/operations, VFS/cache packages and the other completed
packages. The raw log is `_junk/multi-nic/quicktest.log`; these unrelated
failures are not suppressed or fixed by this feature.

Representative fs/config password-command, fs/logger and fs/sync directory
mtime failures were also reproduced in a detached checkout of the untouched
base commit (`_junk/multi-nic/baseline`). The baseline mtime mismatch was
527.8 microseconds. Its test log is `_junk/multi-nic/baseline-tests.log`.

## Physical adapter traffic: passed

Command (environment variables apply only to the test process):

```powershell
$env:RCLONE_MULTI_NIC_TEST_INTERFACES = 'Wi-Fi,Wi-Fi 2'
$env:RCLONE_MULTI_NIC_TEST_URL = 'https://speed.cloudflare.com/__down?bytes=2097152'
go test ./fs/fshttp -run '^TestMultiNICWindowsTraffic$' -count=1 -v
```

The test holds four concurrently connected sockets before releasing downloads.
It uses the production dialer, validates TLS normally, checks source addresses
and IP_UNICAST_IF on every socket, and reads GetIfEntry2Ex hardware counters.
The HTTPS test fixture speaks HTTP/1.1 explicitly; it does not alter the
application's HTTP/2 settings. Observed results:

| Adapter | GUID | Observed DHCP IPv4 | IPv4 index | Connections | Payload received | Physical RX delta | Physical TX delta |
| --- | --- | --- | ---: | ---: | ---: | ---: | ---: |
| Wi-Fi | `{cfa7b508-d837-45fa-bad9-2a136a448b50}` | 10.32.222.46 | 24 | 2 | 4,194,304 B | 4,479,932 B | 204,059 B |
| Wi-Fi 2 | `{0e7f23f8-c90c-43d9-aa8a-b97ba4e0736c}` | 10.32.226.208 | 34 | 2 | 4,194,304 B | 4,476,082 B | 109,104 B |

All four downloads succeeded; no failed dials. These addresses are observations,
not configuration. Both returned hardware interface flags. Socket RX counters
were 4,213,533 and 4,213,437 bytes including TLS records. Physical counters
include link overhead and other processes; the single-interface benchmark
controls below provide additional evidence of the association. Packet capture
with flow attribution is preferable if background traffic obscures counters.

## Preliminary benchmark: completed with limits

Run:

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File .\bin\multi-nic-benchmark.ps1 -Repeats 1
```

The execution policy override is process-local. The script starts only its own
hidden rcd processes with random loopback ports/authentication and nonexistent
scratch configs, then stops those processes. It retains all downloads and logs;
it never touches a mount or deletes cache. For a repeatable experiment use
`-Repeats 3` or more and a controlled `-URLTemplate` supporting `{bytes}`.

Endpoint: Cloudflare public speed-test download. Multiple-file workload: four
concurrent 2,097,152-byte copyurl jobs in one rclone process. Larger workload:
one 10,000,000-byte sequential copyurl download. HTTP keep-alive and HTTP/2
settings were left at defaults; trace logs in this run negotiated HTTP/1.1.
The endpoint rejected an initial 16,777,216-byte request with HTTP 403, so that
failed attempt was retained separately and a verified 10,000,000-byte request
was used for all cases below. No attempt was made to bypass endpoint controls.

| Policy | Workload | Aggregate MiB/s | TCP counts Wi-Fi / Wi-Fi 2 | Socket RX MiB/s Wi-Fi / Wi-Fi 2 | Physical RX MiB/s Wi-Fi / Wi-Fi 2 | CPU seconds | Peak working set MiB |
| --- | --- | ---: | --- | --- | --- | ---: | ---: |
| Wi-Fi only | 4 files | 5.135 | 4 / 0 | 5.158 / 0 | 5.325 / 0.017 | 0.219 | 55.6 |
| Wi-Fi 2 only | 4 files | 0.640 | 0 / 4 | 0 / 0.643 | 0.018 / 0.682 | 0.641 | 60.0 |
| Round-robin | 4 files | 0.934 | 2 / 2 | 0.469 / 0.469 | 0.520 / 0.502 | 0.609 | 58.3 |
| Weighted 3:1 | 4 files | 2.276 | 3 / 1 | 1.714 / 0.571 | 1.784 / 0.607 | 0.312 | 56.8 |
| Wi-Fi only | 10 MB | 6.161 | 1 / 0 | 6.173 / 0 | 6.420 / 0.015 | 0.141 | 52.0 |
| Wi-Fi 2 only | 10 MB | 0.763 | 0 / 1 | 0 / 0.764 | 0.022 / 0.808 | 0.328 | 55.1 |
| Round-robin | 10 MB | 5.396 | 1 / 0 | 5.407 / 0 | 5.779 / 0.024 | 0.141 | 52.2 |
| Weighted 3:1 | 10 MB | 6.024 | 1 / 0 | 6.036 / 0 | 6.273 / 0.039 | 0.109 | 53.4 |

All eight completed workloads had zero job errors, failed dials and retry log
events. The script also records core accounting errors, per-interface TX bytes,
physical RX/TX totals and mean CPU cores in JSON. Raw successful run:
`_junk/multi-nic/benchmark-20261022-134259-89f8ba/results.json`.

These are single short samples, with the production process and regression
checks still present. Physical rates include unrelated traffic. They are not
steady-state bandwidth measurements. In this sample Wi-Fi 2 was much slower;
fixed allocation to that adapter lengthened completion of the four-file batch.
No aggregate speedup is claimed. The single sequential download uses one TCP
connection and therefore one adapter. The controlled Drive range-download
experiment below supplements this small public-endpoint test.

## Isolated Google Drive test mount

A writable `T:` test mount was created in the current admin session using the
mount-capable build and the user-selected `gdrive_thieuhh12` remote. Its cloud
folder is `MultiNIC-Test-20261022-155653`, separate from the production mount's
`gdrive:VDISK/G`. A copy containing only the selected remote is stored under
`_junk/multi-nic/test-drive-T/`, with directory access restricted to the current
admin SID and SYSTEM. The user explicitly authorized copying this remote's
configuration. The production configuration's SHA-256 was unchanged after
creation and read/write verification; RcloneMountG remained Running.

The mount uses round-robin, both adapter GUIDs, its own authenticated loopback
RC endpoint, separate logs and a separate full VFS cache capped at 2 GiB.
Reading README.txt through T: and writing WRITE-CHECK.txt through T: succeeded;
the written file was also verified directly in the cloud test folder. Both
configured adapters established connections in the mount process. Wi-Fi 2's
startup address was resolved as 10.32.227.86, illustrating why a saved IP address
must not be used. This is startup resolution evidence, not a physical hotplug
test.

The same test folder contains eight 4 MiB files under `small/`, one 64 MiB
file under `large/`, and an uploaded SHA-256 manifest. These generated files
contain no user data. The benchmark can read those folders directly through
the Drive backend, with separate local output directories, avoiding the mount's
VFS cache. The benchmark helper accepts `-Config`, `-SmallSource` and
`-LargeSource` for this mode; it uses eight file transfers and four range-download
streams above a 32 MiB cutoff with 16 MiB chunks. The first Drive benchmark
used the default 64 MiB chunk size, which capped the 64 MiB file at one actual
stream despite requesting four. Logs exposed that mismatch; the helper sets
an explicit chunk size so the parallel range-download workload is measurable.

Private test controls are `start-test.ps1`, `stop-test.ps1` and `session.json`
under `_junk/multi-nic/test-drive-T/`. The stop helper validates the exact saved
process identity and checks for pending uploads before requesting graceful
shutdown of that test process. It retains test cache and cloud files. The mount
is an independent process in the current session; no scheduled task was added
or modified.

The original configuration's hash later changed at 16:28:47. Its production
`gdrive` token then had expiry 17:28:46, consistent with the existing daemon's
normal OAuth refresh. The original `gdrive_thieuhh12` token still had its old
03:12:53 expiry; the separate test copy had refreshed it to 17:10:50 at 16:10:51.
All 15 test-process configuration-load log entries referenced the private test
file. The production task remained Running and its original PID 26800 remained
present. The test did not edit or restore the production configuration.

## Controlled Drive benchmark results

Sources were the isolated test folder's eight 4 MiB files and one 64 MiB file.
Each case used a fresh rcd process, the separate test configuration and new local
download directories. The large-file comparison below used four actual parallel
streams and four 16 MiB chunks, confirmed in the logs. HTTP/2 was not disabled;
these traces did not negotiate h2. Physical rates include other processes and
the continuing production mount. These are single samples, not capacity estimates.

| Policy | Workload | Completed MiB/s | TCP counts Wi-Fi / Wi-Fi 2 | Socket RX MiB/s Wi-Fi / Wi-Fi 2 | Physical RX MiB/s Wi-Fi / Wi-Fi 2 | CPU seconds | Peak working set MiB |
| --- | --- | ---: | --- | --- | --- | ---: | ---: |
| Wi-Fi only | 8 files / 32 MiB | 3.312 | 8 / 0 | 3.353 / 0 | 3.548 / 0.013 | 0.438 | 69.8 |
| Wi-Fi 2 only | 8 files / 32 MiB | 0.348 | 0 / 8 | 0 / 0.356 | 0.029 / 0.383 | 2.828 | 81.2 |
| Round-robin | 8 files / 32 MiB | 0.651 | 4 / 4 | 0.331 / 0.333 | 0.363 / 0.354 | 1.734 | 80.4 |
| Weighted 3:1 | 8 files / 32 MiB | 0.860 | 6 / 2 | 0.653 / 0.220 | 0.718 / 0.241 | 1.500 | 74.2 |
| Wi-Fi only | 64 MiB / 4 streams | 3.678 | 4 / 0 | 3.695 / 0 | 3.886 / 0.013 | 1.078 | 60.6 |
| Wi-Fi 2 only | 64 MiB / 4 streams | timeout | 0 / 4 | 0 / 0.167 | 0.021 / 0.183 | 6.266 | 65.9 |
| Round-robin | 64 MiB / 4 streams | 0.451 | 2 / 2 | 0.226 / 0.229 | 0.254 / 0.246 | 4.109 | 63.9 |
| Weighted 3:1 | 64 MiB / 4 streams | 1.709 | 3 / 1 | 1.285 / 0.430 | 1.392 / 0.455 | 1.500 | 62.1 |

All completed cases had zero job errors, failed dials and retry log events.
Wi-Fi 2 alone received 49.25 of 64 MiB before the 300-second controller limit;
the job was canceled and its incomplete file retained. No completed-file
throughput is assigned to it. Its job reports context cancellation plus the
explicit timeout, zero failed TCP dials and zero retry log events. Availability
indicates eligibility for new connections, not a throughput or reliability score.

Exploratory runs using the default 64 MiB chunk size completed the sequential
file on Wi-Fi at 1.988 MiB/s and Wi-Fi 2 at 0.504 MiB/s. One sequential
round-robin run exceeded 300 seconds; its cause is not established. It is retained
as `aborted-run.json` rather than omitted. The helper records later timeouts in
result JSON, cancels only that test job, continues the comparison matrix and
returns a failing exit status if any case failed. The production mount and T:
remain independent of benchmark process shutdown.

The completed downloads, including the two successful exploratory sequential
cases, total 37 files. Every file matched the original pre-upload SHA-256
manifest. The verification record is
`_junk/multi-nic/test-drive-T/hash-verification.json`. Raw runs:

* `_junk/multi-nic/benchmark-20261022-161432-9094e6/` — initial comparison and serial timeout.
* `_junk/multi-nic/benchmark-20261022-162625-0bd8a1/` — weighted multi-file case.
* `_junk/multi-nic/benchmark-20261022-162709-667d4e/` — four-stream comparison.

This verifies actual concurrent TCP distribution and adapter octet increases
for both multi-file and range-download workloads through the Drive backend.
The slower adapter reduced batch completion speed in this sample; neither
two-adapter policy beat Wi-Fi alone. Timeouts need further investigation and
repeat measurements before considering production rollout. No adaptive tuning
or global network configuration changes were made.

## Manual physical recovery: pending

Automated failure, DHCP, index-change and recovery tests pass. Actual unplug /
replug with a changed DHCP lease has **not been performed**: either adapter
may carry the production G: mount. No uninterrupted-transfer claim is made.

During an externally arranged safe test window, keep the two integration
variables above and set:

```powershell
$env:RCLONE_MULTI_NIC_HOTPLUG_GUID = '{GUID-of-adapter-to-remove}'
go test ./fs/fshttp -run '^TestMultiNICWindowsHotplug$' -count=1 -v -timeout 4m
```

The observer waits up to three minutes for actual link loss, verifies a new
download succeeds through the healthy adapter, then waits for the same GUID
to return with a **different** preferred IPv4 address. It verifies a download
from the new address and physical RX delta on that adapter. The test never
disables an adapter, renews DHCP, changes routes or controls the production
mount. Hardware manipulation and arranging a new DHCP lease are external to
the test. Existing sockets on a removed adapter may fail.

## Remaining limits and next steps

* Windows IPv4 TCP only. IPv6, UDP/QUIC and Unix sockets are explicitly rejected
  on the opted-in dialer. DNS uses the system resolver; proxy traffic selects
  the interface to the proxy.
* No request-level rebalancing. One keep-alive/HTTP/2 TCP connection stays on one
  adapter; one stream cannot be striped. No per-adapter HTTP pools were added
  because connection-bound backend sessions and pool limits must be preserved.
* Health is refreshed for new dials and stats queries. Existing pooled sockets
  are not proactively closed or migrated. A transfer can fail on disconnect.
* Scheduler instances/counters are retained for the process lifetime and shared
  by identical interface/policy/weight option sets. Changing those options
  creates separate state; there is no adaptive bandwidth tuning.
* Next acceptance checks: safe physical unplug/replug/new-DHCP exercise,
  repeated controlled workloads and investigation of the recorded timeouts, and operation
  under a separate SYSTEM test process before any production rollout.
