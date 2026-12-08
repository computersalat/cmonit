# ToDo: Monit patch for a custom / pluggable check type

**Status:** research / sketch only — not started  
**Context:** KVM hosts expose `virsh list` via a Monit **program** check
(`virsh-running`). cmonit already renders that as a dedicated
“Virtual Machines” overview table. Native Monit UI still treats it as Program
(truncated output, no Id/Name/Status/Title columns).

## Question

Can Monit grow a first-class check type (e.g. `check virtualmachine` or a
generic `check custom`) so the built-in HTML/XML UI can show structured rows
like Filesystem / Network?

## Short answer

**Not without a Monit source patch.** Upstream Monit hard-codes service types
in the parser and UI; there is no extension API for new types.

Known built-in types (Monit 5.x/6.x style):

| # | Type        |
|---|-------------|
| 0 | Filesystem  |
| 1 | Directory   |
| 2 | File        |
| 3 | Process     |
| 4 | Host / net  |
| 5 | System      |
| 6 | Fifo        |
| 7 | Program     |
| 8 | Network     |

There is **no** VM / domain / libvirt type.

## What a sensible patch would touch

Rough surface area (Tenable/Monit or Bitnami/monit-style tree):

1. **`monit.h` / enums** — add `Service_Type` value (e.g. `Service_Type_VirtualMachine = 9` or a generic `Service_Type_Table = 9`).
2. **`p.y` (config parser)** — grammar for something like:
   ```
   check virtualmachine NAME
     with program "/usr/bin/virsh …"
     if status != 0 then alert
   ```
   or a more generic:
   ```
   check table NAME
     with program "…"
     with columns "Id,Name,Status,Title"
   ```
3. **Collector / protocol** — emit structured XML (rows/columns) instead of a
   single program `<output>` blob, **or** keep program output and add a typed
   wrapper so UIs know how to parse it.
4. **`http/…` HTML** — new section renderer analogous to filesystem/network
   tables (Id, Name, Status, Title).
5. **Status / validate / tests** — CLI `monit status`, validate config, unit tests.

## Realistic alternatives (preferred unless we fork Monit)

| Approach | Pros | Cons |
|----------|------|------|
| **Program check + cmonit overview** (current) | No Monit fork; works today | Native Monit UI stays crude |
| **Program + `every` + alert only** | Minimal | No overview UX |
| **Upstream feature request** | Shared maintenance | Slow / may be rejected |
| **Full custom type patch** | Native UI | Fork maintenance, protocol bump, M/monit upgrades painful |

## Recommendation

1. Keep **cmonit** as the rich overview (opt-in: `[web] virsh_overview = true`).
2. Treat a Monit custom-type patch as **optional upstream work**: only worth it if
   we need the same table inside Monit’s own HTTP UI on every host without cmonit.
3. If patching: prefer a **generic “table/program” type** (columns from config)
   over a libvirt-specific type — more reuse, less politics upstream.

## Acceptance criteria (if we ever implement)

- [ ] Config parses a new check kind without breaking existing configs
- [ ] XML/status export includes structured rows (not only free-text output)
- [ ] Monit HTML shows a multi-column table
- [ ] Documented migration for cmonit (type id + metrics table)
- [ ] Package build for our SUSE/OBS hosts

## Non-goals

- Embedding libvirt API inside Monit
- Replacing Ansible `monit_services_extra` program checks short-term
