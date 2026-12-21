"""Mesh v1 via the installed gptadmin CLI. All streams carry binary NDJSON."""

import base64
import json
import os
import re
import subprocess
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from dataclasses import dataclass, field
from typing import Callable, Iterator, Optional, Tuple

__all__ = ["Connection", "Invitation", "MeshError", "PairOffer", "invite", "pair",
           "direct_grant", "direct_revoke"]

Words = Tuple[str, str, str]
_NAME = r"[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}"
# Control events contain a 2048-byte ticket at most, plus its decoded request.
_EVENT_LIMIT = 16384


class MeshError(RuntimeError):
    """The CLI rejected the operation or returned an invalid response."""


@dataclass(frozen=True)
class PairOffer:
    """Requested access only; pairing grants no rights."""

    tools: Tuple[str, ...] = ()
    read_roots: Tuple[str, ...] = ()
    write_roots: Tuple[str, ...] = ()


@dataclass(frozen=True)
class Invitation:
    ticket: str = field(repr=False)
    target: str
    expires_ms: int
    requested: PairOffer = PairOffer()


def _target(value: str) -> str:
    if not isinstance(value, str) or not re.fullmatch(f"{_NAME}/{_NAME}", value):
        raise ValueError("expected machine/service")
    return value


def _environment(config_dir, mesh_socket=None):
    env = os.environ.copy()
    if config_dir is not None:
        env["GPTADMIN_CONFIG_DIR"] = os.path.abspath(config_dir)
    if mesh_socket is not None:
        env["GPTADMIN_MESH_CORE_SOCKET"] = os.fspath(mesh_socket)
    return env


def _response(data: bytes) -> dict:
    try:
        result = json.loads(data)
    except ValueError:
        raise MeshError("invalid bezhands response") from None
    if not isinstance(result, dict):
        raise MeshError("expected a bezhands JSON object")
    return result


def _requested(event: dict) -> PairOffer:
    request = event.get("requested", {})
    if not isinstance(request, dict):
        raise MeshError("invalid pairing request")
    fields = [request.get(key, []) for key in ("tools", "read_roots", "write_roots")]
    if not all(isinstance(items, list) and all(isinstance(v, str) for v in items)
               for items in fields):
        raise MeshError("invalid pairing request")
    return PairOffer(*(tuple(items) for items in fields))


def _words(event: dict) -> Words:
    words = event.get("words")
    if not isinstance(words, list) or len(words) != 3 or not all(
        isinstance(word, str) and word for word in words
    ):
        raise MeshError("invalid pairing confirmation")
    return tuple(words)


def _access_args(tools, read_roots, write_roots):
    args = []
    for flag, values in (("--tool", tools), ("--read-root", read_roots),
                         ("--write-root", write_roots)):
        if isinstance(values, (str, bytes)):
            raise ValueError(f"expected a sequence for {flag}")
        for value in values:
            args.extend([flag, os.fspath(value)])
    return args


def _key_args(private_key_file, peer_public_key_file):
    if private_key_file is None and peer_public_key_file is None:
        return []
    if private_key_file is None or peer_public_key_file is None:
        raise ValueError("both key files must be absolute paths")
    paths = (os.fsdecode(private_key_file), os.fsdecode(peer_public_key_file))
    for path in paths:
        path.encode("utf-8")
        if (path == "/" or not os.path.isabs(path) or os.path.normpath(path) != path
                or path.startswith("//") or "\x00" in path):
            raise ValueError("expected clean absolute key paths")
    return ["--private-key-file", paths[0], "--peer-public-key-file", paths[1]]


def _errors(stream):
    prefix = stream.read(_EVENT_LIMIT)
    while stream.read(_EVENT_LIMIT):
        pass
    return prefix


def _control(args, env, *, ticket=None, on_offer=None):
    stdin = subprocess.PIPE if ticket is not None else subprocess.DEVNULL
    with subprocess.Popen(
        args, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, stdin=stdin
    ) as proc, ThreadPoolExecutor(max_workers=1) as pool:
        try:
            errors = pool.submit(_errors, proc.stderr)
            if ticket is not None:
                proc.stdin.write(ticket)
                proc.stdin.close()
            if on_offer is not None:
                line = proc.stdout.readline(_EVENT_LIMIT + 1)
                if len(line) > _EVENT_LIMIT:
                    raise MeshError("oversized pairing offer")
                if line:
                    on_offer(_response(line))
            output = proc.stdout.read(_EVENT_LIMIT + 1)
            if len(output) > _EVENT_LIMIT:
                raise MeshError("oversized bezhands response")
            if proc.wait():
                message = errors.result().decode(errors="replace").strip()
                raise MeshError(message or f"bezhands exited {proc.returncode}")
            return _response(output)
        except BaseException:
            proc.kill()
            raise


def invite(target: str, guest: str, publish: Callable[[Invitation], None], *,
           socket=None, ttl: int = 300, mesh_socket=None, config_dir=None,
           cli="gptadmin", tools=(), read_roots=(), write_roots=()) -> Words:
    """Publish a single-use offer, then wait for the peer's confirmation.

    socket is the host's pairing listener; mesh_socket selects local MeshD.
    The callback must deliver the offer and return before expiry.
    """
    args = [cli, "invite", _target(target), "--peer", guest, "--ttl", str(ttl), "--json"]
    if socket is not None:
        args.extend(["--socket", os.fspath(socket)])
    args.extend(_access_args(tools, read_roots, write_roots))

    def on_offer(offer):
        ticket, expires = offer.get("invitation"), offer.get("expires_ms")
        if (offer.get("target") != target or not isinstance(ticket, str)
                or not ticket or type(expires) is not int):
            raise MeshError("invalid pairing offer")
        publish(Invitation(ticket, target, expires, _requested(offer)))

    return _words(_control(args, _environment(config_dir, mesh_socket), on_offer=on_offer))


def _direct(action, service, peer, options, config_dir, cli):
    args = [cli, "direct", action, "--service", service, "--peer", peer, "--json", *options]
    result = _control(args, _environment(config_dir))
    if (result.get("ok") is not True or result.get("command") != "direct"
            or result.get("action") != action or result.get("service") != service
            or result.get("peer") != peer):
        raise MeshError("invalid direct receipt")
    return result


def direct_grant(service: str, peer: str, *, tools, read_roots=(), write_roots=(),
                 managed_ref=None, private_key_file=None, peer_public_key_file=None,
                 config_dir=None, cli="gptadmin") -> dict:
    """Replace host rights. Key paths refer to files on the granting host."""
    options = _access_args(tools, read_roots, write_roots)
    if managed_ref is not None:
        options.extend(["--managed-ref", managed_ref])
    options.extend(_key_args(private_key_file, peer_public_key_file))
    return _direct("grant", service, peer, options, config_dir, cli)


def direct_revoke(service: str, peer: str, *, config_dir=None, cli="gptadmin") -> dict:
    """Revoke host rights and interrupt outstanding requests."""
    return _direct("revoke", service, peer, (), config_dir, cli)


@dataclass(frozen=True)
class Connection:
    """Reopen a saved connection by machine/service in the same CLI config."""

    target: str
    config_dir: Optional[str] = None
    cli: str = "gptadmin"
    requested: PairOffer = field(default=PairOffer(), compare=False)

    @contextmanager
    def stdio(self, *, private_key_file=None, peer_public_key_file=None) -> Iterator[subprocess.Popen]:
        """Write MCP frames to proc.stdin, flush, and read replies from proc.stdout.

        stderr is inherited. Close stdin and drain pending replies before exit.
        Raising inside the context cancels the child without retrying calls.
        """
        args = [self.cli, "connect", _target(self.target)]
        args.extend(_key_args(private_key_file, peer_public_key_file))
        with subprocess.Popen(args, env=_environment(self.config_dir),
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE) as proc:
            try:
                yield proc
                proc.stdin.close()
                proc.stdout.close()
                proc.wait()
            except BaseException:
                proc.kill()
                raise
            if proc.returncode:
                raise subprocess.CalledProcessError(proc.returncode, args)


def pair(ticket: str, *, config_dir=None, mesh_socket=None,
         cli="gptadmin") -> Tuple[Connection, Words]:
    """Pair and save in an existing config_dir (default: CLI configuration).

    The CLI validates the ticket, pins the peer and refuses conflicting saves.
    Compare the returned words with invite() before using the connection.
    """
    if len(ticket) > 2048:
        raise ValueError("invalid invitation")
    raw = ticket.strip().encode("ascii")
    # Read only the label locally; requested access comes from the CLI.
    try:
        target = _target(json.loads(base64.urlsafe_b64decode(raw + b"=="))["target"])
    except (ValueError, TypeError, KeyError, RecursionError):
        raise ValueError("invalid invitation") from None
    directory = os.path.abspath(config_dir) if config_dir is not None else None
    result = _control([cli, "pair", "-", "--json"], _environment(directory, mesh_socket), ticket=raw)
    return Connection(target, directory, cli, _requested(result)), _words(result)
