# cairn — Agent Workspace & Artifact Service

**`cairn`** is a standalone microservice that gives AI-agent tool calls a shared,
durable place to leave and pick up work. Like the trail-marking stone stacks it is
named for, it lets one containerized tool leave an artifact that another tool —
possibly in a different container, possibly much later — can reliably find. It
pairs an **object store** (the durable, authoritative record of artifacts) with
**Docker named volumes** (an ephemeral POSIX scratchpad that tool containers
mount and share), and owns everything in between: the Postgres metadata DB,
object-store credentials, presigned-URL minting, volume lifecycle, and the
transfer sidecars that move bytes between the two.

Its clients are the sandboxed-execution services in the same family —
**`multitool`** (its first client) and, later, **`rest-pty`** — which only *mount*
volumes and never touch storage directly. Agents talk to `cairn`'s own MCP
endpoint for all artifact operations.

> **Status:** working design. `cairn` is a **new, standalone microservice** —
> *not* part of `multitool`, which is its first *client*.

---

## 0. Motivation

Containerized tool-call instances (e.g. `multitool`'s sandboxed tools) need a way
to **share files between calls** — one tool produces a file, another consumes it —
and to **persist** produced artifacts durably. The host filesystem is off-limits
(the whole point of the sandboxing effort), so a dedicated storage substrate is
needed.

Two distinct needs, deliberately separated:

- **Durable record** — an **object store** holds persisted artifacts. This is the
  system of record; it survives container teardown, workspace teardown, and
  service restarts.
- **Shared scratchpad** — a **Docker named volume** gives containers a POSIX
  filesystem they can mount and share. It is an ephemeral cache, not the record.

**Authority rule:** the **object store is authoritative**; the named volume is a
**disposable cache**. Any file that must survive has to be `upload`ed to the
store. Un-saved scratch in a volume is ephemeral by definition, and may be lost
whenever the volume is reaped.

---

## 1. Architecture: a standalone microservice

```
┌─────────────┐   query workspace → volume name     ┌────────────────────────┐
│  multitool  │───────────────────────────────────▶ │        cairn           │
│  (MCP srv)  │            mount volume             │                        │
└─────────────┘                                     │                        │
┌─────────────┐   (retrofitted, future)             │  Owns:                 │
│  rest-pty   │───────────────────────────────────▶ │  - Postgres DB         │
└─────────────┘                                     │  - Object store + creds│
                                                    │  - Presigned URL mint  │
   Agent talks to the service's MCP endpoint        │  - Volume lifecycle    │
   directly for ALL artifact operations.            │  - Transfer sidecars   │
                                                    │  REST (operator) +     │
                                                    │  MCP (agent)           │
                                                    └────────────────────────┘
```

- `cairn` is **self-contained**: it owns the DB, the object store (and its
  credentials), presigned-URL minting, named-volume lifecycle, and **all
  transfer-sidecar Docker work**.
- **Clients (`multitool`, later `rest-pty`) only mount volumes.** They never touch
  the object store, never run transfer sidecars, never manage volume lifecycle.
- `multitool` exposes **zero** artifact-related MCP tools. The **agent talks to
  the service's own MCP endpoint** for artifact operations, and to `multitool`
  only for tool execution.
- The two MCP servers coordinate **through the shared named volume**, plus
  `multitool`'s single lookup of a workspace (by name → reads the stored
  `VolumeName`, mounts only when `VolumeState = READY`) — they never call each
  other on the artifact data path. The service **owns and returns** the volume
  name; clients never guess or derive it.

### Docker responsibility split

| Component | Docker responsibilities |
|---|---|
| **`cairn`** | Volume lifecycle (create/delete); transfer sidecars (download artifact→volume, upload volume→artifact); the in-use check for volume deletion. |
| **`multitool`** | Runs tool containers; **mounts** workspace volumes into them. No volume lifecycle, no transfer sidecars. |
| **`rest-pty`** (future) | Runs shell-session containers; **mounts** workspace volumes. Same mount-only posture. |

> Three services now need Docker integration (`multitool`, `rest-pty`, `cairn`).
> The reusable Docker components have been factored into **`goutils/runtime`**:
> `docker.go` provides the sandboxed container runtime, and `docker_volume.go`
> provides a `VolumeManager` (create / delete / list / inspect a volume, plus
> the mounter lookup that backs the in-use check). `cairn` builds its volume
> lifecycle and transfer sidecars on these rather than re-implementing Docker
> integration.

---

## 2. Data model

### 2.1 Workspace

**What a workspace represents.** A workspace is the scratch space for a **scope of
work** — a chat session, an agent together with its sub-agents, a whole project. It is
deliberately *not* per-tool-call and *not* per-agent: it is the common ground those
calls and agents work over, the way a developer's project directory is shared by every
tool they run against it.

Everything in a workspace is **mutually accessible to every participant in that scope
of work** — readable, modifiable, and deletable by any container that mounts the
volume. That is the intent, not a concession. A tool that writes a file expects the
next tool, a sub-agent, or a `rest-pty` shell session to be able to pick it up, rewrite
it, or throw it away. Isolation *between* participants is an explicit **non-goal**;
the only boundary `cairn` enforces is the workspace's own edge (§5.1). Sizing that
scope — and so deciding who shares one — is the caller's decision, not this service's.

| Field | Type | Notes |
|---|---|---|
| `ID` | string (UUID) | Primary identity; drives object-key construction **and** the volume name. |
| `Name` | string, unique | How the agent refers to it. Charset restricted to `[A-Za-z0-9_-]`. |
| `Description` | string, optional | Free-text. |
| `VolumeName` | string | The associated volume's name — **derived from `ID`** (`<app-name>-<workspace ID>`) and **persisted** at workspace-create. See below. |
| `VolumeState` | string enum | The workspace's **sole state** — whether its associated volume exists. See §2.1.1. |
| `CreatedAt` | timestamp | — |
| `UpdatedAt` | timestamp | — |

**`VolumeName` is ID-derived and persisted (a convenience cache).** It is computed
once as `<app-name>-<workspace ID>` at workspace-create and stored, so **no client
ever guesses or re-derives it** — `multitool`/`rest-pty` fetch the workspace and
read `VolumeName` directly (the service owns and returns the name). `app-name` is a
**per-deployment config value** (charset `[a-zA-Z0-9-_]`, same class as the
service-level object-key prefix below) that namespaces this deployment's volumes
for `VolumeList` filtering.

- **Why `ID`, not `Name`:** the ID is **immutable**, so the volume name is stable
  across a workspace rename. Rename is therefore a **pure DB update** that never
  touches the volume and needs no volume-state guard (§7.1).
- **Existence is `VolumeState`, not null-ness:** `VolumeName` is **always
  populated** (present from create, even while `VolumeState = NONE`). It is a name
  cache, not an existence flag. **Reader contract: only mount `VolumeName` when
  `VolumeState = READY`.** Keeping the two concerns separate (name = identity,
  state = existence) also lets §8.2.2 reconciliation always know which volume to
  `VolumeInspect`.

**No `Artifact Object Key Prefix` column.** The key prefix is **service-level
config** (same for every workspace). Final object key = `<config prefix>/<random>`.
It carries **no workspace ID**: a storage object can be shared by artifacts in
different workspaces (§2.3). Staging keys do carry it (§8.1).

#### 2.1.1 Workspace `VolumeState` enum (the sole state)
`NONE` ⇄ `READY`

| State | Meaning |
|---|---|
| `NONE` | No volume exists. |
| `READY` | Volume exists and is mountable. |

A workspace's existence **is** its row: it exists (row present) or it doesn't (row
deleted, §4.1). The only thing left to track is whether the workspace's **volume**
exists, which is exactly `VolumeState`; deletion is a plain, atomic row delete
(§4.1), not a state.

**No transient `CREATING`/`DELETING` states.** Volume create and delete are
**synchronous, blocking REST operations** (§4.2) — the call does not return until
Docker has actually created/removed the volume, so the DB column is only written
**after** Docker succeeds. There is no window where the column claims a state
Docker has not reached, and a failed op leaves the column at its prior value. (If
create/delete latency ever becomes unacceptable, async transient states can be
added — deferred until then.)

See §4 for the operator-controlled lifecycle and the teardown guards, and §8.2.2
for reconciliation when Docker drifts from the column.

### 2.2 Artifact

An artifact is a container of versions (§2.4). It points at its **HEAD** version; the
artifact's content is its HEAD's content. The bytes, their size and their content type
belong to the HEAD version's storage object (§2.3), not to the artifact row.

| Field | Type | Notes |
|---|---|---|
| `ID` | string (ULID) | **Sortable** primary identity. |
| `WorkspaceID` | string (UUID), FK | Parent workspace. Backs `list_artifacts`, the `(WorkspaceID, Name)` uniqueness constraint, and `ON DELETE CASCADE` when the workspace row is deleted (§4.1). Not derived from the object key. |
| `Name` | string, unique per workspace | Display name; how the agent refers to it. **No relationship to the object key.** |
| `Description` | string, optional | Free-text. |
| `CurrentVersionID` | string (ULID), FK | The HEAD version (§2.4). No `ON DELETE` action, so the database refuses to delete a version while it is HEAD. |
| `Revision` | int64 | Content counter: `1` at register, `+1` on every HEAD move: each content change (update §6.3, edit §7.6) and each move back to an older version. Never lowered or reset. Renames and description changes leave it alone. **Shown to agents** — it is a counter, not an identifier, so §3 still holds. Backs the edit compare-and-swap (§7.5.2). |
| `MaxVersions` | int, optional | The most versions the artifact keeps. Unset keeps every version; there is no deployment default. See "Version limit" below. |
| `CreatedAt` | timestamp | — |
| `UpdatedAt` | timestamp | — |

- A version's object key is `<config prefix>/<random>` — a **random suffix,
  not the name** — so **rename is a pure DB update** (no object move).
- **Mutable** ≈ `Name`, `Description`, `MaxVersions`. **Immutable** ≈ `ID`,
  `WorkspaceID`. `CurrentVersionID` and `Revision` move together, in the same row
  update, and `Revision` only goes up (§7.5.2).
- **New content adds a version.** Register writes the artifact, its first version, and
  HEAD at that version, at revision 1. An update with new content adds a version on its
  object and moves HEAD to it. An update with content one of the artifact's versions
  already holds adds none: HEAD moves to that version instead, even when it is already
  HEAD (§6.3). HEAD can also move back to any older version of the same artifact, over
  REST (§7.1). Each move is one `UPDATE` setting `current_version_id` and
  `revision = revision + 1`.
- **The artifact and its first version point at each other.** Each foreign key is
  checked as its row is written, so register inserts the artifact with no HEAD, then the
  version, then sets HEAD, all in one transaction. `current_version_id` allows NULL only
  for that step; a committed artifact always has a HEAD.
- **Version limit.** With `MaxVersions` set, the oldest versions past the limit are
  pruned in the same transaction as the write that took the count over it: a new
  version, or a lower limit. HEAD counts toward the limit but is **never pruned**, even
  when it is the oldest. A pruned version's object stays until no version uses it and it
  has aged out; then maintenance removes it (§8.2.1 item 4). The limit is set or removed
  over REST (§7.1); an agent can't set it (§9).

#### 2.2.1 Lost content and deletion

- **Lost content is a HEAD with no object.** When maintenance finds an object's bytes
  gone, it deletes the storage object entry (§2.3). The versions that pointed at it stay,
  with a NULL `ObjectID`. An artifact whose HEAD is one of them has lost its content. It
  is not auto-remediated; the artifact listing can filter for it (§7.1), and an operator
  can then move HEAD to an older version, upload new content, or **delete** the
  artifact. HEAD can move off a version with no object, but never onto one.
- **Purge is a row delete.** Deleting an artifact deletes its row and, by cascade, its
  versions (§4.1, §7.1). The storage objects the versions pointed at are left, rows and
  bytes. Once no version uses one and it has aged out, maintenance deletes its row, then
  its bytes (§8.2.1 item 4). This is the **eventual-consistency** model: the DB is
  authoritative for what exists; the object store is reconciled toward it.
- There is **no pending state**. The two-call upload (§6.1) defers the DB insert until
  **after** `CopyObject`, so a row only ever appears already-committed, pointing at
  bytes that are there — no dangling pending rows by construction.

### 2.3 Storage object

A storage object records one object cairn stored at a **final key** in the bucket.
Staging objects (§8.1) are never recorded. Artifact versions (§2.4) point at it, which
is how the same content is stored once.

| Field | Type | Notes |
|---|---|---|
| `ID` | string (ULID) | Primary identity. |
| `ObjectKey` | string, unique | The complete object key in the store. |
| `Size` | int64 | Size in bytes. |
| `MIMEType` | string | Server-sniffed content type. Advisory metadata only, as for artifacts (§2.2). |
| `Checksum` | string, unique | SHA-256 of the bytes, **standard base64** — the same form the presigned PUT binds as `x-amz-checksum-sha256` (§6.1). The de-dup key. |
| `CreatedAt` | timestamp | — |
| `UpdatedAt` | timestamp | — |

- **The checksum is unique across all workspaces.** The same content is stored once,
  however many artifacts use it. So a storage object belongs to no workspace.
- **Insert after copy.** The row is written only after `CopyObject` has put the bytes
  at the final key, the same rule as §6.1. A row never points at an object that is
  not there yet.
- **Same checksum twice.** An upload looks up its checksum before copying (§6.1 step
  2.2). If an entry already holds the content, the upload uses it, and nothing is
  copied. Two uploads of the same new content at once can both miss the lookup and
  both copy. The second insert then adds nothing and returns a typed "already exists"
  error. The insert uses `ON CONFLICT (checksum) DO NOTHING`, so the transaction stays
  usable (on Postgres a failed insert would abort it). The caller looks up the
  existing entry by checksum in the same transaction and uses it. Its extra copy is
  left for the reaper. A clash on `ObjectKey` is not a de-dup case; it fails as a
  normal insert error.
- **No state, never changed.** An entry is never updated after it is created. When an
  object's bytes are found gone, the entry is deleted rather than flagged.
- **Cairn's own.** Only cairn makes and removes storage objects. A caller can list them
  (§7.1), but never makes a version on one directly. Content always arrives through an
  upload, and the checksum lookup reuses an existing object (§6.1 step 2.2).
- **Two deletes, both row deletes.** Neither touches the bucket. Each audit event keeps
  the key and checksum as the record of where the bytes were.
  - The **routine delete** (the unreferenced object sweep's, §8.2.1 item 4) is refused
    while an artifact version (§2.4) points at the object. It locks the object row,
    then counts the versions. The lock makes it wait for a version insert that has not
    committed yet, and makes any later version insert wait for it. So no version can
    start using the object between the check and the delete.
  - The **missing-object delete** is for bytes that are gone. It deletes the entry even
    while versions point at it. The foreign key sets their `ObjectID` to NULL. Its audit
    event is its own type and lists those versions, so data loss stands apart from
    routine cleanup.

### 2.4 Artifact version

An artifact version is one version of one artifact. It points at the storage object
(§2.3) holding its bytes. The artifact points at one of its versions as HEAD (§2.2).

| Field | Type | Notes |
|---|---|---|
| `ID` | string (ULID) | Primary identity. Sorts versions by creation. |
| `ArtifactID` | string (ULID), FK | Parent artifact. `ON DELETE CASCADE`: deleting the artifact deletes its versions. |
| `ObjectID` | string (ULID), FK, nullable | The storage object holding the bytes. `ON DELETE SET NULL`: NULL means the bytes were lost. |
| `CreatedAt` | timestamp | — |
| `UpdatedAt` | timestamp | — |

- **No link table.** A version is itself the link between artifacts and storage
  objects. Many versions, of one artifact or of many, in any workspace, can point at the
  same object.
- **Never changed.** A version is never updated after it is created. The one exception
  is the database setting `ObjectID` to NULL when the missing-object delete (§2.3)
  removes its object. The version stays, as the record of the lost content.
- **One version per content, per artifact.** An update never adds a second version on
  content the artifact already has; it moves HEAD to the existing one (§6.3). Two
  updates with the same new content at once can both miss that lookup and both add a
  version. Two versions then hold the same content, which is harmless.
- **Removed by a prune or with its artifact.** A version goes when the artifact's
  version limit prunes it (§2.2), or by cascade when the artifact is deleted. There is
  no delete for a single version, and the HEAD version can't be deleted: the artifact's
  HEAD foreign key refuses it.

### 2.5 No tenancy / no ownership
The service represents **no tenancy model** — no owner/user/org column, no user
table, no user CRUD. Any such model would dictate multitenancy for consuming
systems (e.g. an org→group→user hierarchy would not fit a flat `owner`). Instead:

- Names are **globally unique** (workspaces) / **unique-per-workspace**
  (artifacts). Uniqueness is **unqualified**.
- **Cross-tenant name collision is explicitly NOT solved here.** A shared instance
  assumes a single tenant, or a caller that pre-namespaces names. This is a
  **documented deployment constraint**, not logic in the service.

### 2.6 No authn / authz
The service performs **no authentication or authorization** of its callers. Like
`multitool`, it runs behind a reverse proxy where ingress, TLS, and any access
control live — that is not this service's job.

- Operator (REST) and agent (MCP) requests are trusted at the point they reach the
  service; the proxy is responsible for gating them.
- Communication between `multitool` (and later `rest-pty`) and this service is
  **inter-service communication**, explicitly **not** covered by authn/authz here.
- This is orthogonal to §5's *sidecar* trust posture, which is about credential
  containment in transfer containers, not caller identity.
- **The MCP endpoint carries one optional guard of its own**
  (`api.apis.mcp.enableDNSRebindGuard`): the MCP SDK's DNS-rebinding protection,
  which refuses a request arriving over a **loopback connection** whose `Host` header
  is not itself loopback. It keys off the server's own *connection* address rather
  than its listen address, so a same-host reverse proxy dialing `127.0.0.1` trips it
  even when cairn listens on `0.0.0.0`. Such a deployment either reaches cairn over a
  non-loopback address or turns the guard off, having already placed ingress with the
  proxy. REST is unaffected, so the symptom is **MCP-only 403s** that look like proxy
  misconfiguration.

---

## 3. Addressing conventions

| Surface | References entries by | Why |
|---|---|---|
| **REST** (operator/frontend) | **ID** | The caller already resolved names→IDs in its own UI/context. |
| **MCP** (agent) | **Name** | Agents cannot reliably hold/echo ULIDs. |

Name→ID resolution is therefore **confined to the MCP layer**. Every MCP handler
resolves `(workspace-name[, artifact-name]) → IDs` once at the boundary; all
downstream logic (sidecars, core functions) is ID/key-addressed. REST never
resolves names.

---

## 4. Lifecycle & teardown

### 4.1 Workspace record
- **Created** (REST) → DB row only, `VolumeState = NONE`.
- **Live** → has artifacts and/or a live volume (`VolumeState = READY`).
- **Deleted** (REST) → the workspace **row is deleted** (guard: only when
  `VolumeState = NONE`, §4.3), and its artifact rows go with it via
  `ON DELETE CASCADE`, and their versions with them — one atomic DB transaction, no
  object-store interaction. The storage objects those versions used are left, rows
  and bytes (§2.4). Likewise, deleting an **artifact** is a plain row delete.

### 4.2 Named volume — created & destroyed by the **operator** via REST
Volume lifecycle is **not** in the agent's control. This is deliberate: other
systems (e.g. `rest-pty`) may also mount a workspace's volume, so the service
**cannot know all mounters** and therefore **cannot auto-reap**. Volumes are
created and deleted **explicitly by the operator**.

- Volume **created** on operator request — **synchronous & blocking**: the REST
  call returns only when Docker has created the volume (or failed). On success the
  DB flips `NONE → READY`; on failure the column stays `NONE`. Idempotent.
- Volume **deleted** only on operator request — **synchronous & blocking**: the
  service does **not** pre-check for mounts; it issues `VolumeRemove(force=false)`
  and lets the **Docker daemon** decide atomically (§4.3) — the daemon removes the
  volume or refuses with a "volume is in use" error. The call returns only when
  Docker has removed it (or failed/refused). On success the DB flips `READY →
  NONE`; on failure/refusal the column stays `READY`.

**Provisioning includes a permission pass.** A freshly created Docker volume's root is
`root:root 0755`, and nothing about the mounting container changes that — `--user` sets
the process identity, never the mount's ownership, and there is no `-v` option that
does. Left as created, *no* tool container could write to the volume, and neither could
`cairn`'s own sidecars. So volume creation is followed by a short-lived **root sidecar
that `chmod`s the mount root to `0777`, leaving it `root`-owned** — the shared trust
domain of §5.1, in the only mode that works across containers whose UIDs `cairn`
neither controls nor knows.

This step needs **no added capabilities**: the mount root is already `root`-owned, so a
root process may `chmod` it with every capability dropped. It is applied on the adopt
path too, not just on create — the pass is idempotent, and a volume left over from a
prior incarnation (§8.2.2) may predate this rule.

Because both ops write the column **only after** Docker succeeds, `VolumeState`
has no transient states (§2.1.1). Drift can still arise from *outside* the service
mutating Docker (a human `docker volume rm`, host pruning, an orphan from a prior
incarnation) — reconciled in §8.2.

### 4.3 The teardown dependency chain (hard guards)
```
containers mounting volume  →  volume  →  workspace record
   (must all stop)              (deletable)   (destroyable)
```
- **`delete volume` refuses while any container mounts it.** The authoritative
  gate is **`VolumeRemove(force=false)`** — the daemon checks in-use atomically and
  returns a "volume is in use" error (no TOCTOU). `ContainerList{volume=<name>}`
  supplies the **human-readable detail** ("held by containers A, B") for the
  operator; `RefCount` via `system/df` gives a **cheap bulk count** for the
  maintenance system's read-only scans (`-1` when unavailable; counts *referencing*,
  not just running, containers). The DB cannot answer this because mounts come from
  multiple clients the service didn't launch. Docker is the **sole source of truth
  for volume in-use state.**
- **`delete workspace` refuses unless `VolumeState = NONE`** (§2.1.1 guard — the
  volume must already be gone, or deleting the row would orphan the Docker volume:
  its name is ID-derived, so with no row §8.2.2 could never adopt it).
- These are **refusals, not waits** — REST returns an error; the operator retries.
- Operator tears down **bottom-up**: stop workloads → delete volume
  (`VolumeState → NONE`) → delete workspace (row removed).

### 4.4 Canonical mount path (`/mnt/cairn/ws`)
Artifact paths only round-trip if **every** container that mounts a workspace
volume mounts it at the **same** path — the tool container where the agent's tool
writes/reads a file, **and** cairn's own stat/hash and transfer sidecars. A file
the agent's tool wrote at `/mnt/cairn/ws/out.txt` must be visible to the upload
sidecar at that exact path, or no artifact operation works.

- **The mount path is a fixed constant: `/mnt/cairn/ws`.** It is **not** a data-model
  field and **not** per-workspace — it is one service-wide value used by clients and
  sidecars alike. Realized as `models.WorkspaceMountPath`, a single named constant
  rather than scattered literals, so it *can* become configurable later; fixed for the
  first cut. The sidecars themselves hold **no** copy of it: the service passes it in
  as `CAIRN_MOUNT_ROOT` (§5.3), so making it configurable would never require
  rebuilding the sidecar image.
- **One workspace per containerized tool call.** Because the mount path is a single
  fixed location, at most one workspace volume can be mounted into a given container.
  This is an accepted, explicit constraint — multi-workspace mounting would require a
  per-workspace (or per-mount) path and is deferred.
- **Client contract.** `multitool` (and later `rest-pty`) mount the workspace volume
  at `/mnt/cairn/ws`. Workspace-enabled MCP tools advertise it, e.g.: *"if you elect
  to execute the tool in a shared workspace, provide the workspace name; the workspace
  volume is mounted at `/mnt/cairn/ws`."*
- **Path contract.** Every agent-supplied artifact path is **absolute and under
  `/mnt/cairn/ws`**. cairn validates it (§7.5) and uses it **verbatim** in the
  sidecar — no prefix translation, because the sidecar mounts at the same path.

---

## 5. Transfer sidecars & security posture

Byte movement between volume and object store is done by short-lived,
**service-launched** sidecar containers (never a client, never the tool
container).

### 5.1 Trust tiers
| Container | Network | Credentials | Runs agent-influenced code |
|---|---|---|---|
| **Tool container** (in `multitool`) | none | none | yes |
| **Stat/hash sidecar** (volume-based upload/update only) | **none** | **none** | no — fixed command (`cairn-stat`); resolves + validates a volume source file, emits a `{resolved_path, valid, size, sha256_b64}` stat block as a framed result line (§5.3, §6.4, §7.5.3) |
| **Transfer sidecar** | reaches the **object store** (via its presigned URL); does **not** call back into the service | **none** (uses presigned URLs) | no — fixed command (`cairn-upload` / `cairn-download`) over server-provided URLs |
| **Service process** | yes | **yes** (sole credential holder) | no |

The **stat/hash sidecar** exists only on the MCP upload/update path: a presigned
PUT URL is bound to an exact `Content-Length` + SHA-256 (§6.4), and the bytes live
in the volume, reachable only from a sidecar — so their size and hash must be
computed in a sidecar *before* the PUT URL can be minted. It needs **no network at
all** (it neither reaches the object store nor calls back into the service — it
only writes its result line, which the service reads after `ContainerWait`, §7.3).
Like the transfer sidecar it runs a **fixed command over a server-supplied path**,
not agent-supplied code, which is what keeps it in the "no agent-influenced code"
tier.

> **Network mode is explicit, not defaulted.** The container runtime defaults an
> unspecified network to `none`, which is exactly right for the stat/hash sidecar
> but would leave a transfer sidecar unable to reach the object store at all. So
> the transfer sidecars are launched with a **routable** network mode
> (`artifact.sidecar.networkMode`, defaulting to `bridge`), and the stat sidecar
> is left at `none`.

**The volume is a single shared trust domain.** Every tool container that mounts a
workspace volume sits in the top tier above — the one running agent-influenced code —
and they share that volume without partition: any of them may read, modify, or delete
anything in it (§2.1). `cairn` neither controls nor knows the UIDs its consumers run
as, so the mount is uniformly world-writable and `root`-owned; that is the only mode
under which a shared scratch space works across containers whose identities differ and
are not knowable in advance. Deliberately **without the sticky bit** — mutual deletion
is a requirement of the scope-of-work model, and sticky would block it across UIDs.

What *is* enforced is the **mount boundary**. The workspace volume is inside the trust
domain; a sidecar's own container filesystem is not. A planted symlink, or a `..`
component in a caller-supplied path, must not be able to carry a write outside the
mount (§7.5.1) — that boundary matters precisely because the space inside it has none.

**Sidecar capability posture.** The runtime defaults every sidecar to a read-only root
filesystem, all Linux capabilities dropped, and no-new-privileges. Volume-touching
sidecars relax exactly two of those, no further:

| Setting | Value | Why |
|---|---|---|
| `RunAsUser` | **`root`** | The volume root is `root`-owned (§4.2); a `nobody` sidecar could not write to it. |
| `CapAdd` | **`DAC_OVERRIDE` only** | Read and write files and directories the tool containers own, in whatever mode they chose. |
| `ReadOnlyRootFS` | unchanged (**true**) | A sidecar writes only to the mounted volume. |
| `NoNewPrivileges` | unchanged (**true**) | — |
| every other capability | **dropped** | — |

`DAC_OVERRIDE` supplies precisely what `root` alone does not. With all capabilities
dropped, uid 0 may touch only what it *owns* — so it can neither write into an
agent-created `0755` directory nor read an agent-created `0600` file. **Both directions
need it**: the download writes into a directory the agent laid out, and the stat/upload
sidecars read a file the agent produced. `CHOWN` and `FOWNER` are deliberately **not**
granted — after provisioning, `cairn` never re-owns or re-modes anything in the volume
(§7.5.1).

**Containment of a stray write rests on the sidecar having nowhere to write**, not on
the read-only rootfs alone — `/dev` and `/dev/shm` are writable tmpfs even under it.
What makes a path that escapes the mount a non-event is that a sidecar carries **no
host mounts, no memory-backed writable dirs, and no persistent storage of any kind**,
and is destroyed on exit: such a write lands in ephemeral container-local space and
reaches nothing. Granting a sidecar a host mount would reopen this regardless of the
read-only rootfs.

### 5.2 Presigned URLs eliminate in-sandbox credentials
The service holds object-store credentials and mints **short-lived, key- and
operation-scoped presigned URLs**. The sidecar receives only a URL — a bearer
token, no durable secret. Enforcement of *which key/operation* lives in the
**minting step** (server-side), never agent-supplied.

Disciplines:
- URL passed to the sidecar via **env var, not argv** (keep it out of
  `/proc/<pid>/cmdline`). Generalized in practice: sidecars take **no argv at all**
  (§5.3).
- **Redact URLs from logs** (signature is in the query string). This extends to
  anything the service quotes back to a caller: when a sidecar dies without emitting
  a result line, its raw output is the only diagnostic evidence and *is* surfaced —
  but a crashing sidecar may have echoed its own URL into a traceback, so the
  service **redacts the URLs it launched the container with** before quoting. The
  redaction works from the env it supplied rather than by pattern-matching, so it
  removes exactly the secrets it handed out.
- **Short TTL**, matched to the transfer. In practice the sidecar's own run timeout
  plus a small margin for container startup — the URL only has to outlive the
  transfer it was minted for.
- **Single-PUT size cap** for the first cut (multipart deferred). "Too big" is an
  error, not something to engineer around.

> Note: sidecars do **NOT** call back into the service's REST API (see §7.3) — a
> transfer sidecar's only outbound traffic is to the object store (its presigned
> URL), and the stat/hash sidecar makes no network calls at all. Network-level
> *enforcement* of this (locking a sidecar down to object-store-only egress) is
> **not implemented in the first pass** — it is an OPS/deployment concern, not an
> in-service guarantee.

### 5.3 Sidecar interface: env in, one JSON line out

All three sidecars ship as **one image** (`cairn-sidecar`, a Python project under
`sidecar/`) exposing three console entrypoints — `cairn-stat`, `cairn-upload`,
`cairn-download`. One image rather than three keeps a single thing to build, scan,
and pin.

**Input: environment variables only.** No sidecar takes an argument or an option.
This started as §5.2's URL-via-env rule and is applied to the *whole* input surface:
with no argv there is nothing for an agent-influenced value to reach, and the
container's command is a bare entrypoint name.

| Variable | Used by | Meaning |
|---|---|---|
| `CAIRN_MOUNT_ROOT` | all | Volume mount path, supplied by the service (§4.4). Absolute. |
| `CAIRN_SOURCE_PATH` | stat, upload | Source file inside the mount. |
| `CAIRN_TARGET_PATH` | download | Destination file inside the mount. |
| `CAIRN_URL` | upload, download | Presigned URL. Never logged. |
| `CAIRN_OBJECT_SIZE` | upload | Exact byte size, sent as `Content-Length`. |
| `CAIRN_SHA256_B64` | upload | Base64 SHA-256, sent as `x-amz-checksum-sha256`. |
| `CAIRN_CONTENT_TYPE` | upload | Optional; sent only when the service signed one. |

Note the **mount path is an input**, not compiled into the image — so §4.4 becoming
configurable later never requires rebuilding the sidecar.

**Output: one framed JSON line.** The container runtime allocates a **TTY**, so
stdout and stderr are merged into a single stream before the service sees them
(`SystemCallResp.Output` is that combined text). There is no stdout to parse in
isolation, which rules out a "the JSON is on stdout" contract — one warning line
from a library and a whole-output parse fails.

So each command writes **exactly one line** of compact JSON, with a blank line
either side, and the service scans the combined output line by line and decodes the
line that parses. Interleaved noise is then harmless rather than fatal. Details that
are load-bearing:

- The **last** decodable JSON *object* wins, not the first — a dependency that
  happens to log JSON must not pre-empt the real record, and the result is always
  emitted last.
- A line that is valid JSON but not an object (`3`, `"done"`) is **skipped**, not
  accepted.
- **No parseable line is a failure regardless of exit code.** It means a broken
  image or a crash before emit; a zero exit code does not make the work have
  happened. The error quotes the sidecar's raw output (bounded, and redacted per
  §5.2) because that is the only evidence of what went wrong.
- Every run emits a line on **failure too**, carrying an `"error"` string, so the
  service reports *why* rather than surfacing a bare exit code. Where both exist, the
  sidecar's message is preferred — "destination directory does not exist" is
  actionable where "exit status 1" is not.
- **The verdict field differs by sidecar, deliberately.** A transfer sidecar reports
  `"ok"`; the stat sidecar reports `"valid"`, because "this file cannot be uploaded"
  is an *answer* the service acts on (it rejects before minting anything, §6.4), not
  a failed run. The service decodes each into its own shape, so the two never have to
  be reconciled into one envelope.

**Why Python and not `curl`.** A presigned PUT signs `Content-Length` **and**
`x-amz-checksum-sha256` (and `Content-Type` when the service fixed one) into the
URL, and the client must send every signed header with exactly the signed value.
`curl -T` sends no checksum header at all, so it cannot satisfy the signature — the
header set has to be explicit, which is what the upload sidecar does.

---

## 6. Upload path: staging + server-side MIME sniff

The upload source is **not trusted** to declare MIME, so the server sniffs it from
the bytes (§6.1). The sniffed `MIMEType` is **descriptive metadata** — a label for
listings, a download-filename hint, and programmatic consumers — **not a security
boundary.**

**Serving discipline (the XSS control).** Rather than rely on the stored
`Content-Type` to be safe, the **serving path never renders an artifact inline**:
every presigned **GET** URL is minted with `response-content-disposition=attachment`
(see §6.5), so a browser opening an artifact URL **downloads** it instead of
parsing/executing it. This neutralizes the stored-XSS vector (a `text/html`
artifact downloads rather than running a script) **independent of** what
`Content-Type` the object carries — which is why the MIME value can be demoted to
advisory metadata. **Inline preview is deliberately dropped** in exchange for this
guarantee.

### 6.1 Two REST calls (no DB write until bytes exist)
1. **Request staging upload URL** (workspace by ID) — caller supplies the object's
   exact **size** and base64 **SHA-256** (goutils `GeneratePresignedPutURL` binds
   both into the signed URL: `Content-Length` + `x-amz-checksum-sha256`, so the
   object store **verifies** the uploaded bytes and rejects a size/hash mismatch).
   Server presigns a PUT to a **server-generated, workspace-scoped staging key**
   and returns `{ url, staging_key }`. **No DB operation.** The **single-PUT size
   cap** (§5.2) can be enforced here, at mint time, from the supplied size — a
   fail-fast in addition to the authoritative re-check at register (step 2.2).
2. **Register artifact from staging** (workspace by ID) — caller sends
   `staging_key` (+ name, description). Server:
   1. **Verify the staging key belongs to this workspace** — the key must carry the
      `<staging-prefix>/<ws-id>` prefix for the target workspace. Because the
      staging key is server-generated and workspace-scoped by construction (§8.1), a
      simple prefix match proves the key was issued for *this* workspace and rejects
      a key aimed at another.
   2. **Enforce the single-PUT size cap** — `GetObjectStat` the staging object
      (goutils `S3Client.GetObjectStat` → `S3ObjectStat.Size`) and reject an
      over-cap object here, before any copy (§5.2). "Too big" is an error at this
      step; no `CopyObject` and no row is created. The same stat returns the
      object's **SHA-256** (`S3ObjectStat.CheckSum`). Every staging path sets one
      (the presigned PUT binds it; the text path's `PutObject` sends it), and an
      object without one is refused here, before any copy. Then the checksum is
      **looked up**: if a storage object already holds this content, steps 3–5 are
      skipped, and step 6 uses that object.
   3. **Ranged-GET** the staging object's leading bytes, **sniff MIME**
      (magic-number lib).
   4. Generate a new random final key `<prefix>/<random>`. A key is never reused.
   5. **`CopyObject`** staging → final with the sniffed `Content-Type`.
   6. In **one transaction**:
      1. **Record the storage object** (§2.3), if step 5 made a copy: key, size,
         sniffed MIME, checksum. If another upload of the same content recorded one
         since the lookup in step 2.2, the insert is skipped and that object is used
         instead; the new copy is left with no row, and the reaper reclaims it
         (§8.2.1 item 2).
      2. **Insert** the artifact DB row with a first version on that object, as
         HEAD (uniqueness enforced by the DB constraint on `(WorkspaceID, Name)`;
         a handler pre-check is only a fail-fast optimization).
   7. **Delete** the staging object (best-effort).

**Ordering rule:** copy → insert (constraint-guarded) → best-effort staging
delete. Never insert before copy (would yield a row pointing at nothing).

**Deferring the DB row to call 2 means no dangling `pending` rows** for abandoned
uploads — an abandoned upload leaves only a staging object, reaped by the
data-consistency job for aged staging objects (§8.2.1 item 1).

### 6.2 `CopyObject` mechanics
- `CopyObject` **into a new key** with the sniffed `Content-Type` — server-side,
  metadata-cheap (no byte re-transfer through the service).
- Same-key `CopyObject` **is** allowed by S3-compatible stores but **requires
  `MetadataDirective=REPLACE`** (self-copy with the `COPY` directive is rejected).
  The design uses **new keys** (see update, §6.3) to stay atomic and sidestep the
  self-copy versioning caveat.

### 6.3 Update = register minus the insert
Update reuses the staging flow (including the **same pre-copy checks** as §6.1
step 2 — staging-key ownership verify, then the single-PUT size cap and checksum
via `GetObjectStat`) but does **not** create a new artifact row:
- New staging upload → **verify staging-key prefix** → **enforce size cap,
  require checksum** (`GetObjectStat`) → **look up the artifact's versions by
  checksum**: when one already holds the content, HEAD moves to it in one
  transaction (the same `UPDATE` as a REST HEAD move, §7.1, raising `revision`), the
  staging object is deleted, and nothing else happens: no new version, no sniff, no
  copy → otherwise **look up the checksum** among all storage objects (content
  already stored skips the sniff and copy, as in §6.1 step 2.2) → sniff → **`CopyObject`
  to a NEW final key** → in one transaction, **record the storage object** (or use
  the one another upload just recorded, as in §6.1 step 2.6) and **add a version on
  it**, moving HEAD and bumping `revision` in the same update (§7.5.2) → delete
  staging.
- The HEAD move is a single row update → **atomic** (readers always see a
  complete object).
- The **old object stays**, used by the old version, until a version limit prunes
  that version or the artifact is deleted (§2.2, §2.4).

### 6.4 Volume-based upload/update: two sidecars in front of the same staging flow
This path serves **any upload whose bytes are volume-resident** — the MCP
`upload_artifact` / `update_artifact` tools **and** the REST "Save artifact" /
"Update artifact" endpoints (§7.1, §7.4). The staging-based REST path (§6.1)
assumes the caller already holds the bytes outside a volume and can compute their
size + SHA-256 locally before requesting the staging URL. A volume-based caller
**cannot** — the bytes live in the workspace **volume**, reachable only from a
sidecar, and the presigned staging PUT URL must be bound to the exact size + hash
*before* it can be minted (§6.1 step 1). So the volume-based path prepends a
**stat/hash sidecar** and otherwise reuses the existing staging + register/update
core path unchanged:

1. **Stat/hash sidecar** (`cairn-stat`) — mounts the volume, runs a fixed command
   over the agent-supplied source path `/mnt/cairn/ws/<path>`, and emits a JSON stat
   block as its result line (framing in §5.3; schema and source-file rules in
   §7.5.3):
   ```json
   { "resolved_path": "<absolute path, symlink-resolved | null>",
     "valid":         true,
     "size":          <uint64>,
     "sha256_b64":    "<base64 SHA-256>" }
   ```
   **The digest is base64, not the hex `sha256sum` prints.** Base64 is what the
   presigned PUT binds as `x-amz-checksum-sha256` (goutils
   `GeneratePresignedPutURL`), so it passes straight through to the mint in step 3
   with no transcoding; hex would be rejected by the object store on every upload.

   Symlinks are **accepted**, but the sidecar stats and hashes the **resolved
   target file**, not the link (`resolved_path` is the symlink-resolved absolute
   path; `null`/absent when the path does not exist). Size and hash come from a
   single streaming read, so the two can never disagree — a stat-then-read would
   leave a window for the file to change between them, and the pair is about to be
   signed into a URL as a matched set. No MIME sniff here — MIME is still sniffed
   **server-side** at register (§6.1 step 2.3), so it stays trustworthy rather than
   sidecar-asserted. No network, no credentials (§5.1). The service reads the result
   line after `ContainerWait` and **rejects the upload if `valid` is false** (missing
   path, directory, non-regular file) before minting anything.
2. **Size cap (fail fast)** — reject on the reported size before minting anything
   (§5.2).
3. **Mint the staging PUT URL** — bound to that exact size + SHA-256 (§6.1 step 1).
   **The volume-based path signs no `Content-Type`.** The staging-based path (§6.1)
   can, because its caller holds the bytes and may legitimately know what they are;
   here nothing has looked at the content — the stat sidecar deliberately does not
   sniff (step 1) — so there is no verified value to bind, and signing a guess would
   commit the upload to a header the service invented. MIME arrives later, from the
   server-side sniff at register (§6.1 step 2.3), which is the only MIME authority
   on this path.
4. **Upload sidecar** (`cairn-upload`) — streams `/mnt/cairn/ws/<path>` to the
   staging URL, sending exactly the signed headers: `Content-Length`,
   `x-amz-checksum-sha256`, and `Content-Type` only when one was signed (§5.3). The
   object store **verifies the checksum** and rejects a mismatch. `Content-Length` is
   sent as the value the service *signed*, not re-derived from a fresh stat of the
   file — re-deriving it would only mask the drift the checksum bind exists to catch.
5. **Register / update from staging** — the **existing** core path (§6.1 step 2 /
   §6.3): staging-key verify → size cap re-check → **server-side MIME sniff** →
   `CopyObject` staging→final → record the storage object and insert the artifact
   or add a version → delete staging. An update whose content one of the artifact's
   versions already holds only moves HEAD to that version (§6.3).

**TOCTOU fails closed (by design).** The staging PUT is bound to the hash the
stat/hash sidecar computed. If the file **changes on the shared volume** (§0)
between the stat sidecar and the upload sidecar, the uploaded bytes no longer
match the signed checksum and the **object store rejects the PUT**. This is the
intended behavior: a mid-flight content change is an **operational failure**
(content is not expected to change under an in-flight upload), surfaced to the
agent as a legible "file changed during upload" error (§7.5), never silent
corruption. Same-length changes are caught too, because the bind is on the hash,
not just `Content-Length`.

**Cost accepted:** the volume file is read **twice** — once by the stat/hash
sidecar (to hash) and once by the upload sidecar (to transfer). The upload sidecar
does not re-hash; it sends the checksum the service supplies, and the object store
does the one authoritative verification. The double read is the price of the
presigned-PUT integrity contract when the bytes are volume-resident; acceptable for
a size-capped artifact service.

### 6.5 Serving artifacts safely (`response-content-disposition=attachment`)
Every presigned **GET** URL cairn mints (REST fetch-with-`?presign`, MCP
`download_artifact` reads the object into the volume, and any UI download) sets the
S3 **`response-content-disposition=attachment`** response override at **mint
time**. Minting-time is essential: the override is a signed query parameter cairn
controls, so neither the uploader nor the sidecar can undermine it — unlike an
object-stored `Content-Disposition`, which the checksum-bound-but-not-disposition-
bound PUT (§6.1) cannot guarantee.

- **The override is a browser-XSS safeguard only.** It matters solely for
  **browser-facing** GETs (the REST `?presign` URL, a UI download) — a browser
  honors `Content-Disposition: attachment` and downloads instead of rendering. The
  MCP `download_artifact` sidecar writes the response body to the destination path
  it was given and **ignores** `Content-Disposition` entirely, so the override is
  **inert but harmless** on that path. cairn still mints every GET with `attachment`
  uniformly rather than branching on the consumer — there is no path where it hurts,
  and it removes the risk of accidentally minting a non-`attachment` browser URL.
- Requires a small **goutils** addition: `GeneratePresignedGetURL` currently passes
  `nil` request parameters; it must accept `response-content-disposition`
  (and optionally other `response-*` overrides) to thread through to the presigned
  URL.
- **`X-Content-Type-Options: nosniff`** is a *response header the object store
  emits*, **not** a signable query parameter, so cairn's S3 client **cannot**
  guarantee it from the presigned URL alone. It is left as an **operational /
  serving-edge configuration** (object-store config, or a proxy/CDN in front of the
  store) — a documented deployment note, not an in-service guarantee. `attachment`
  already makes content-sniffing moot for the execution path, so `nosniff` is
  defense-in-depth on top, not the primary control.

### 6.6 Inline text path (MCP, no sidecar)
The text tools (§7.6) and the image tool (§7.7) move bytes between the **tool call** and
the object store. The volume is not involved, so no sidecar is either: the content
arrives in, or leaves in, the MCP request itself, and the service — the sole credential
holder (§5.1) — reads and writes the object directly. No presigned URL is minted.

They reuse the existing core functions rather than adding a third write path:

| Tool | Flow |
|---|---|
| `create_text_artifact` | Name pre-check (§7.6.5) → text checks (§7.6.1), including an in-memory sniff that must report a text type → `PutObject` to a server-generated staging key → `RegisterNewArtifact` (§6.1 step 2). Starts at revision `1`. |
| `edit_text_artifact` | Load the row with its HEAD → `GET` the HEAD's object → text checks → apply the edits → `PutObject` to a staging key → `UpdateArtifactContent` with an **expected revision**, which makes the HEAD move a compare-and-swap (§7.5.2). |
| `read_text_artifact` | Load the row with its HEAD (the HEAD must have its object) → `GET` that object → text checks → return the requested lines. Nothing is written. |
| `read_image_artifact` | Load the row with its HEAD (the HEAD must have its object) → image checks on the stored MIME type and size (§7.7) → `GET` that object → return it whole. Nothing is written. |

The staging-key ownership check, size cap, checksum, checksum lookup, server-side MIME
sniff, new final key, storage object record, and HEAD move all stay inside the core
functions, so the
inline path inherits them unchanged and cannot drift from the REST and volume paths.

**Text size cap.** A separate `artifact.store.maxTextSize` (default 1 MiB; must not
exceed `maxObjectSize`) bounds every text tool. Writes check it before anything is
staged; reads check it against the HEAD object's `Size` before fetching it. It is far
smaller than the object cap because the content travels inside the MCP JSON, and the
service holds the whole file in memory to edit it.

**Image size cap.** A separate `artifact.store.maxImageSize` (default 3 MiB; must not
exceed `maxObjectSize`) bounds `read_image_artifact`. It is checked against the HEAD
object's `Size` before the fetch, and against what arrives after it. Text can be read
in parts; an image cannot, so the cap is all or nothing: an image over it cannot be read
through the tool at all, only downloaded. The image travels base64 encoded, at 4/3 of its
size, and each model platform caps an image's encoded size (10 MB on the Claude API, 5 MB
on Amazon Bedrock). Each deployment sets the cap from the platforms its agents run on; the
default, about 4 MiB encoded, fits both.

**Attempt limit.** `artifact.store.textMaxAttempts` (default 3) bounds how many times an
edit, a text read, or an image read starts over when the artifact changes underneath it
(§7.5.2). `1` means it never starts over.

**A volume copy does not change.** These tools change the artifact. A copy already
written into a volume by `download_artifact` is a separate file and stays as it was;
the agent downloads again to see the new content.

---

## 7. API surfaces

### 7.1 REST API (operator; ID-addressed)
| Endpoint | Notes |
|---|---|
| Create workspace | DB row only, no volume. |
| List workspaces | — |
| Fetch workspace | Record + `VolumeState` (volume ready?) + the **estimated number of containers currently mounting** the workspace volume (from Docker's `RefCount` via `system/df`, §4.3; `-1` when unavailable). |
| Rename workspace (`Name`) | Pure DB; **no volume guard**. The volume name is derived from the immutable `ID` (§2.1), so rename never affects the volume — safe even with a live, mounted volume. Object keys never carry the workspace name, so they are untouched. |
| Update workspace `Description` | Pure DB; no guards. |
| Delete workspace | Refuse unless `VolumeState = NONE` (§4.3); **deletes the workspace row**, cascading to its artifact rows and their versions (`ON DELETE CASCADE`) in one transaction. No object-store interaction — the storage objects the versions used stay, rows and bytes (§2.4), until maintenance removes those no version uses (§8.2.1 item 4). |
| Create volume | Provision named volume (idempotent). |
| Delete volume | **Refuse if mounted** (Docker-side check). |
| **Reap unassociated objects** | Operator-triggered: **immediately submit a `perform-maintenance` `tasking` Task** (§8.3). The same Task the Periodic Trigger submits each period — exposed here so an operator can force prompt reclamation instead of waiting for the next sweep. Not built yet (§9). |
| **Generate staging PUT URL** | Caller supplies exact size + base64 SHA-256 (bound into the URL, §6.1 step 1); size cap may fail fast here. Pure object-store; returns `{url, staging_key}`; no DB. |
| **Register artifact from staging** | §6.1 step 2. **Parent workspace must exist** (§7.5) — refuse otherwise. |
| List artifacts | Metadata only; each artifact comes with its HEAD version and the HEAD's storage object (`ArtifactWithHead`, §2.2). A **`state` filter is a listing option**, one `HeadObjectStateENUM` value: by default only `PRESENT` (HEAD has its object) is returned, but the caller may ask for `MISSING` (HEAD lost its content, for triage, §8.2.1 item 3) or `ANY`. The option — not a hardcoded filter — decides what is returned. |
| Fetch artifact (opt. `?presign` GET URL) | Serves any artifact by ID, with its HEAD version and the HEAD's storage object; a `?presign` GET URL is only minted when the HEAD has its object (one whose content was lost has no servable object), and is minted with `response-content-disposition=attachment` (§6.5). |
| Delete artifact | **Deletes the artifact row** and, by cascade, its versions, whether or not HEAD has its object; no object-store interaction — the storage objects the versions used stay, rows and bytes (§2.4), until maintenance removes those no version uses (§8.2.1 item 4). Idempotent (deleting an absent row is a no-op). |
| Set artifact version limit | `?max=<n>`, at least 1, sets `MaxVersions`; without `max`, the limit is removed and every version is kept. Pure DB. A limit lower than the version count prunes the oldest versions at once, in the same transaction; HEAD is never pruned (§2.2). `revision` does not change (§7.5.2). |
| List artifact versions | Metadata only; the artifact's versions, oldest first, each with the storage object holding its bytes (`ArtifactVersionWithObject`), so each reports its checksum. The response names the HEAD version (`head_version_id`). An unknown artifact is not found, not an empty list. The same **`state` listing option** as the artifact list, applied to each version's own object, but it defaults to `ANY`: a history is most useful complete, and a version whose bytes were lost shows with a null object. |
| Fetch artifact version (opt. `?presign` GET URL) | Addressed under its artifact, which is checked: a version of another artifact is not found. Returns the version with its storage object. The `?presign` and `?ttl` rules are the same as for an artifact fetch: a URL is only minted when the version has its object, and with `response-content-disposition=attachment` (§6.5). |
| Move artifact HEAD | `?version=<id>` names an existing version of this artifact that still has its object; another artifact's version is not found, and one whose bytes were lost is a conflict. Pure DB: one `UPDATE` that moves HEAD and raises `revision` (§2.2), even when the version is already HEAD. An optional `?revision=<n>` makes it a compare-and-swap (§7.5.2): an artifact past that revision is left alone, and the call is a conflict. Without it, last-writer-wins. |
| List storage objects | Metadata only, oldest first. Not workspace scoped: a storage object belongs to no workspace (§2.3). Filters: `checksum` (repeatable) answers whether cairn already holds some content. A checksum is base64, so it must be URL-encoded; a value that is not a base64 SHA-256 (for example a `+` sent as-is, which arrives as a space) is a bad request, not an empty list. `id` (repeatable). `unused` lists only objects no version points at, which maintenance removes next (§8.2.1 item 4). `offset` and `limit` page the listing. |
| Update artifact from staging | §6.3 (adds a version on the new content and moves HEAD to it; content one of the artifact's versions already holds only moves HEAD to that version, raising `revision`). **Parent workspace must exist** (§7.5) — refuse otherwise. |
| Rename artifact (`Name`) | Pure DB; the object key is random-suffixed so it is untouched (§2.2). Uniqueness enforced by `(WorkspaceID, Name)`. |
| Update artifact `Description` | Pure DB; no guards. |
| **Load artifact → volume** | Object → volume (download). Shared data path with MCP `download_artifact` (§7.4). |
| **Save artifact** (volume → object) | Creates a **new** artifact from a volume file. Fails if the name is already taken (uniqueness on `(WorkspaceID, Name)`). REST peer of MCP `upload_artifact` (§7.4). Parent workspace must exist (§7.5). |
| **Update artifact** (volume → object) | Replaces an **existing** artifact's bytes from a volume file (§6.3). Fails if the artifact does not exist. REST peer of MCP `update_artifact` (§7.4). Parent workspace must exist (§7.5). |

### 7.2 MCP API (agent; name-addressed)
Resolve names→IDs at the handler, then everything downstream is ID/key-addressed.
Every volume-touching tool (`upload_artifact`, `update_artifact`,
`download_artifact`) takes a file path that is **absolute and under the canonical
mount `/mnt/cairn/ws`** (§4.4); the volume is mounted there in both the tool
container and cairn's sidecars, so the path the agent names is the path the sidecar
uses.

| Tool | Behavior |
|---|---|
| `list_artifacts` | List artifacts in a workspace. Same `state` listing option as REST (§7.1), one value: defaults to `PRESENT`, `MISSING` or `ANY` requestable. Each entry carries its `state` (`PRESENT` or `MISSING`) and its `revision` (§2.2). |
| `download_artifact` | Object → volume. Presign **GET** (`attachment`, §6.5); `cairn-download` sidecar mounts the volume at `/mnt/cairn/ws` (§4.4) and writes to `/mnt/cairn/ws/<path>`. Read direction, single sidecar, no core-register step. **The destination directory must already exist** — the agent prepares it first (§7.5.1). |
| `upload_artifact` | Volume → object, **new** artifact. **Two sidecars** (stat/hash then upload) in front of the staging + register core path, §6.4 / §7.3. Parent workspace must exist (§7.5). Returns revision `1`. |
| `update_artifact` | Volume → object, replaces an **existing** artifact's bytes. Same two-sidecar flow as upload (§6.4) but calls the **update** core function. Parent workspace must exist (§7.5). Returns the new `revision`. |
| `delete_artifact` | **Deletes the artifact row** and its versions, whether or not HEAD has its object; the storage objects stay (§2.4), until maintenance removes those no version uses (§8.2.1 item 4). Idempotent. |
| `rename_artifact` | Updates an artifact's name (pure DB update). |
| `read_text_artifact` | Object → tool result, for a **plain text** artifact (§7.6.1). Returns a range of lines plus the `revision` they belong to. No sidecar (§6.6). See §7.6.3. |
| `create_text_artifact` | Tool call → object, a **new** artifact from content sent in the call. The name must be free. No sidecar (§6.6). See §7.6.5. |
| `edit_text_artifact` | Applies an ordered list of exact-text replacements to an existing text artifact, guarded by a compare-and-swap on `revision` (§7.5.2). No sidecar (§6.6). See §7.6.4. |
| `read_image_artifact` | Object → tool result, for a PNG, JPEG, GIF, or WebP artifact. Returns the whole image as an MCP `image` content part, after a caption naming its type, size, and `revision`. No sidecar (§6.6). See §7.7. |
| `list_workspaces` | Read-only. Lists workspaces the agent can use. |
| `get_workspace` | Read-only. Confirms a workspace exists and reports its `VolumeState` (whether the volume is ready to mount). Deliberately **not** the mount count the REST fetch returns (§7.1): an agent never tears a volume down — that is the operator's job — so the count is a number it could do nothing with. |

### 7.3 Synchronous MCP model — call the core function directly (no self-REST hop)
An MCP tool call is **synchronous and server-orchestrated**: the service launches
the sidecar(s), waits for each (`ContainerWait`), and knows exactly when the work
finished (upload = two sidecars in sequence, §6.4; download = one). The REST
staging→upload→**notify** callback exists only because REST clients are
asynchronous/external; that asymmetry does not apply to MCP. So the MCP tool does
**not** call back into its own REST endpoint — the sidecars only touch the volume
and the object store, never the service (§5.1).

`upload_artifact` flow:
1. Resolve workspace name → ID; **pre-check that the name is *free*** in
   `(workspace, name)` (upload creates a new artifact). This is a pre-sidecar
   fail-fast; the DB uniqueness constraint remains the real guard (§7.5).
2. **Stat/hash sidecar**: mount volume, emit the `{resolved_path, valid, size,
   sha256_b64}` stat block for `/mnt/cairn/ws/<path>` as a framed result line
   (§5.3), exit. Service waits (`ContainerWait`), reads the line, **rejects if
   `valid` is false** (§7.5.3), then applies the size cap (fail fast) (§6.4).
3. **Presign** staging PUT URL (in-process), bound to that size + SHA-256.
4. **Upload sidecar**: mount volume, PUT `/mnt/cairn/ws/<path>` to the staging URL
   with the signed headers (§6.4 step 4), exit. Service waits (`ContainerWait`). The
   object store verifies the checksum; a mismatch (changed file) fails the upload
   (§6.4 — TOCTOU fails closed).
5. On success → **call `RegisterNewArtifact(...)` directly** (in-process):
   verify staging-key prefix → size cap (`GetObjectStat`) → sniff → `CopyObject` →
   insert (constraint-guarded) → delete staging.
6. Return the tool result from the core function's outcome.

`update_artifact` runs the same two-sidecar flow but with the **inverse** name
pre-check and a different core function:
- **Step 1 pre-check is existence, not availability** — update replaces an
  existing artifact, so it pre-checks (pre-sidecar, fail-fast) that an artifact by
  that name **exists** in the workspace *and* the parent workspace exists
  (§7.5), rather than checking the name is free. Spending two sidecars only to have
  the core function reject an unknown/inactive target is wasteful; this fails
  before either sidecar runs.
- **Step 5 calls `UpdateArtifactContent(...)`** — same staging-key verify and
  size cap, then updates the row instead of inserting (§6.3).

Either path's stat/hash sidecar (step 2) is also a **backup validity gate**: its
`valid` bool (§7.5.3) catches a source path that became missing/invalid between the
pre-check and the sidecar run.

**Reuse pattern — one core function, two front-doors:**
```
RegisterNewArtifact(ctx, workspace, staging_key, name, description, …) → (artifact, error)
   ├── REST handler → thin HTTP shim (unmarshal → core → marshal)
   └── MCP upload   → calls core directly after the upload container exits
```
The register/update core is shared at the **function-call layer** — no
auth/network/async cost, and sidecars never need to reach the service (their only
outbound traffic is a transfer sidecar's object-store upload/download).

### 7.4 Shared core, path-specific front-ends (REST ⇄ MCP)
REST and MCP share the **register/update core** (§7.3) and the **presigned-URL +
sidecar transfer mechanics**, so the security-critical logic is written once and
cannot drift. They are **not** a single uniform "one transfer engine," though —
the front-ends differ by more than addressing:

- **Addressing / caller** — REST: IDs, operator; MCP: names→IDs, agent.
- **Three upload families, by where the bytes live** —
  - *Staging-based (REST only)*: "Generate staging PUT URL" + "Register/Update
    artifact from staging" (§6.1). The caller already holds the bytes **outside a
    volume** and computes size + SHA-256 locally, so **no stat/hash sidecar**.
  - *Volume-based (MCP `upload_artifact`/`update_artifact` **and** REST "Save
    artifact"/"Update artifact")*: the bytes are **volume-resident**, so size +
    SHA-256 must be derived by the **stat/hash sidecar** before the PUT URL is
    minted (§6.4). Both surfaces run the same two-sidecar flow; they differ only in
    addressing/caller. The stat/hash sidecar is a property of the **volume-based**
    path, not of MCP specifically.
  - *Inline text (MCP only)*: `create_text_artifact` / `edit_text_artifact`. The bytes
    arrive **in the tool call**, so there is no stat/hash sidecar and no presigned
    URL — the service stages the object itself and calls the same register/update
    core (§6.6).
- **Download symmetry holds** — MCP `download_artifact` and the REST "Load artifact
  → volume" endpoint are both a single presigned-**GET** sidecar (`attachment`,
  §6.5); no stat step is needed for reads (a GET binds no size/hash up front).

### 7.5 Handler-level validation & preconditions (all volume-touching ops)
- **Parent workspace must exist** — every artifact create/update
  (`RegisterNewArtifact`, `UpdateArtifactContent`, and the
  `upload_artifact` / `update_artifact` MCP tools that call them) refuses unless the
  parent workspace row is present. A workspace delete is an atomic row delete (§4.1),
  so there is no half-deleted window to race: either the row is there (writes
  allowed) or it's gone (writes fail with not-found, and the `(WorkspaceID, …)` FK
  would reject the insert anyway). Read paths (`download_artifact`, list/fetch) are
  not gated on this.
- **Single-PUT size cap** — enforced by both core functions via a `GetObjectStat`
  on the staging object: `RegisterNewArtifact` (§6.1 step 2.2) and
  `UpdateArtifactContent` (§6.3), and therefore by both the `upload_artifact`
  and `update_artifact` MCP tools, which route through them. An over-cap staging
  object is rejected before `CopyObject`; no row is created/updated (§5.2).
- **Volume path validation** — the agent-supplied path must be **absolute and under
  the canonical mount `/mnt/cairn/ws`** (§4.4), with no `..` traversal that escapes
  it. For uploads (where the stat/hash sidecar **resolves symlinks**, §7.5.3), the
  check is applied to the **resolved target**: a symlink whose target lands outside
  `/mnt/cairn/ws` is **rejected**, so it cannot exfiltrate the sidecar image's own
  files. Enforced in the handler.
- **Volume precondition** — the workspace's volume must **exist and be mountable**;
  otherwise a legible "workspace has no runtime volume" error (the agent cannot
  provision it — operator's REST job), not a raw Docker mount failure.
- **Name pre-check (direction depends on the verb)** — create/upload pre-checks
  the name is **free**; update pre-checks the named artifact **exists** (§7.3).
  Both are pre-sidecar fail-fasts; the DB uniqueness constraint (create) and the
  row lookup in the update core (update) are the real guards and handle the TOCTOU
  race.
- **Source-file validity (volume-based uploads)** — the stat/hash sidecar reports
  a `valid` bool over the agent-supplied source path (§7.5.3); the service rejects
  an invalid source (missing / directory / non-regular file) before minting a PUT
  URL. Symlinks are accepted and resolved to their target file **only if the
  resolved target stays under `/mnt/cairn/ws`** (§4.4).
- **Failure surfacing** — the service orchestrates each step and reads each
  outcome directly (sidecar exit code, then sniff/copy/insert results), composing
  a coherent tool result.

#### 7.5.1 Download write-path semantics (`download_artifact` → volume)
The `cairn-download` sidecar streams the artifact to `/mnt/cairn/ws/<path>` after
path validation (§7.5). It does **not** create intermediate directories — **the agent
must prepare the destination directory before calling `download_artifact`.**

This is a **scope choice, not a capability limit.** The sidecar runs as `root` with
`DAC_OVERRIDE` (§5.1), so it *could* build the chain. Doing so would mean walking a
path whose every component the agent can rewrite concurrently, and picking a mode and
owner for directories that are the agent's to lay out — buying a symlink and TOCTOU
surface, plus a rule for what `cairn` does to a directory it finds already there, in
exchange for a `mkdir` the agent can perform itself. Directory layout stays the agent's
job; `cairn` writes the file. Consequently `cairn` **never re-owns or re-modes** any
directory in the volume after provisioning (§4.2).

What the sidecar does need is to write into a directory the agent owns, in whatever
mode that agent's umask produced. That is `DAC_OVERRIDE`'s job — running as `root`
alone would not be enough, since uid 0 with all capabilities dropped may write only
where it already owns the directory.

Behavior for the target `/mnt/cairn/ws/<path>`:

| Target path | Behavior |
|---|---|
| **parent dir missing** | **Failure** — parents are never created. Legible "destination directory does not exist" error; the agent must create it first. |
| parent exists, nothing at path | Create the file. |
| regular file | **Overwrite.** |
| **symlink** | **Link is replaced by a regular file**, *not* followed — the open is `O_NOFOLLOW`, and the rejection is handled by `unlink()`ing the link and creating a fresh file, so a planted symlink **cannot** be used to write outside the volume. Safe to allow. |
| **directory** | **Failure** — a directory is not a file to write. |

**Containment is checked twice, and asymmetrically.** The service validates the
agent-supplied path before launching anything (absolute, and under the mount — a
component test, so a sibling like `/mnt/cairn/wsX` is rejected, and the mount root
itself is rejected as a directory). The sidecar then checks again against the real
filesystem, which is the authoritative check because only it can resolve a symlink.

The two directions resolve *different* things, which is load-bearing:

- **Read paths** (stat, upload) resolve the **full path**, symlinks included — the
  target is what actually gets hashed and sent, so that is what must stay inside the
  volume.
- **Write paths** (download) resolve only the **parent**, leaving the final component
  alone. A download *replaces* a symlink rather than writing through it, so resolving
  the link would judge containment against a target that is never written — and would
  wrongly reject the very case the replace-don't-follow rule already defuses.

On a mid-transfer failure the error is returned to the agent; the sidecar does
**no** cleanup (a partial file may remain in the volume — acceptable, the volume is
disposable scratch, §0).

#### 7.5.2 Single-artifact concurrency: revisions and compare-and-swap
Every content write moves the artifact's HEAD: to a new version, or to the version
that already holds the content (§2.2, §6.3). Either way it is the same row update, so
the HEAD move is the one point every writer passes through. That is where concurrency
is decided, and the two kinds of writer use it differently:

- **Whole-file replace is last-writer-wins.** `update_artifact` and the REST content
  updates replace the entire content, so the last row update deciding the winner is
  the intent. Each writer stages and `CopyObject`s to its **own new key**, then adds
  its version and moves HEAD; the loser's version stays in the history, behind the
  winner's, until the version limit prunes it (§2.2).
- **Edit is compare-and-swap.** An edit changes *part* of the content, so
  last-writer-wins would silently drop a concurrent writer's change — a lost update.
  `edit_text_artifact` (§7.6.4) therefore writes only if the row still holds the
  revision it read.

**Invariants.** The compare-and-swap rests on three, which every write path upholds:

1. **A version's bytes never change.** A version's object is set once (§2.4), and a
   key's bytes never change: every content write goes to a new key (§6.2, §6.3), and
   cairn is the sole credential holder (§5.1), so nothing else writes to the bucket.
2. **`Revision` and `CurrentVersionID` change together, in one statement.** Every row
   update that moves HEAD sets `revision = revision + 1` in the same `UPDATE` —
   whole-file replace and moves back to an older version included — and no other
   statement touches either column.
3. **`Revision` only goes up.** Nothing lowers or resets it, including a move back to
   an older version. Otherwise it could go 5 → 6 → 5, and a stale `WHERE revision = 5`
   would wrongly pass.

Together they mean revision *r* always names the same HEAD version *V*, and *V* always
holds the same bytes. "The row still says revision *r*" is therefore the same statement as
"the content I read is still the current content" — **checking the revision is
checking the content.**

**The edit timeline:**
```
1. Load the row               → revision r, HEAD version V, its object key K
   base_revision given and r ≠ base_revision → conflict error now (fail fast only)
2. GET K                      → revision r's bytes (a failed GET: see "reaper race" below)
3. Apply the edits in memory  → a miss or multi-match is an error, no retry (§7.6.4)
4. PutObject to staging → UpdateArtifactContent: size cap, sniff, CopyObject to new key K2,
   record K2's storage object
5. In one transaction: insert version V2 on K2's object, then
     UPDATE artifact
     SET current_version_id = V2, revision = revision + 1
     WHERE id = ? AND revision = r          ← the only compare that counts
6. 1 row  → done; the new revision is r + 1
   0 rows → another writer committed after step 1. The transaction rolls back, which
            removes V2, and K2's object is left unused, for the reaper (§8.2.1 item 2).
            no base_revision: back to step 1, textMaxAttempts in total (default 3)
            base_revision:    conflict error — the revision only goes up, so a
                              retry can never match
```

**The compare lives in the `UPDATE`, not in a check before it.**
- Any check made in code before the `UPDATE` leaves a gap: another writer can commit
  between the check and the write.
- In the `WHERE` clause, Postgres compares and writes in one step. At the default
  isolation level (`READ COMMITTED`), a second `UPDATE` on the same row waits for the
  first to commit, then re-evaluates its `WHERE` against the new row version, so
  exactly one writer wins.
- Re-reading the object store before the write adds nothing: by invariant 1, *K*'s
  bytes are the ones the edits were applied to. Only the row can say whether *K* is
  still current.
- Step 1's check only saves work; step 5's `WHERE` is the guard. No lock is held
  across the object-store calls. Step 5's transaction does read the row with a lock
  (`SELECT ... FOR UPDATE` on Postgres) before it writes. That lock lasts only for the
  short DB transaction. It lets a stale revision fail before the new version is
  inserted, and keeps the HEAD the audit event names as the one replaced exact.

**The reaper race in step 2.** The reaper ages an object by when it was *written*, not
by when it stopped being used (§8.2.1 item 4). So if other writers commit between steps 1 and
2 and the version limit prunes *V*, *K* can already be an old, unused object, and the
next sweep may delete it before the GET lands. A failed GET is therefore checked against the row: if the row has moved off
*K*, the failure counts as a conflict and the edit goes back to step 1; otherwise the
failure stands. `read_text_artifact` and `read_image_artifact` do the same, restarting
their read from the newer row, so the content each returns always belongs to the revision
it reports.

The design does **not** need the revision to stay put between steps 1 and 5. It
detects a change and refuses the write, so a change costs only a retry. That is the
trade-off of optimistic locking: cheap when conflicts are rare, which is the expected
case for a text artifact a few participants edit now and then.

**Where it lands in code.** `UpdateArtifactObject` takes the new version's storage
object and an optional expected revision. It inserts the version, then runs step 5's
`UPDATE`. With an expected revision, the update's `Where` gains `AND revision = ?`, and
`RowsAffected == 0` deletes the new version again and returns a typed conflict error.
The locked read before the update is a fail-fast, not the compare — the `WHERE` is.
`MoveArtifactHead`, which moves HEAD to an older version, runs the same `UPDATE` with
the same optional compare; over REST, the caller's optional `revision` is the expected
revision (§7.1). Whole-file replace passes no expected revision.

**Strict mode vs. the default.**
- With `base_revision`, an edit fails if anything changed since the agent's read — the
  same contract as a coding agent's "file modified since read".
- Without it, the edit's own anchors are the guard, like `git apply`: a retry
  re-applies the edits to the newer content and succeeds only if every `old_text`
  still matches exactly once. A concurrent change elsewhere in the file lets the edit
  through; a change to the text it targets fails it legibly. An agent whose edit
  depends on the rest of the file staying unchanged passes `base_revision`.

**Rename, description and version limit updates** touch neither `current_version_id`
nor `revision`, so they never conflict with an edit. A prune never removes HEAD, so it
never changes what an edit reads either.

**Not chosen.**
- **Object-store versioning** keeps history, but does not stop two writers who both
  read v1 from both writing — it offers no single point to compare at.
- **Locks.** A row lock held across the object-store calls means long transactions,
  and a lock held by an agent needs expiry for when the agent dies — more machinery
  for a rare case.

#### 7.5.3 Upload read-path semantics (source file)
The read-side counterpart to §7.5.1. Applies to **every volume-based upload/update**
— the MCP `upload_artifact`/`update_artifact` tools and the REST `Save artifact` /
`Update artifact` endpoints (§6.4). The **stat/hash sidecar** classifies the
agent-supplied source path `/mnt/cairn/ws/<path>` (after `..`-traversal validation, §7.5)
and emits a stat block; the service acts on it before minting any PUT URL.

| Source path `/mnt/cairn/ws/<path>` | Behavior |
|---|---|
| **does not exist** | **Reject** — `valid = false`, `resolved_path = null`. Legible "source file not found" error; nothing minted. |
| **directory** | **Reject** — `valid = false`. A directory is not a single uploadable object. |
| **regular file** | **Accept** — stat + SHA-256 the file. |
| **non-regular file** (FIFO, socket, device node) | **Reject** — `valid = false`. Its size and hash are meaningless, and there is nothing to bind a PUT URL to. |
| **symlink** | **Accept only if the resolved target stays under `/mnt/cairn/ws`** (§4.4). The link is **resolved**; the sidecar stats and hashes the **target file**, not the link, and `resolved_path` is the resolved absolute path. A symlink whose target escapes the mount is **rejected** (`valid = false`) — it cannot exfiltrate the sidecar image's files. A symlink to a missing/non-regular target reduces to the reject rows above. |

Emitted stat block (the framed result line, §5.3, read after `ContainerWait`):

| Field | Type | Meaning |
|---|---|---|
| `resolved_path` | string \| null | Absolute, symlink-resolved path of the source file. `null` when the path does not exist. |
| `valid` | bool | Whether the source is a valid single-file upload (a regular file, directly or via a symlink whose resolved target stays under `/mnt/cairn/ws`). The service **rejects** the upload when `false`. |
| `size` | uint64 | Byte size of the resolved file; binds the presigned PUT `Content-Length` (§6.4). |
| `sha256_b64` | string | **Base64** SHA-256 of the resolved file; binds the presigned PUT checksum as `x-amz-checksum-sha256` (§6.4). Not the hex `sha256sum` prints — see §6.4 step 1. |
| `error` | string | Present only when `valid` is false: why the source was rejected, for the agent-facing error. |

A rejection still carries **every** field — the service reads them unconditionally,
so `valid: false` fills `size` with `0` and `sha256_b64` with `""` rather than
omitting them.

`valid` is the sidecar's advisory gate (a fast reject for the common cases); it is
**not** the integrity boundary — the checksum-bound PUT (§6.4) is. The size/hash
feed the PUT URL, so a source that changes after this stat still fails closed at
upload time (§6.4 TOCTOU).

### 7.6 Text artifact tools
`read_text_artifact`, `create_text_artifact`, and `edit_text_artifact` read, create,
and edit **plain text** artifacts directly, with the content carried in the tool call
(§6.6). The edit model is the one coding agents already use on files: **exact-text
replacement, anchored on the text itself, never on line numbers.** Line numbers shift
as other participants edit, and models count them unreliably; a text anchor that no
longer matches fails loudly instead of landing in the wrong place.

Common to all three:
- **Parent workspace must exist** (§7.5).
- **Volume state does not matter.** These tools never touch the volume, so they work
  on a workspace whose `VolumeState` is `NONE`.
- **Lost content is refused** by read and edit — when the HEAD version has no
  storage object (`state` `MISSING`), there is nothing to read. Recovery stays with
  `update_artifact` (§2.2.1).

#### 7.6.1 What counts as plain text
One check, applied by all three tools to the stored content **and** to content the
agent supplies (`content`, every `new_text`):

- valid **UTF-8**;
- **no control characters** except tab, LF, and CR as part of CRLF;
- **consistent line endings** — all LF or all CRLF.

Failing it is a legible "not a plain text artifact" error; the artifact is still
reachable through `download_artifact`. A UTF-8 check alone is **not** enough: NUL and
ESC are valid UTF-8. The control-character rule exists because a model can neither
see nor reliably reproduce those bytes, so an edit anchored across one could never
match — refusing the artifact up front is clearer than a stream of "not found" errors.

**A MIME allowlist is the cheap first gate.** Read and edit check the entry's stored
`MIMEType` before fetching anything: `text/*`, any `+json` or `+xml` type, and a short
list of `application/*` text types (`json`, `x-ndjson`, `xml`, `javascript`,
`x-subrip`, `yaml`, …). Parameters such as `; charset=utf-8` are ignored. Create checks
the same allowlist against an in-memory sniff of the content, so the text tools never
create an artifact they would then refuse to read. The allowlist is **not** the
authority — the sniffer reports content holding ESC or form feed as `text/plain`, and a
few `+xml` types name ZIP containers — so the content check above still decides. MIME
stays advisory metadata everywhere else (§6).

#### 7.6.2 Line endings
The agent always works in LF.

- `read_text_artifact` returns LF text and reports `line_ending` (`LF` | `CRLF`).
- `edit_text_artifact` matches against an LF copy of the content, converts any CRLF in
  `old_text` / `new_text` to LF, and writes the result back in the artifact's own line
  ending.
- `create_text_artifact` stores the content as given (it must still pass §7.6.1).

So an agent never has to type a CR to edit a CRLF file, and an edit never changes a
file's line-ending style.

#### 7.6.3 `read_text_artifact`
| Param | Meaning |
|---|---|
| `workspace_name`, `artifact_name` | The artifact, by name (§3). |
| `offset` | Optional. 1-based first line to return; default `1`. |
| `limit` | Optional. Max number of lines to return; default all. |
| `line_numbers` | Optional, default `false`. See below. |

Returns `content`, `start_line`, `total_lines`, `revision`, and `line_ending`.
`content` is the **raw text** of the requested lines, with no prefixes, so what the
agent copies into `old_text` is exactly the artifact's text. `revision` is the value a
strict edit passes as `base_revision` (§7.5.2).

With `line_numbers: true`, each line comes back as *line number, one tab, the line's
text*. No padding is promised; the tab is the separator. The tool description tells
the agent to remove everything up to and including the first tab before copying text
into `old_text`. Raw text is the default because cairn cannot assume its agents were
trained to strip such a prefix, and a leftover prefix makes every edit fail with "not
found".

#### 7.6.4 `edit_text_artifact`
| Param | Meaning |
|---|---|
| `workspace_name`, `artifact_name` | The artifact, by name (§3). |
| `edits` | Ordered, non-empty list of `{old_text, new_text, replace_all}`. |
| `base_revision` | Optional. Strict mode: fail unless the artifact is still at this revision (§7.5.2). |

Rules:
- Edits apply **in order**, each to the result of the one before. A later edit's
  `old_text` must match the text as the earlier edits left it.
- **All or nothing.** If any edit fails, nothing is written.
- Matching is **exact substring** — no regex, no fuzzy matching, no whitespace
  trimming. A single wrong space is a miss.
- `old_text` must be non-empty and differ from `new_text`.
- `old_text` must match **exactly once**, unless `replace_all` is set, which replaces
  every occurrence. Zero matches is an error even with `replace_all`; multiple matches
  without it is an error too. The tool never guesses.
- Errors name the edit and the reason, e.g. *"edit 2: found 3 times; add more
  surrounding text or set replace_all"*.
- The result must pass §7.6.1 and fit under `maxTextSize` (§6.6).

Returns the new `revision`. Concurrency — the retry loop, the compare-and-swap, and
what `base_revision` changes — is §7.5.2.

#### 7.6.5 `create_text_artifact`
| Param | Meaning |
|---|---|
| `workspace_name` | The workspace to record the new artifact in. |
| `artifact_name` | Must not already be taken in this workspace. |
| `content` | The full text. Must pass §7.6.1 and fit under `maxTextSize` (§6.6). |
| `description` | Optional. |

Name availability is pre-checked as a fail-fast; the `(WorkspaceID, Name)` constraint
is the real guard (§7.5). Returns revision `1`.

### 7.7 Image artifact tool
`read_image_artifact` returns an image artifact's HEAD content as an MCP `image` content
part, so an agent can see it. Without it, an agent can only download an image into a
volume, where it has no way to look at it. Like the text tools (§7.6), it carries the
content in the tool call (§6.6), so:
- **Parent workspace must exist** (§7.5).
- **Volume state does not matter.** It works on a workspace whose `VolumeState` is `NONE`.
- **Lost content is refused** — when the HEAD version has no storage object (`state`
  `MISSING`), there is nothing to read. Recovery stays with `update_artifact` (§2.2.1).

| Param | Meaning |
|---|---|
| `workspace_name`, `artifact_name` | The artifact, by name (§3). |

There is no range: an image cannot be read in parts.

**Formats.** The four formats the model platforms accept as an image: PNG, JPEG, GIF, and
WebP. The stored `MIMEType` decides, checked before anything is fetched. Unlike text
(§7.6.1), nothing is checked once the bytes arrive: the stored type was sniffed from
these same bytes by the same magic-number check a model platform applies, and a storage
object never changes (§2.3). Two cases are worth naming:
- An animated PNG sniffs as `image/vnd.mozilla.apng`. It is still a valid PNG, so it is
  returned as `image/png`; a model sees its first frame.
- An SVG (`image/svg+xml`) is refused. It is XML text, which `read_text_artifact` reads.

Any other format is refused with a legible error; the artifact is still reachable
through `download_artifact`.

**Size.** The whole image must fit under `maxImageSize` (§6.6), or it is refused. The
width and height are not checked. A model platform scales a large image down itself,
and an image past a platform's pixel limit (8000 px a side on the Claude API) yet under
the byte cap is rare.

**Result.** Two content parts: a text caption naming the artifact, its MIME type, its
size, and the `revision` the bytes belong to, then the image. There is **no structured
result**. Some clients show an agent only the structured result when one exists, which
would hide the image, so the tool declares no output type.

**Concurrency.** The same as `read_text_artifact` (§7.5.2): if the HEAD moves to a new
object while the image is being fetched, the read starts over from the newer row, up to
`textMaxAttempts` (§6.6).

---

## 8. Maintenance

Maintenance is defined here as **what needs to be done**, not **how it is
scheduled**. cairn runs a **periodic maintenance loop** that reconciles the DB
against the two external systems it tracks. Each iteration is one fire-and-forget
Task on the separate **`tasking`** task-execution engine, run by a `cairn worker`
process (§8.3). Deletion is **decoupled** from artifact/workspace deletion entirely:
purge is a plain row delete (§4.1), and the object store is continuously reconciled
toward the DB. This document enumerates the maintainable aspects and their remedies;
the loop's cadence is config.

Two categories:
- **§8.2 Data-consistency management** — reconcile the DB against the **object
  store** (artifact objects) and **Docker** (workspace volumes). Discipline:
  **ordering + async reconciliation**, **not** distributed transactions.
- **§8.3 Running maintenance** — the `perform-maintenance` Task that runs one
  iteration, the worker that submits and runs it, and the cleanup of finished Tasks.

### 8.1 Single-bucket layout
Staging and final storage share **one bucket** (multiple buckets would complicate
configuration, not planned). The two populations are distinguished by **key
prefix**: staging keys under `<staging-prefix>/<ws-id>/…` (workspace-scoped by
construction, so §6.1 step 2.1 can verify a supplied `staging_key` belongs to the
target workspace with a plain prefix match), final keys under
`<config prefix>/…` with no workspace ID (a storage object can be shared by
artifacts in different workspaces, §2.3). The bucket is a single service-level
value; there is **no per-workspace bucket**. Reconciliation does **not** rely on a
bucket lifecycle-expiry rule as a backstop — cleanup is the service's
responsibility.

### 8.2 Data-consistency management

#### 8.2.1 Object-store reconciliation (DB ⇄ object store)
This is the **sole object-deleter** in the system — deletion is never tied to
artifact/workspace deletion (those are plain row deletes, §4.1); instead the store
is continuously reconciled toward the DB. Each job compares object-store contents
against **`storage_objects` rows** (§2.3): an object is claimed when a row names its
key, whether or not a version uses that row. All object deletions are gated by a
**configurable grace period** that is **load-bearing**: *every* in-flight upload is
transiently unassociated (the §6.1 copy→insert window; staging objects never map to a
row at all), and so is a copy whose content another upload recorded first (§6.1
step 2.6). The grace window is what separates "in-flight, leave it" from "orphan,
reclaim it," so it **must exceed the slowest upload's copy→insert gap**.

A `storage_objects` row stays after the versions that used it are pruned or deleted
with their artifact, so its object is still claimed by items 2–3. Item 4 removes such
a row, and then its object, once it has aged out.

The deletions (items 1, 2 and 4) happen in the **same sweep that finds them**,
inside the `perform-maintenance` Task (§8.3). Each is decided from that pass's own
reads, so an object is deleted only if it is **still** unclaimed when the delete is
decided (§8.3.1). Item 3 is a cairn-side DB update.

1. **Aged staging objects** — any object under the staging prefix (a staging key
   never maps to an artifact row by construction) aged past the grace window: an
   upload/update that aborted before its best-effort cleanup (§6.1 step 6).
   Deleted by the sweep.

2. **Aged final objects with no backing row** — a final-prefix object named by no
   `storage_objects` row, aged past grace. Causes: a *failed register/update*
   (`CopyObject` succeeded, the transaction recording it did not); a *duplicate
   copy* (§6.1 step 2.6 — another upload of the same content recorded it first, so
   this copy got no row); or an *edit that lost the compare-and-swap* (§7.5.2 — its new key was
   copied, but the transaction rolled back). One remedy — deleted by the sweep.

3. **Storage object row with a missing object** — a `storage_objects` row whose
   key resolves to no object. Detected for free by the same join. A **data-loss
   signal**, not routine garbage: the row is removed with
   `DeleteMissingStorageObject` (§2.3), which records its own audit event. The
   versions that used it stay, with a NULL `ObjectID`, as the evidence (§2.2.1); an
   artifact whose HEAD is one of them lists as `state` `MISSING` (§7.1), and an
   operator may then **update** or **delete** it. (Guard the removal with the same
   grace window, measured from the row's `CreatedAt`, so an object still landing
   is not taken for a lost one.) A row already gone when the removal runs, because
   another maintenance run deleted it first, is not reported: nothing was removed.

4. **Storage object rows no version uses** — a `storage_objects` row no artifact
   version points at, whose `CreatedAt` is older than its own grace window
   (`unreferencedObjAgeOutSec`). The age counts from when the row was written, not
   from when its last version went: a row never changes, so there is no later time to
   count from. Causes: its versions were pruned by a version limit (§2.2), or deleted
   with their artifact or workspace (§4.1). The row goes first, through the routine
   delete (§2.3), which is refused if a version started using the object since the
   sweep read it. Then the bytes go. Once the row is gone no version can point at the
   object, and a new upload of the same content copies to a new random key (§6.1 step
   2.4), so the bytes belong to no one. If deleting them fails, they are left with no
   row, and item 2 reclaims them. Runs before items 2–3 in each iteration, so the
   reconcile never reads a row this sweep removed.

#### 8.2.2 Volume-state reconciliation (DB ⇄ Docker)
`VolumeState` is a DB column but the volume is a Docker object; with synchronous
create/delete (§4.2) the service's **own** transitions can't drift, but something
**outside** the service can (a human `docker volume rm`, host pruning, an orphan
volume from a prior incarnation). This job compares each workspace's `VolumeState`
against `VolumeInspect(VolumeName)` existence (the stored, ID-derived name) and
corrects the column.
Both drift cases **self-heal silently** — a volume is disposable scratch (§0), not
irreplaceable data, so neither is flagged as an incident (unlike a missing artifact
object, §8.2.1 item 3):

| DB `VolumeState` | Volume exists? | Action |
|---|---|---|
| `NONE` | no | consistent — no-op |
| `READY` | yes | consistent — no-op |
| `READY` | **no** | **correct → `NONE`** (volume vanished; it was transient). |
| `NONE` | **yes** | **adopt → `READY`.** Deleting would be dangerous (may be mounted — the auto-reap we forbade, §4.2); leaving `NONE` permanently blocks `create volume` (the derived name would always collide). Adopting is correct. |

**Adoption is sound because the volume name is derived from the immutable workspace
`ID`** (`<app>-<workspace ID>`, §2.1) and persisted in `VolumeName`. The ID is
unique and never changes, so `VolumeName` unambiguously identifies *this*
workspace's volume — reconciliation just `VolumeInspect`s the stored `VolumeName`.
(This is strictly safer than a name-derived scheme, which would shift under a
rename.)

### 8.3 Running maintenance (via `tasking`)
Purge deletes rows, never objects (§4.1). One iteration of the maintenance loop is a
**single reusable `tasking` Task** — `perform-maintenance` — that runs every §8.2
reconciliation. It is the only place an object is ever deleted, and it is
deliberately **level-triggered**: each run re-derives what to do from current state,
so a lost, failed, or crashed run simply gets redone by the next one. That property
is what lets these Tasks be **fire-and-forget and untracked**: no tracking tables,
no retries, no per-object bookkeeping.

Only the **Task engine** is used — no Workflows, and no `notify` wiring. It runs in
`cairn worker` processes, never in the API server. A worker runs up to three parts,
as its work config turns them on:

| Part | What it runs |
|---|---|
| **Work Scheduler** | The `tasking` scheduler partitions this instance owns. It routes every Task type to the work queue configured for it. |
| **Periodic Trigger** | The timers. Each active timer submits one Task of its type every period. One more timer deletes finished Tasks (§8.3.2). |
| **Work Runner** | The `tasking` receiver, and the processors of the Task types this worker supports. |

One worker can run all three, or the parts can be split across workers. The queues,
and the partition count N, are in the common config, and must be the same in every
process. Every scheduler uses the same instance count M, and each instance index
runs exactly once. Each active timer runs on exactly one worker.

#### 8.3.1 The `perform-maintenance` Task
Self-contained, idempotent, parallel-safe. It takes no parameters. One run does the
§8.2 reconciliations in this order. Each runs whatever the one before it did, except
for a failure of cairn's own DB (§8.3.2):
1. **Workspace volume states** (§8.2.2) — first, because it needs neither the object
   store nor the storage object rows.
2. **Aged staging objects** (§8.2.1 item 1).
3. **Storage object rows no version uses** (§8.2.1 item 4) — before the reconcile,
   so the reconcile never reads a row this run removed, and it reclaims bytes this
   run failed to delete.
4. **The storage object reconcile** (§8.2.1 items 2 and 3).

The run takes its timestamp when it starts, not when it was submitted. Every grace
window is measured back from it, so a run that waited in a queue still judges
against current state.

The object sweeps (2 and 4) walk the store a page at a time:
1. **List** objects — key-paginated `ListObjects` (pass the previous page's last key
   as `startingKey`), across the staging or the final prefix (§8.1).
2. **Join + filter** — keep only keys that are **unassociated** (no `storage_objects`
   row names this key; staging keys are unassociated by construction) **and
   aged past the grace window** (§8.2.1). This join, done as the delete is decided,
   is the **re-validation**: a key is deleted only if it is *still* orphaned on this
   pass. The reconcile reads the rows before it lists the store, so a row it read
   always has its object already.
3. **Delete** — bulk `DeleteObjects(bucket, keys)` per page (goutils S3, wrapping
   minio `RemoveObjects`); **404 / not-found = success**. Per-key hard failures are
   left for the next run to re-derive and retry.

Two launch triggers, same Task:
- **Periodic Trigger** — the maintenance timer, every period (§8.3.2).
- **Operator, on demand** — the "Reap unassociated objects" REST endpoint (§7.1),
  for prompt reclamation without waiting for the next sweep.

Because deletion lags purge by up to a sweep interval, this is **eventually
consistent** reclamation. If a deployment ever needs bounded-latency deletion (e.g.
sensitive data), the fix is a *best-effort* immediate `perform-maintenance` launch
on purge — a latency optimization, not a correctness dependency, so none of the
coupled machinery returns.

#### 8.3.2 Maintenance loop (the reconciliation backstop)
The loop is the Periodic Trigger's **maintenance timer**: a `maintenance` entry in
the work config's `timers.active`. Every `periodIntSec` it submits one
`perform-maintenance` Task through the Work Client, with 1.5 periods as its
deadline. A Work Runner that supports `maintenance` runs it. A restart resumes
cleanly, because every decision is derived from durable DB/store state, never
in-memory progress.

**Finished Tasks.** Every Periodic Trigger also runs a **cleanup timer**. Every
`timers.taskCleanupIntSec` it lists cairn's finished Tasks of every type
(`COMPLETE`, `FAILED`, `TIMEOUT`, `CANCELLED`) last updated more than
`timers.taskAgeOutSec` ago, up to 100 per run, and `DeleteTask`s them, so the
fire-and-forget launches don't accumulate in `tasking`'s DB. (These Tasks are never
workflow-linked, so `DeleteTask` is never refused.)

**Failure policy.** A `SQLError` from cairn's own DB (`goutils.SQLError`) is **not**
swallowed: it is logged, and it **halts the iteration**. The remaining sweeps are
skipped, and the Task fails as non-recoverable, so it is not retried. An iteration
that keeps going against a broken or inconsistent database is far more dangerous
than one that stops. The next period's Task runs a fresh sweep. Transient
object-store or Docker failures are not fatal: they are logged, the iteration goes
on, and the next run retries them.

---

## 9. Deferred / out of scope (for now)

- **The API server submitting Tasks** — only `cairn worker` uses the Task engine
  today. The "Reap unassociated objects" endpoint (§7.1) needs the server to submit
  a `perform-maintenance` Task through its own Work Client, which also needs the
  Task engine's DB and Redis. The queue settings are already in the common config,
  where the server can read them.
- **Error taxonomy** — REST HTTP status codes and the MCP structured-error shape
  for the various refusals (mounted-volume, `VolumeState ≠ NONE`, name collision,
  no-volume precondition, …) are left to **implementation time**.
- **Cross-tenant name-collision** — deployment concern, not solved in-service
  (§2.5).
- **Multipart / massive uploads** — single-PUT size cap for the first cut (§5.2).
- **How the agent *requests* a transfer at a higher level** — the ergonomics of
  chaining tool → save → load across a pipeline.
- **`resources/read` exposure of artifacts** — per-tool opt-in, now cleaner with
  an object store + DB behind it; not yet revisited.
- **Expected-revision guard on whole-file replace** — `update_artifact` and the REST
  content updates stay last-writer-wins (§7.5.2). The `Revision` column would let them
  take an optional expected revision later; not needed yet.
- **Agent-set version limit** — only the operator sets `MaxVersions`, over REST
  (§7.1). An MCP tool could let an agent set it too, but that only makes sense if
  agents work with versions, and no MCP tool shows versions today (§7.2). There is no
  use case for it yet.
- **Editing files in the volume directly** — the text tools (§7.6) edit artifacts in
  the object store. Editing a file in the volume would still need a sidecar, since only
  a container can reach it.
- **Editing non-text content** — the edit model is exact-text replacement over plain
  text (§7.6.1); other content is replaced whole through `update_artifact`.

**Known prerequisites (not deferred — required before/with implementation):**
- ~~**goutils `GeneratePresignedGetURL` must accept response overrides**~~ —
  **done.** It now takes a `contentDisposition *string` and threads it into the
  presigned GET, which is how §6.5's serving discipline is enforced.
- **`X-Content-Type-Options: nosniff` is an OPS/serving-edge configuration** — it
  cannot be set from the presigned GET URL (§6.5); the deployment (object-store
  config or a fronting proxy/CDN) must add it. Documented, not enforced in-service.
- **Sidecar image availability** — the deployment must be able to pull the
  `cairn-sidecar` image named by `artifact.sidecar.image`, and the transfer sidecars
  must be able to reach the object store on `artifact.sidecar.networkMode` (§5.1).
  Both are deployment wiring, not in-service guarantees.
