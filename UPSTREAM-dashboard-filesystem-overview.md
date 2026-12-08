# Upstream proposal: Type-grouped host overview with relevant metrics

**Date:** 2026-12-08  
**Against:** cmonit @ 6429c06 (github.com/ocochard/cmonit)  
**Motivation:** One flat service table with PID/CPU/Memory columns is useless
for filesystems, programs and networks. Operators need glanceable values per
Monit service type without opening every detail page.

## Problem

- Collector already stores type-specific tables (`filesystem_metrics`,
  `program_metrics`, `network_metrics`, `latest_metrics` for system).
- Detail pages already render these metrics.
- Host overview (`dashboard.html`) used one mixed table; most columns were
  empty for non-process services.
- Filesystem mount path is shown in Monit HTML (`Path: /srv`) but usually
  **absent** from collector XML (Monit 6.x). Block device origin
  (`/dev/mapper/…`) is never exported by Monit.

## Proposed UX

On `/host/{id}`, replace the single service table with **one collapsible
`<details>` section per Monit service type**:

| Type | Columns (beyond Service / Status / Monitor / Actions) |
|------|--------------------------------------------------------|
| System (5) | Load 1/5/15, CPU (user+system), Memory, Swap |
| Filesystem (0) | Mount, Used %, Used / Free / Total (GB) |
| Process (3) | PID, CPU %, Memory % (+ MB) |
| Program (7) | Exit status, truncated output |
| Network (8) | Link up/down, link speed, RX/TX byte rate |
| Other | Status/Monitor/Actions only |

Default open: System + Filesystem always; any group with `status != OK`.

Display order: System → Filesystem → Process → Program → Network → rest.

### Filesystem mount path

1. Parse optional `<path>` from collector XML when present.
2. Store `filesystem_metrics.path` (schema v19).
3. If XML omits path, infer from the service name. Monit forbids names that
   start with `/`, so recommended agent config is:
   `check filesystem srv with path /srv` (and `root` for `/`).
   cmonit maps `root`→`/`, `srv`→`/srv`, etc.
4. Overview Mount column + detail page Mount field.
5. Device → mount (`/dev/mapper/OVH-srv → /srv`) remains out of scope:
   Monit does not expose the block device.

## Code changes

### `internal/web/handler.go`

- Add `ServiceTypeGroup` and `HostWithServices.ServiceGroups`.
- Extend `Service` with optional overview fields:
  `MountPath`, `Block*`, `Load*`, `SwapPercent`, `ExitStatus`, `ProgramOutput`,
  `LinkState`, `LinkSpeed`, `DownloadBytesNow`, `UploadBytesNow`.
- `enrichServiceOverviewMetrics()` — attach latest metrics by type
  (reuses existing `getFilesystemMetrics` / `getSystemMetricsForService` /
  `getProgramMetrics` / `getNetworkMetrics`).
- `buildServiceTypeGroups()` — group + order + `HasIssue`.
- Template helpers: `derefInt`, `derefInt64`, `formatBitRate`, `formatByteRate`.

### `internal/web/handlers_status.go`

- `getHostDetailData`: set `host.ServiceGroups = buildServiceTypeGroups(...)`.
- `getFilesystemMetrics`: select `path`.

### `internal/parser/xml.go` / `internal/db/*`

- Optional filesystem `Path` on service structs.
- `filesystem_metrics.path` + migration v18→v19.
- Store path from XML or infer from service name when it starts with `/`.

### `internal/web/templates/dashboard.html` / `service.html`

- Render `{{range $host.ServiceGroups}}` with `<details>` + type-specific
  `<table>` headers/cells (incl. Mount for type 0).
- Service detail shows Mount when available.

## Files touched

- `internal/web/handler.go`
- `internal/web/handlers_status.go`
- `internal/web/templates/dashboard.html`
- `internal/web/templates/service.html`
- `internal/parser/xml.go`
- `internal/db/schema.go`
- `internal/db/storage.go`

## Related fix (schema v20)

Program rows disappeared intermittently: Monit reports `<monitor>` as a bitmask
(`4` = Waiting on `every N cycles` skip). The old `CHECK (monitor <= 2)` rejected
those inserts; stale-service cleanup then deleted the Program services. Bridges
also send `link_duplex=-1` (unknown), which failed `network_metrics` inserts.
v20 rebuilds both CHECKs (`monitor <= 7`, `duplex IN (-1,0,1)`).

## Follow-up: Virtual Machines overview (KVM)

Opt-in via config (default **off**):

```toml
[web]
virsh_overview = true
# virsh_overview_service = "virsh-running"   # optional
```

When enabled, cmonit parses that Monit **program** check
(`virsh list --state-running --title`) into a **Virtual Machines** table
(directly under System) and hides the check from the Program group.
See `internal/web/virsh.go`.

Native Monit has no VM check type; a custom-type patch is sketched in
`docs/TODO-monit-custom-check-type.md` (optional upstream work).

## Out of scope / follow-ups

- Global status page (`/`) still host-level only; could show worst FS % later.
- `network_metrics` may be empty depending on collector/agent; UI still shows
  Status/Monitor and “—” for missing rates.
- N+1 metric lookups per service; batch if host service counts grow large.
- Block-device origin requires OS tools (`findmnt`) or a Monit enhancement.

## Verify

1. Open `/host/{id}` — see collapsible groups per type.
2. Filesystem rows show Mount, %, and used/free/total GB.
3. System row shows load / CPU / memory / swap.
4. Program rows show exit + output snippet.
5. Detail pages show Mount when path is known.
6. After agents rename FS checks to the mount path, Mount fills even without
   XML `<path>`.
