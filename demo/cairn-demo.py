#!/usr/bin/env python3
"""Test-drive CLI for the cairn workspace and artifact management API.

Talks to the REST API exposed by `api/workspace.go`, `api/artifact.go` and
`api/storage_object.go`. Built with `click`, `requests` and `prompt-toolkit` so the endpoints
can be exercised by hand against the dev stack.

Workspaces and artifacts are addressed by name here even though the REST API keys them on
UUID and ULID respectively; each command resolves the name through a list endpoint's
exact-match filter first. Versions and storage objects have no name, so they are addressed by
the ID a listing shows.

Run under the `cairn` pyenv environment:

    PYENV_VERSION=cairn pyenv exec python demo/cairn-demo.py list workspace

Examples:

    ./cairn-demo.py list workspace --volume-state READY
    ./cairn-demo.py create workspace
    ./cairn-demo.py get workspace my-ws
    ./cairn-demo.py update workspace name my-ws
    ./cairn-demo.py update workspace description my-ws
    ./cairn-demo.py update workspace volume-meta my-ws
    ./cairn-demo.py setup workspace my-ws
    ./cairn-demo.py open workspace my-ws
    ./cairn-demo.py teardown workspace my-ws
    ./cairn-demo.py delete workspace my-ws

    ./cairn-demo.py list artifact my-ws --state ANY
    ./cairn-demo.py create artifact -w my-ws --name report ./report.pdf
    ./cairn-demo.py get artifact -w my-ws report --presign
    ./cairn-demo.py get artifact -w my-ws report --store-at ./report.pdf
    ./cairn-demo.py update artifact -w my-ws -a report ./report-v2.pdf
    ./cairn-demo.py delete artifact -w my-ws report

    ./cairn-demo.py artifact -w my-ws -a report list
    ./cairn-demo.py artifact -w my-ws -a report get VERSION_ID --store-at ./report-v1.pdf
    ./cairn-demo.py artifact -w my-ws -a report head VERSION_ID --revision 2
    ./cairn-demo.py artifact -w my-ws -a report max-versions --max 5
    ./cairn-demo.py artifact -w my-ws -a report rename
    ./cairn-demo.py artifact -w my-ws -a report description

    ./cairn-demo.py list object --file ./report.pdf
    ./cairn-demo.py list object --unused

    ./cairn-demo.py volume download -w my-ws -a report /mnt/cairn/ws/out/report.bin
    ./cairn-demo.py volume upload -w my-ws --name report /mnt/cairn/ws/report.bin
    ./cairn-demo.py volume update -w my-ws -a report /mnt/cairn/ws/report-v2.bin
"""

import base64
import hashlib
import json
import re
import subprocess
import sys
from pathlib import Path, PurePosixPath

import click
import requests
from prompt_toolkit import prompt
from prompt_toolkit.validation import ValidationError, Validator

# Default API location, matching the server defaults in models/config.go
# (api.service.appPort 44123, api.apis.endPoint.pathPrefix "/"). The "/" prefix collapses to
# nothing in gorilla/mux, so the real paths start at /v1.
DEFAULT_BASE_URL = "http://localhost:44123"

# Mirrors the server's valid_name rule (models/validate.go), applied to workspace and artifact
# names alike. Note it excludes the dot, so a file's basename is not usable as an artifact name -
# which is why `create artifact` demands an explicit --name rather than deriving one.
VALID_NAME_RE = re.compile(r"^[a-zA-Z0-9-_]+$")

# The complete WorkspaceVolumeStateENUM (models/workspace.go). NONE means no persistent volume
# has been provisioned; READY means one exists and can be mounted.
VOLUME_STATES = ("NONE", "READY")

# The complete HeadObjectStateENUM (models/artifact.go), the `state` filter of the artifact and
# version listings. PRESENT means the bytes are there and servable. MISSING means they were lost:
# the storage object is gone and the version has a null object. ANY means either. The filter
# takes one value only. On an artifact it looks at the HEAD version; on a version, at that
# version.
OBJECT_STATES = ("PRESENT", "MISSING", "ANY")

# Matches the sidecar's hashing stride (sidecar/cairn_sidecar/stat.py).
HASH_CHUNK_BYTES = 1024 * 1024

# The canonical path every container mounts a workspace volume at (models/workspace.go).
# `open workspace` mounts there too so a path seen in the shell is the same path the
# volume-based artifact endpoints take.
WORKSPACE_MOUNT_PATH = "/mnt/cairn/ws"

# Throwaway image for `open workspace`: small, and carries a /bin/sh.
WORKSPACE_SHELL_IMAGE = "alpine:latest"

DEFAULT_TIMEOUT_SECS = 30
# Volume provisioning and teardown are synchronous - the handler returns only once Docker is
# done - so those two calls need far more headroom than a metadata update.
VOLUME_TIMEOUT_SECS = 300
# The volume transfer endpoints run sidecars synchronously, and the handler returns only once
# they are done. The two upload directions run a pair in series - stat/hash, then transfer - each
# bounded by the deployment's own sidecar timeout (120s in demo/server_config.yml), so the client
# budget has to clear their sum with room left for an image pull on a cold host.
VOLUME_TRANSFER_TIMEOUT_SECS = 600
# Object store transfer timeouts, matching the sidecar's (sidecar/cairn_sidecar/transfer.py):
# a hung object store should fail the command rather than hang forever.
OBJECT_STORE_CONNECT_TIMEOUT_SECS = 30
OBJECT_STORE_READ_TIMEOUT_SECS = 900
# Matches the sidecar's download stride (sidecar/cairn_sidecar/transfer.py).
DOWNLOAD_CHUNK_BYTES = 1024 * 1024


# ======================================================================================
# Endpoint URLs


def workspaces_url(base_url):
    """Workspace collection endpoint: /v1/workspaces"""
    return f"{base_url.rstrip('/')}/v1/workspaces"


def workspace_url(base_url, workspace_id):
    """Single workspace endpoint: /v1/workspaces/{workspaceID}"""
    return f"{workspaces_url(base_url)}/{workspace_id}"


def workspace_name_url(base_url, workspace_id):
    """Workspace rename endpoint: /v1/workspaces/{workspaceID}/name"""
    return f"{workspace_url(base_url, workspace_id)}/name"


def workspace_description_url(base_url, workspace_id):
    """Workspace description endpoint: /v1/workspaces/{workspaceID}/description"""
    return f"{workspace_url(base_url, workspace_id)}/description"


def workspace_volume_meta_url(base_url, workspace_id):
    """Workspace volume metadata endpoint: /v1/workspaces/{workspaceID}/volume-metadata"""
    return f"{workspace_url(base_url, workspace_id)}/volume-metadata"


def workspace_volume_url(base_url, workspace_id):
    """Workspace persistent volume endpoint: /v1/workspaces/{workspaceID}/volume"""
    return f"{workspace_url(base_url, workspace_id)}/volume"


def workspace_staging_url(base_url, workspace_id):
    """Staging upload URL endpoint: /v1/workspaces/{workspaceID}/new-staging"""
    return f"{workspace_url(base_url, workspace_id)}/new-staging"


def workspace_artifacts_url(base_url, workspace_id):
    """Workspace scoped artifact endpoint: /v1/workspaces/{workspaceID}/artifacts"""
    return f"{workspace_url(base_url, workspace_id)}/artifacts"


def workspace_artifact_from_volume_url(base_url, workspace_id):
    """Save-from-volume endpoint: /v1/workspaces/{workspaceID}/artifact-from-volume"""
    return f"{workspace_url(base_url, workspace_id)}/artifact-from-volume"


def artifact_url(base_url, artifact_id):
    """Single artifact endpoint: /v1/artifacts/{artifactID}"""
    return f"{base_url.rstrip('/')}/v1/artifacts/{artifact_id}"


def artifact_content_url(base_url, artifact_id):
    """Artifact content replacement endpoint: /v1/artifacts/{artifactID}/content"""
    return f"{artifact_url(base_url, artifact_id)}/content"


def artifact_load_in_volume_url(base_url, artifact_id):
    """Load-into-volume endpoint: /v1/artifacts/{artifactID}/load-in-volume"""
    return f"{artifact_url(base_url, artifact_id)}/load-in-volume"


def artifact_update_from_volume_url(base_url, artifact_id):
    """Update-from-volume endpoint: /v1/artifacts/{artifactID}/update-from-volume"""
    return f"{artifact_url(base_url, artifact_id)}/update-from-volume"


def artifact_name_url(base_url, artifact_id):
    """Artifact rename endpoint: /v1/artifacts/{artifactID}/name"""
    return f"{artifact_url(base_url, artifact_id)}/name"


def artifact_description_url(base_url, artifact_id):
    """Artifact description endpoint: /v1/artifacts/{artifactID}/description"""
    return f"{artifact_url(base_url, artifact_id)}/description"


def artifact_max_versions_url(base_url, artifact_id):
    """Artifact version limit endpoint: /v1/artifacts/{artifactID}/max-versions"""
    return f"{artifact_url(base_url, artifact_id)}/max-versions"


def artifact_versions_url(base_url, artifact_id):
    """Artifact version listing endpoint: /v1/artifacts/{artifactID}/versions"""
    return f"{artifact_url(base_url, artifact_id)}/versions"


def artifact_version_url(base_url, artifact_id, version_id):
    """Single version endpoint: /v1/artifacts/{artifactID}/versions/{versionID}"""
    return f"{artifact_versions_url(base_url, artifact_id)}/{version_id}"


def artifact_current_version_url(base_url, artifact_id):
    """HEAD move endpoint: /v1/artifacts/{artifactID}/current-version"""
    return f"{artifact_url(base_url, artifact_id)}/current-version"


def objects_url(base_url):
    """Storage object listing endpoint: /v1/objects"""
    return f"{base_url.rstrip('/')}/v1/objects"


# ======================================================================================
# Request and response handling


def call(method, url, **kwargs):
    """Issue a request, reporting a transport failure rather than tracebacking on it.

    A demo driver is routinely pointed at a server that is not up yet, so a refused
    connection deserves one line of explanation and not a stack trace.
    """
    kwargs.setdefault("timeout", DEFAULT_TIMEOUT_SECS)
    try:
        return requests.request(method, url, **kwargs)
    except requests.exceptions.RequestException as exc:
        click.echo(f"Request to {url} failed: {exc}", err=True)
        sys.exit(1)


def decode(resp):
    """Parse a JSON response body, exiting on anything that is not JSON.

    Not every reply comes from a handler: a mistyped path - a trailing slash is enough -
    is answered by mux itself with plain text, which would otherwise blow up on .json().
    """
    try:
        return resp.json()
    except ValueError:
        click.echo(f"HTTP {resp.status_code}: {resp.text}", err=True)
        sys.exit(1)


def fail(resp, body):
    """Report the API's error envelope on stderr and exit non-zero.

    The server wraps every reply in goutils.RestAPIBaseResponse, whose error detail is
    {code, message, detail} - note `message`, not `msg`, which is what the struct's JSON
    tag actually spells.
    """
    err = body.get("error") or {}
    click.echo(
        f"Request failed (HTTP {resp.status_code}): "
        f"{err.get('message', '')} - {err.get('detail', '')}",
        err=True,
    )
    sys.exit(1)


def show(resp):
    """Pretty-print a JSON response and exit non-zero on API/HTTP error."""
    body = decode(resp)
    click.echo(json.dumps(body, indent=2))
    if not resp.ok or not body.get("success", False):
        fail(resp, body)


def resolve_workspace_id(base_url, name):
    """Resolve a workspace name to the UUID the REST API addresses it by.

    Every per-workspace endpoint is keyed on {workspaceID}, which is the UUID, but typing
    those by hand is miserable. The list endpoint's `name` filter is an exact `name in (...)`
    match over a unique column (db/workspace.go), so it answers with either no rows or
    exactly one - there is never an ambiguous set to disambiguate.
    """
    resp = call("get", workspaces_url(base_url), params={"name": name})
    body = decode(resp)
    if not resp.ok or not body.get("success", False):
        fail(resp, body)

    # `workspaces` is tagged `omitempty`, so an empty result set omits the key altogether.
    entries = body.get("workspaces") or []
    if not entries:
        click.echo(f"No workspace named '{name}'", err=True)
        sys.exit(1)

    return entries[0]["id"]


def resolve_artifact_id(base_url, workspace_id, workspace_name, name):
    """Resolve an artifact name to the ULID the REST API addresses it by.

    Artifact names are unique within a workspace, so the list endpoint's `name` filter picks
    out at most one entry - but the workspace has to be known first, which is why every
    artifact command takes one.

    The state is set to ANY because the endpoint otherwise lists PRESENT artifacts only
    (api/artifact.go). An artifact whose HEAD lost its content has to stay reachable: new
    content, or a move back to an older version, is how one is repaired.
    """
    params = {"name": name, "state": "ANY"}
    resp = call("get", workspace_artifacts_url(base_url, workspace_id), params=params)
    body = decode(resp)
    if not resp.ok or not body.get("success", False):
        fail(resp, body)

    # `artifacts` is tagged `omitempty`, same as `workspaces`.
    entries = body.get("artifacts") or []
    if not entries:
        click.echo(
            f"No artifact named '{name}' in workspace '{workspace_name}'", err=True
        )
        sys.exit(1)

    return entries[0]["id"]


# ======================================================================================
# Staging upload
#
# Uploading is three steps, not one: mint a presigned PUT, send the bytes straight to the
# object store, then register the staged object with the service (DESIGN §6.1). The service
# never sees the bytes.


def hash_file(path):
    """Stream a file through SHA-256, returning its byte count and base64 digest.

    Base64 is what the presigned PUT binds as `x-amz-checksum-sha256`, not the hex that
    `sha256sum` prints - emitting hex would produce a URL the object store rejects on every
    upload. Mirrors the sidecar's _hash_file (sidecar/cairn_sidecar/stat.py).

    The size is counted from the same read that feeds the digest rather than stat'd
    separately, since the pair is about to be signed into a URL as a matched set.
    """
    digest = hashlib.sha256()
    size = 0
    with open(path, "rb") as handle:
        while chunk := handle.read(HASH_CHUNK_BYTES):
            digest.update(chunk)
            size += len(chunk)
    return size, base64.b64encode(digest.digest()).decode("ascii")


def put_staging_object(put_url, path, size, sha256_b64):
    """Upload a file to a presigned PUT URL.

    The URL signs `Content-Length` and `x-amz-checksum-sha256`, and those are the only
    headers sent: an unsigned header breaks the signature just as surely as omitting a
    signed one. No `Content-Type` is sent because none was requested at mint time. The
    length is the value that was signed, never a fresh stat - re-deriving it would mask the
    very drift the checksum exists to catch.

    Nothing here may print the URL or an exception carrying it (DESIGN §5.2): the signature
    lives in its query string. That is also why this does not go through `call`, whose
    failure line quotes both.
    """
    headers = {"Content-Length": str(size), "x-amz-checksum-sha256": sha256_b64}
    try:
        # Handing over the open file streams it, and lets requests set the same
        # Content-Length the URL was signed with.
        #
        # An empty artifact is legitimate, but it cannot be sent as a file object: requests
        # only sets Content-Length when the body's length is truthy, and falls back to
        # `Transfer-Encoding: chunked` otherwise (models.py prepare_body). At zero bytes that
        # branch fires, and the request goes out carrying both the chunked header and the
        # Content-Length signed into the URL - which the object store waits on forever.
        # Literal bytes take the non-streaming path and leave the signed header alone.
        with open(path, "rb") as handle:
            resp = requests.put(
                put_url,
                data=b"" if size == 0 else handle,
                headers=headers,
                timeout=(
                    OBJECT_STORE_CONNECT_TIMEOUT_SECS,
                    OBJECT_STORE_READ_TIMEOUT_SECS,
                ),
            )
    # RequestException first: requests.ConnectionError subclasses OSError, and its message
    # embeds the presigned URL. Only the exception type is safe to report.
    except requests.exceptions.RequestException as exc:
        click.echo(f"Upload to the object store failed: {type(exc).__name__}", err=True)
        sys.exit(1)
    except OSError as exc:
        click.echo(f"Could not read {path}: {exc}", err=True)
        sys.exit(1)

    if resp.status_code < 400:
        return

    # A 4xx here is the object store rejecting the bytes against what was signed, which in
    # practice means the file changed between hashing and uploading.
    if resp.status_code < 500:
        click.echo(
            f"Object store rejected the upload (HTTP {resp.status_code}): the file's size "
            "or checksum no longer matches what was signed; did it change?",
            err=True,
        )
    else:
        click.echo(f"Object store failure (HTTP {resp.status_code})", err=True)
    sys.exit(1)


def stage_file(base_url, workspace_id, path):
    """Hash a file, mint a staging PUT URL for it, and upload it.

    Returns the staging object key, which the caller registers - either as a new artifact or
    as replacement content for an existing one. Progress goes to stderr so stdout stays pure
    JSON, and the mint response is deliberately never shown: it contains the PUT URL.

    No `content_type` is requested. The authoritative MIME type is sniffed server side at
    registration, so supplying one here would buy nothing while adding a header that then
    has to be echoed back exactly.
    """
    click.echo(f"Hashing {path} ...", err=True)
    size, sha256_b64 = hash_file(path)

    resp = call(
        "post",
        workspace_staging_url(base_url, workspace_id),
        json={"size": size, "sha256_b64": sha256_b64},
    )
    body = decode(resp)
    if not resp.ok or not body.get("success", False):
        fail(resp, body)

    staging = body["staging"]
    staging_object_key = staging["staging_object_key"]

    click.echo(f"Uploading {size} bytes ...", err=True)
    put_staging_object(staging["put_url"], path, size, sha256_b64)
    click.echo(f"Staged at {staging_object_key}", err=True)

    return staging_object_key


# ======================================================================================
# Artifact download
#
# The mirror of the staging upload: `get artifact` mints a presigned GET alongside the
# metadata, and the bytes come straight from the object store.


def download_object(get_url, path, size):
    """Download an object from a presigned GET URL into a local file.

    The file is only opened once the object store has answered, so a refused request leaves
    whatever was at the path alone. After that point any failure removes the file, and so
    does a byte count that differs from the artifact's recorded size: a short file must not
    be left behind looking complete.

    Nothing here may print the URL or an exception carrying it (DESIGN §5.2): the signature
    lives in its query string. That is also why this does not go through `call`, whose
    failure line quotes both.
    """
    click.echo(f"Downloading {size} bytes ...", err=True)
    try:
        resp = requests.get(
            get_url,
            stream=True,
            timeout=(OBJECT_STORE_CONNECT_TIMEOUT_SECS, OBJECT_STORE_READ_TIMEOUT_SECS),
        )
    except requests.exceptions.RequestException as exc:
        click.echo(
            f"Download from the object store failed: {type(exc).__name__}", err=True
        )
        sys.exit(1)

    with resp:
        if not resp.ok:
            click.echo(f"Object store failure (HTTP {resp.status_code})", err=True)
            sys.exit(1)

        try:
            handle = open(path, "wb")  # pylint: disable=consider-using-with
        except OSError as exc:
            click.echo(f"Could not write {path}: {exc}", err=True)
            sys.exit(1)

        failure = None
        written = 0
        try:
            with handle:
                for chunk in resp.iter_content(chunk_size=DOWNLOAD_CHUNK_BYTES):
                    handle.write(chunk)
                    written += len(chunk)
        # RequestException first, as in put_staging_object: requests.ConnectionError
        # subclasses OSError, and its message embeds the presigned URL.
        except requests.exceptions.RequestException as exc:
            failure = (
                f"Download stream failed after {written} bytes: {type(exc).__name__}"
            )
        except OSError as exc:
            failure = f"Could not write {path}: {exc}"

    if failure is None and written != size:
        failure = f"Downloaded {written} bytes, but the server records {size}"
    if failure is not None:
        Path(path).unlink(missing_ok=True)
        click.echo(failure, err=True)
        sys.exit(1)


def fetch_and_store(url, presign, store_at, ttl, size_of):
    """Fetch one artifact or version, print it, and optionally download its content.

    Both fetches take the same `presign` and `ttl` parameters and answer with the same
    optional `get_url`. Only where the byte count sits in the reply differs, and `size_of`
    picks it out of the body.

    A download needs a GET URL, so one is minted for `store_at` too. The URL is only printed
    when `presign` is set.
    """
    params = {}
    if presign or store_at:
        params["presign"] = "true"
    if ttl is not None:
        params["ttl"] = ttl

    resp = call("get", url, params=params)
    body = decode(resp)
    get_url = body.get("get_url")
    if not presign:
        # The URL carries its signature, so it is only printed for a caller who asked.
        body.pop("get_url", None)
    click.echo(json.dumps(body, indent=2))
    if not resp.ok or not body.get("success", False):
        fail(resp, body)

    if store_at:
        size = size_of(body)
        download_object(get_url, store_at, size)
        click.echo(f"Saved {size} bytes to {store_at}", err=True)


# ======================================================================================
# Interactive prompt helpers (prompt_toolkit)


class _RegexValidator(Validator):
    """Validate non-blank input against a regex."""

    def __init__(self, pattern, message):
        self.pattern = pattern
        self.message = message

    def validate(self, document):
        text = document.text.strip()
        if not text or not self.pattern.match(text):
            raise ValidationError(
                message=self.message, cursor_position=len(document.text)
            )


class _IntValidator(Validator):
    """Validate an integer, optionally bounded below and optionally allowing a blank entry."""

    def __init__(self, min_value=None, allow_blank=False):
        self.min_value = min_value
        self.allow_blank = allow_blank

    def validate(self, document):
        text = document.text.strip()
        if not text:
            if self.allow_blank:
                return
            raise ValidationError(message="A value is required")
        try:
            value = int(text)
        except ValueError as exc:
            raise ValidationError(
                message="Must be an integer", cursor_position=len(document.text)
            ) from exc
        if self.min_value is not None and value < self.min_value:
            raise ValidationError(
                message=f"Must be >= {self.min_value}",
                cursor_position=len(document.text),
            )


def _prompt_int(message, min_value=None, default=None, allow_blank=False):
    """Prompt for an integer.

    A blank entry returns `default`. Blanks are accepted when a default was supplied, or
    when `allow_blank` is set - the latter being how an optional field is left unset.
    """
    text = prompt(
        message,
        validator=_IntValidator(
            min_value=min_value, allow_blank=allow_blank or default is not None
        ),
        validate_while_typing=False,
    ).strip()
    return default if not text else int(text)


def _prompt_name(message):
    """Prompt for a workspace or artifact name under the server's own charset rule."""
    return prompt(
        message,
        validator=_RegexValidator(
            VALID_NAME_RE, "Only alphanumeric characters, '-' and '_' are allowed"
        ),
        validate_while_typing=False,
    ).strip()


def validate_volume_path(ctx, param, value):  # pylint: disable=unused-argument
    """Click callback rejecting a path that does not name a location inside the volume mount.

    These paths are resolved inside the sidecar's mount, not on this host, so `click.Path` is
    the wrong type for them - the file is not here to be checked. What can be checked cheaply
    is the shape the server demands (api/artifact.go): absolute, and within the mount.

    This is a convenience mirror, not the enforcement point, and deliberately the weaker of the
    two checks. It is purely lexical: `..` is not normalized away, so a path like
    `/mnt/cairn/ws/../../etc/passwd` passes here and is caught server side, which resolves it,
    follows symlinks, and reports what it actually resolved to. Failing early only turns the
    obvious round-trip 400 into an immediate message; it never decides the boundary.
    """
    path = PurePosixPath(value)
    if not path.is_absolute():
        raise click.BadParameter(f"must be an absolute path, got '{value}'")

    # `is_relative_to` also accepts the mount itself, which is a directory - the server refuses
    # it on its own grounds, and that is a better error than one invented here.
    if not path.is_relative_to(WORKSPACE_MOUNT_PATH):
        raise click.BadParameter(
            f"must be within the workspace volume mount ({WORKSPACE_MOUNT_PATH}), got '{value}'"
        )

    return value


def interactive(flow, *args):
    """Run an interactive flow, treating Ctrl-C / Ctrl-D as a clean abort."""
    try:
        flow(*args)
    except (KeyboardInterrupt, EOFError):
        click.echo("Aborted.", err=True)
        sys.exit(1)


# ======================================================================================
# Root group


@click.group()
@click.option(
    "--base-url",
    envvar="CAIRN_API_URL",
    default=DEFAULT_BASE_URL,
    show_default=True,
    help="Base URL of the cairn server (env: CAIRN_API_URL).",
)
@click.pass_context
def cli(ctx, base_url):
    """Test CLI for the cairn workspace management API."""
    ctx.ensure_object(dict)
    ctx.obj["base_url"] = base_url


# ======================================================================================
# list


@cli.group("list")
def list_group():
    """List resources."""


@list_group.command("workspace")
@click.option(
    "--volume-state",
    multiple=True,
    type=click.Choice(VOLUME_STATES),
    help="Filter by volume state; repeat to match any of several.",
)
@click.pass_context
def list_workspace(ctx, volume_state):
    """List workspaces, optionally restricted to given volume states.

    The server also accepts offset/limit, which are deliberately not exposed here - a demo
    run wants the whole set.
    """
    # Repeated query parameters, one per requested state, which the handler OR's together.
    params = [("volume_state", state) for state in volume_state]
    resp = call("get", workspaces_url(ctx.obj["base_url"]), params=params)
    show(resp)


@list_group.command("artifact")
@click.argument("workspace")
@click.option(
    "--state",
    type=click.Choice(OBJECT_STATES),
    default=None,
    help="Filter by whether the HEAD version has its content (server default: PRESENT).",
)
@click.pass_context
def list_artifact(ctx, workspace, state):
    """List the artifacts in a workspace, each with its HEAD version and storage object.

    Without --state the server lists PRESENT artifacts only, so one whose HEAD lost its
    content stays out of the way of a caller that did not ask for it. MISSING lists only
    those, and ANY lists everything.
    """
    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, workspace)

    params = {"state": state} if state else {}
    resp = call("get", workspace_artifacts_url(base_url, workspace_id), params=params)
    show(resp)


@list_group.command("object")
@click.option(
    "--checksum",
    multiple=True,
    help="Filter by base64 SHA-256 checksum; repeat to match any of several.",
)
@click.option(
    "--id",
    "object_ids",
    multiple=True,
    help="Filter by storage object ID; repeat to match any of several.",
)
@click.option(
    "--file",
    "files",
    multiple=True,
    type=click.Path(exists=True, dir_okay=False, readable=True),
    help="Filter by the checksum of this local file; repeat to match any of several.",
)
@click.option(
    "--unused", is_flag=True, help="Only list objects no artifact version uses."
)
@click.pass_context
def list_object(ctx, checksum, object_ids, files, unused):
    """List the storage objects cairn holds, oldest first.

    A storage object belongs to no workspace, so this covers the whole deployment. The
    same content is stored once, however many artifact versions use it, so filtering by
    checksum answers whether cairn already holds some content. --file works out that
    checksum from a local file.

    --unused lists the objects no version points at. Maintenance removes those next, once
    they have aged out.
    """
    checksums = list(checksum)
    for path in files:
        click.echo(f"Hashing {path} ...", err=True)
        _, sha256_b64 = hash_file(path)
        checksums.append(sha256_b64)

    # Repeated query parameters, one per value, which the handler OR's together. A base64
    # checksum can hold '+', '/' and '='. requests percent-encodes all three, which matters
    # for '+': sent as-is it arrives as a space, and the server refuses the checksum.
    params = [("checksum", entry) for entry in checksums]
    params += [("id", entry) for entry in object_ids]
    if unused:
        params.append(("unused", "true"))

    resp = call("get", objects_url(ctx.obj["base_url"]), params=params)
    show(resp)


# ======================================================================================
# create


@cli.group()
def create():
    """Create resources."""


@create.command("workspace")
@click.pass_context
def create_workspace(ctx):
    """Define a new workspace interactively.

    This creates the DB record only - the persistent volume is provisioned separately by
    `setup workspace`, so a new workspace always comes back in volume state NONE.
    """
    interactive(_create_workspace_interactive, ctx)


def _create_workspace_interactive(ctx):
    name = _prompt_name("Workspace Name: ")

    description = prompt("Description [blank to omit]: ").strip()

    # Volume metadata is recorded now and only read when the volume is provisioned; omitting
    # it takes the deployment's defaults. The server requires size_bytes > 0 when present.
    size_bytes = _prompt_int(
        "Volume Size Bytes [blank to omit]: ", min_value=1, allow_blank=True
    )

    payload = {"name": name}
    if description:
        payload["description"] = description
    if size_bytes is not None:
        payload["volume_metadata"] = {"size_bytes": size_bytes}

    resp = call("post", workspaces_url(ctx.obj["base_url"]), json=payload)
    show(resp)


@create.command("artifact")
@click.option("-w", "--workspace", required=True, help="Workspace to upload into.")
@click.option(
    "--name", required=True, help="Artifact name; see --help for the charset."
)
@click.argument("path", type=click.Path(exists=True, dir_okay=False, readable=True))
@click.pass_context
def create_artifact(ctx, workspace, name, path):
    """Upload a file and register it as a new artifact.

    --name is required rather than derived from the filename: names may only contain
    alphanumerics, '-' and '_', so a basename carrying an extension would be rejected and
    any rule for stripping one would just be a guess.

    Reusing a name already taken in the workspace comes back as a 500 rather than a
    conflict - this path leaves uniqueness to the database index.
    """
    interactive(_create_artifact_interactive, ctx, workspace, name, path)


def _create_artifact_interactive(ctx, workspace, name, path):
    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, workspace)

    description = prompt("Description [blank to omit]: ").strip()

    staging_object_key = stage_file(base_url, workspace_id, path)

    payload = {"staging_object_key": staging_object_key, "name": name}
    if description:
        payload["description"] = description

    resp = call("post", workspace_artifacts_url(base_url, workspace_id), json=payload)
    show(resp)


# ======================================================================================
# get


@cli.group()
def get():
    """Read resources."""


@get.command("workspace")
@click.argument("name")
@click.pass_context
def get_workspace(ctx, name):
    """Fetch one workspace by name.

    The reply carries `mount_count` alongside the workspace. It is -1 whenever Docker cannot
    answer, which includes the ordinary case of a workspace whose volume does not exist yet -
    that is not an error.
    """
    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, name)
    resp = call("get", workspace_url(base_url, workspace_id))
    show(resp)


@get.command("artifact")
@click.option(
    "-w", "--workspace", required=True, help="Workspace holding the artifact."
)
@click.argument("name")
@click.option(
    "--presign", is_flag=True, help="Also mint and print a presigned GET URL."
)
@click.option(
    "--store-at",
    type=click.Path(dir_okay=False, writable=True),
    default=None,
    help="Download the artifact's content to this file path.",
)
@click.option(
    "--ttl", type=int, default=None, help="Requested GET URL lifetime, in seconds."
)
@click.pass_context
def get_artifact(  # pylint: disable=too-many-arguments,too-many-positional-arguments
    ctx, workspace, name, presign, store_at, ttl
):
    """Fetch one artifact by name, optionally with a download URL or its content.

    The reply carries the artifact with its HEAD version and the HEAD's storage object, and
    the content served is the HEAD's. `artifact get` serves an older version.

    --store-at downloads through a presigned GET URL, so it mints one just as --presign
    does, but the URL is only printed when --presign is given too. The parent directory
    must already exist, and a file already at the path is overwritten.

    --ttl can only shorten the link, never extend it past the deployment's configured
    maximum, which is also the default. Asking to presign an artifact whose HEAD lost its
    content is a hard 409 rather than a quietly absent URL - there is no object to serve.
    """
    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, workspace)
    artifact_id = resolve_artifact_id(base_url, workspace_id, workspace, name)

    fetch_and_store(
        artifact_url(base_url, artifact_id),
        presign,
        store_at,
        ttl,
        lambda body: body["artifact"]["head_object"]["size"],
    )


# ======================================================================================
# update


@cli.group()
def update():
    """Update resources."""


@update.group("workspace")
def update_workspace():
    """Update workspace attributes."""


@update_workspace.command("name")
@click.argument("name")
@click.pass_context
def update_workspace_name(ctx, name):
    """Rename a workspace, prompting for the new name."""
    interactive(_update_workspace_name_interactive, ctx, name)


def _update_workspace_name_interactive(ctx, name):
    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, name)

    new_name = _prompt_name("New Workspace Name: ")

    # The rename endpoint takes its new name as a query parameter, not as a body - unlike the
    # other two update endpoints.
    resp = call(
        "put", workspace_name_url(base_url, workspace_id), params={"name": new_name}
    )
    show(resp)


@update_workspace.command("description")
@click.argument("name")
@click.pass_context
def update_workspace_description(ctx, name):
    """Change a workspace description, prompting for the new text."""
    interactive(_update_workspace_description_interactive, ctx, name)


def _update_workspace_description_interactive(ctx, name):
    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, name)

    description = prompt("Description [blank to clear]: ").strip()
    if not description:
        click.echo("Clearing the description.", err=True)

    # The field is sent even when null, which is how the server is told to clear it - hence a
    # blank entry becomes an explicit None rather than an omitted key.
    resp = call(
        "put",
        workspace_description_url(base_url, workspace_id),
        json={"description": description or None},
    )
    show(resp)


@update_workspace.command("volume-meta")
@click.argument("name")
@click.pass_context
def update_workspace_volume_meta(ctx, name):
    """Change a workspace's volume provisioning metadata, prompting for the new values.

    Only permitted while the workspace has no volume: the metadata describes how to provision
    one, so the server answers 409 once volume state is anything but NONE.
    """
    interactive(_update_workspace_volume_meta_interactive, ctx, name)


def _update_workspace_volume_meta_interactive(ctx, name):
    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, name)

    size_bytes = _prompt_int(
        "Volume Size Bytes [blank to reset to deployment default]: ",
        min_value=1,
        allow_blank=True,
    )
    if size_bytes is None:
        click.echo(
            "Clearing the volume metadata; deployment defaults will apply.", err=True
        )

    # Note the wrapper key: the payload is not a bare {"size_bytes": N}.
    metadata = None if size_bytes is None else {"size_bytes": size_bytes}
    resp = call(
        "put",
        workspace_volume_meta_url(base_url, workspace_id),
        json={"volume_metadata": metadata},
    )
    show(resp)


@update.command("artifact")
@click.option(
    "-w", "--workspace", required=True, help="Workspace holding the artifact."
)
@click.option(
    "-a", "--artifact", required=True, help="Name of the artifact to replace."
)
@click.argument("path", type=click.Path(exists=True, dir_okay=False, readable=True))
@click.pass_context
def update_artifact(ctx, workspace, artifact, path):
    """Replace an artifact's content with a new file, as a new version.

    The upload is the same two steps as a create; only the final call differs, since the
    name and description stay as they were. New content adds a version and moves HEAD to it
    in one update, so there is no window where the artifact points at nothing. Content one
    of the artifact's versions already holds adds no version: HEAD moves to that one
    instead. Either way `revision` goes up by one. Concurrent updates are last writer wins.

    This is also a repair path for an artifact whose HEAD lost its content: with a HEAD
    that has its bytes again, it lists as PRESENT. `artifact head` is the other path.
    """
    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, workspace)
    artifact_id = resolve_artifact_id(base_url, workspace_id, workspace, artifact)

    staging_object_key = stage_file(base_url, workspace_id, path)

    resp = call(
        "put",
        artifact_content_url(base_url, artifact_id),
        json={"staging_object_key": staging_object_key},
    )
    show(resp)


# ======================================================================================
# setup / teardown


@cli.group()
def setup():
    """Provision resources."""


@setup.command("workspace")
@click.argument("name")
@click.pass_context
def setup_workspace(ctx, name):
    """Provision a workspace's persistent volume.

    Synchronous - the call returns only once Docker has created the volume - and idempotent,
    an existing volume being adopted rather than rejected.
    """
    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, name)
    resp = call(
        "post",
        workspace_volume_url(base_url, workspace_id),
        timeout=VOLUME_TIMEOUT_SECS,
    )
    show(resp)


@cli.group("open")
def open_group():
    """Open an interactive session against a resource."""


@open_group.command("workspace")
@click.argument("name")
@click.pass_context
def open_workspace(ctx, name):
    """Open a shell in a throwaway container with the workspace's volume mounted.

    The volume is mounted where every cairn container mounts it, so a path written here is
    the same path the volume-based artifact endpoints take as a source or target - which is
    what makes this useful for staging files before an upload, or checking what a download
    actually landed.

    The container is interactive, so this needs a terminal; it replaces this command's
    stdin, stdout and stderr for as long as the shell runs, and exits with its status.
    """
    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, name)

    resp = call("get", workspace_url(base_url, workspace_id))
    body = decode(resp)
    if not resp.ok or not body.get("success", False):
        fail(resp, body)

    workspace = body["workspace"]
    volume_state = workspace["volume_state"]

    # Docker creates a named volume on demand, so mounting one that was never provisioned
    # would quietly manufacture an empty volume outside cairn's control - and `setup
    # workspace` adopts an existing volume, so the stray would later be taken for the real
    # thing. Refusing here keeps that from happening.
    if volume_state != "READY":
        click.echo(
            f"Workspace '{name}' has no persistent volume (volume_state {volume_state}); "
            "run `setup workspace` first.",
            err=True,
        )
        sys.exit(1)

    command = [
        "docker",
        "run",
        "--rm",
        "-it",
        "-v",
        f"{workspace['volume_name']}:{WORKSPACE_MOUNT_PATH}",
        WORKSPACE_SHELL_IMAGE,
        "/bin/sh",
    ]
    click.echo(f"$ {' '.join(command)}", err=True)

    try:
        # No capture and no redirection: the child inherits this process's streams, which is
        # what `-it` needs to hand the terminal over to the shell.
        completed = subprocess.run(command, check=False)
    except FileNotFoundError:
        click.echo("docker was not found on PATH", err=True)
        sys.exit(1)

    sys.exit(completed.returncode)


@cli.group()
def teardown():
    """Tear down resources."""


@teardown.command("workspace")
@click.argument("name")
@click.pass_context
def teardown_workspace(ctx, name):
    """Tear down a workspace's persistent volume.

    Synchronous and idempotent - an already absent volume is not an error. The server answers
    409 while Docker still reports the volume as mounted.
    """
    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, name)
    resp = call(
        "delete",
        workspace_volume_url(base_url, workspace_id),
        timeout=VOLUME_TIMEOUT_SECS,
    )
    show(resp)


# ======================================================================================
# volume transfer
#
# The other direction from the staging path `create artifact` and `update artifact` take. There
# the client holds the bytes and sends them to the object store itself; here cairn moves them,
# running sidecars that mount the workspace volume, and the client only names a path (DESIGN
# §6.4 for the two upload directions, §7.5.1 for the download). Every path below is resolved
# inside that mount, never on this host.


@cli.group("volume")
def volume_group():
    """Move artifact content through a workspace's persistent volume."""


@volume_group.command("download")
@click.option(
    "-w", "--workspace", required=True, help="Workspace holding the artifact."
)
@click.option("-a", "--artifact", required=True, help="Name of the artifact to fetch.")
@click.argument("target_path", callback=validate_volume_path)
@click.pass_context
def volume_download(ctx, workspace, artifact, target_path):
    """Download an artifact's content into its workspace's persistent volume.

    The target's parent directory must already exist. cairn never creates intermediate
    directories, deliberately (DESIGN §7.5.1) - `open workspace` is where you mkdir one.

    At the target itself: an existing file is overwritten, a symlink is replaced rather than
    followed, and a directory is refused. The reply is the bare response envelope, with no
    artifact in it - use `open workspace` to see what landed.
    """
    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, workspace)
    artifact_id = resolve_artifact_id(base_url, workspace_id, workspace, artifact)

    resp = call(
        "post",
        artifact_load_in_volume_url(base_url, artifact_id),
        json={"target_path": target_path},
        timeout=VOLUME_TRANSFER_TIMEOUT_SECS,
    )
    show(resp)


@volume_group.command("upload")
@click.option("-w", "--workspace", required=True, help="Workspace to upload into.")
@click.option(
    "--name", required=True, help="Artifact name; see --help for the charset."
)
@click.option("--description", default=None, help="Optional artifact description.")
@click.argument("source_path", callback=validate_volume_path)
@click.pass_context
def volume_upload(ctx, workspace, name, description, source_path):
    """Save a file already in the workspace volume as a new artifact.

    --name is required rather than derived from the filename, for the reason `create artifact`
    gives: names may only contain alphanumerics, '-' and '_', so a basename carrying an
    extension would be rejected and any rule for stripping one would just be a guess.

    Unlike `create artifact` the description is a flag here, not a prompt, so a whole transfer
    round trip can be scripted. Reusing a name already taken in the workspace fails.
    """
    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, workspace)

    payload = {"source_path": source_path, "name": name}
    if description:
        payload["description"] = description

    resp = call(
        "post",
        workspace_artifact_from_volume_url(base_url, workspace_id),
        json=payload,
        timeout=VOLUME_TRANSFER_TIMEOUT_SECS,
    )
    show(resp)


@volume_group.command("update")
@click.option(
    "-w", "--workspace", required=True, help="Workspace holding the artifact."
)
@click.option(
    "-a", "--artifact", required=True, help="Name of the artifact to replace."
)
@click.argument("source_path", callback=validate_volume_path)
@click.pass_context
def volume_update(ctx, workspace, artifact, source_path):
    """Replace an artifact's content with a file already in the workspace volume.

    The name and description stay as they were; only the content moves. As on the staging
    path, new content adds a version and moves HEAD to it, content a version already holds
    only moves HEAD back to that version, and concurrent updates are last writer wins.

    This is the volume-side repair path for an artifact whose HEAD lost its content, the
    counterpart to what `update artifact` does from a local file: with a HEAD that has its
    bytes again, it lists as PRESENT.
    """
    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, workspace)
    artifact_id = resolve_artifact_id(base_url, workspace_id, workspace, artifact)

    resp = call(
        "post",
        artifact_update_from_volume_url(base_url, artifact_id),
        json={"source_path": source_path},
        timeout=VOLUME_TRANSFER_TIMEOUT_SECS,
    )
    show(resp)


# ======================================================================================
# artifact
#
# Commands on one artifact, named once on the group: `artifact -w WS -a NAME <command>`. Most
# of them work with its versions (DESIGN §2.4). A version has no name, so it is addressed by
# the ID that `artifact ... list` shows.


@cli.group("artifact")
@click.option(
    "-w", "--workspace", default=None, help="Workspace holding the artifact (required)."
)
@click.option("-a", "--artifact", default=None, help="Name of the artifact (required).")
@click.pass_context
def artifact_group(ctx, workspace, artifact):
    """Work with one artifact: its versions, version limit, name and description.

    -w and -a go before the command, as in `artifact -w my-ws -a report list`.
    """
    ctx.obj["workspace"] = workspace
    ctx.obj["artifact"] = artifact


def _resolve_target(ctx):
    """Resolve the artifact the `artifact` group names, returning (base_url, artifact_id).

    The group's -w and -a are checked here rather than marked required. Click checks a
    group's required options before it reaches the command, which would make
    `artifact list --help` fail. Resolving here, not in the group, also keeps --help from
    calling the server.
    """
    workspace = ctx.obj["workspace"]
    artifact = ctx.obj["artifact"]
    if not workspace or not artifact:
        raise click.UsageError(
            "`artifact` needs -w/--workspace and -a/--artifact, given before the command."
        )

    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, workspace)
    return base_url, resolve_artifact_id(base_url, workspace_id, workspace, artifact)


@artifact_group.command("list")
@click.option(
    "--state",
    type=click.Choice(OBJECT_STATES),
    default=None,
    help="Filter by whether the version has its content (server default: ANY).",
)
@click.pass_context
def artifact_list(ctx, state):
    """List the artifact's versions, oldest first.

    Each version comes with the storage object holding its bytes, and the reply names the
    HEAD version in `head_version_id`. Unlike `list artifact`, the server lists every
    version by default: a version whose bytes were lost shows with a null `object`.
    """
    base_url, artifact_id = _resolve_target(ctx)

    params = {"state": state} if state else {}
    resp = call("get", artifact_versions_url(base_url, artifact_id), params=params)
    show(resp)


@artifact_group.command("get")
@click.argument("version_id")
@click.option(
    "--presign", is_flag=True, help="Also mint and print a presigned GET URL."
)
@click.option(
    "--store-at",
    type=click.Path(dir_okay=False, writable=True),
    default=None,
    help="Download the version's content to this file path.",
)
@click.option(
    "--ttl", type=int, default=None, help="Requested GET URL lifetime, in seconds."
)
@click.pass_context
def artifact_get(ctx, version_id, presign, store_at, ttl):
    """Fetch one version of the artifact, optionally with a download URL or its content.

    The version must belong to this artifact; another artifact's version is not found.
    --presign, --store-at and --ttl work as they do on `get artifact`. A version whose bytes
    were lost has nothing to serve, so asking for a URL for one is a 409.
    """
    base_url, artifact_id = _resolve_target(ctx)

    fetch_and_store(
        artifact_version_url(base_url, artifact_id, version_id),
        presign,
        store_at,
        ttl,
        lambda body: body["version"]["object"]["size"],
    )


@artifact_group.command("head")
@click.argument("version_id")
@click.option(
    "--revision",
    type=int,
    default=None,
    help="Only move HEAD while the artifact is at this revision.",
)
@click.pass_context
def artifact_head(ctx, version_id, revision):
    """Move the artifact's HEAD to one of its versions.

    A pure DB update: the version's content is already stored. Every move raises the
    artifact's `revision` by one, even a move to the version already at HEAD. HEAD can't
    move onto a version whose bytes were lost; that is a 409.

    With --revision the move is a compare-and-swap. It only happens while the artifact is
    still at that revision, and is a 409 otherwise. Without it, the last writer wins.
    """
    base_url, artifact_id = _resolve_target(ctx)

    params = {"version": version_id}
    if revision is not None:
        params["revision"] = revision
    resp = call(
        "put", artifact_current_version_url(base_url, artifact_id), params=params
    )
    show(resp)


@artifact_group.command("max-versions")
@click.option(
    "--max",
    "max_versions",
    type=click.IntRange(min=1),
    default=None,
    help="Keep at most this many versions.",
)
@click.option(
    "--no-limit", is_flag=True, help="Remove the limit and keep every version."
)
@click.option("--yes", "-y", is_flag=True, help="Skip the confirmation prompt.")
@click.pass_context
def artifact_max_versions(ctx, max_versions, no_limit, yes):
    """Set how many versions the artifact keeps, or remove the limit.

    Give exactly one of --max and --no-limit. A limit below the current version count prunes
    the oldest versions at once, and that can't be undone, so this asks first unless -y is
    given. HEAD counts toward the limit but is never pruned. A pruned version's storage
    object stays until the maintenance sweep finds no version uses it. The artifact's
    `revision` does not change.
    """
    if (max_versions is not None) == no_limit:
        raise click.UsageError("Give exactly one of --max and --no-limit.")

    base_url, artifact_id = _resolve_target(ctx)

    if max_versions is not None and not yes:
        resp = call(
            "get",
            artifact_versions_url(base_url, artifact_id),
            params={"state": "ANY"},
        )
        body = decode(resp)
        if not resp.ok or not body.get("success", False):
            fail(resp, body)

        # `versions` is tagged `omitempty`, same as the other listings.
        count = len(body.get("versions") or [])
        if count > max_versions and not click.confirm(
            f"'{ctx.obj['artifact']}' has {count} versions; a limit of {max_versions} "
            f"prunes {count - max_versions} of the oldest (HEAD is always kept). Continue?"
        ):
            click.echo("Aborted.", err=True)
            return

    # Without `max` the server removes the limit.
    params = {"max": max_versions} if max_versions is not None else {}
    resp = call("put", artifact_max_versions_url(base_url, artifact_id), params=params)
    show(resp)


@artifact_group.command("rename")
@click.pass_context
def artifact_rename(ctx):
    """Rename the artifact, prompting for the new name.

    A pure DB update: object keys carry a random suffix, not the name, so nothing in the
    object store moves. Names are unique within the workspace.
    """
    interactive(_artifact_rename_interactive, ctx)


def _artifact_rename_interactive(ctx):
    base_url, artifact_id = _resolve_target(ctx)

    new_name = _prompt_name("New Artifact Name: ")

    # As with the workspace rename, the new name goes in a query parameter, not a body.
    resp = call(
        "put", artifact_name_url(base_url, artifact_id), params={"name": new_name}
    )
    show(resp)


@artifact_group.command("description")
@click.pass_context
def artifact_description(ctx):
    """Change the artifact's description, prompting for the new text."""
    interactive(_artifact_description_interactive, ctx)


def _artifact_description_interactive(ctx):
    base_url, artifact_id = _resolve_target(ctx)

    description = prompt("Description [blank to clear]: ").strip()
    if not description:
        click.echo("Clearing the description.", err=True)

    # The field is sent even when null, which is how the server is told to clear it - hence a
    # blank entry becomes an explicit None rather than an omitted key.
    resp = call(
        "put",
        artifact_description_url(base_url, artifact_id),
        json={"description": description or None},
    )
    show(resp)


# ======================================================================================
# delete


@cli.group()
def delete():
    """Delete resources."""


@delete.command("workspace")
@click.argument("name")
@click.option("--yes", "-y", is_flag=True, help="Skip the confirmation prompt.")
@click.pass_context
def delete_workspace(ctx, name, yes):
    """Delete a workspace and, by cascade, its artifacts and their versions.

    Tear the persistent volume down first: the server answers 409 while the workspace still
    has one. The storage objects the versions used stay until the maintenance sweep removes
    the ones no version uses. The reply is the bare response envelope, with no workspace in
    it.
    """
    if not yes and not click.confirm(
        f"Delete workspace '{name}' and all its artifacts?"
    ):
        click.echo("Aborted.", err=True)
        return

    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, name)
    resp = call("delete", workspace_url(base_url, workspace_id))
    show(resp)


@delete.command("artifact")
@click.option(
    "-w", "--workspace", required=True, help="Workspace holding the artifact."
)
@click.argument("name")
@click.option("--yes", "-y", is_flag=True, help="Skip the confirmation prompt.")
@click.pass_context
def delete_artifact(ctx, workspace, name, yes):
    """Delete an artifact, with every version of it, from a workspace.

    The records go immediately. The storage objects the versions used stay until the
    maintenance sweep removes the ones no version uses; another artifact may still use
    the same content. The reply is the bare response envelope, with no artifact in it.
    """
    if not yes and not click.confirm(f"Delete artifact '{name}' from '{workspace}'?"):
        click.echo("Aborted.", err=True)
        return

    base_url = ctx.obj["base_url"]
    workspace_id = resolve_workspace_id(base_url, workspace)
    artifact_id = resolve_artifact_id(base_url, workspace_id, workspace, name)
    resp = call("delete", artifact_url(base_url, artifact_id))
    show(resp)


if __name__ == "__main__":
    cli()
