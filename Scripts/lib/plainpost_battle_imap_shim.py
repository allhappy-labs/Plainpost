"""Provider-profile IMAP endpoints for the Sync Node battle test.

Terminates implicit TLS and relays to a plaintext Dovecot listener.

BATTLE_SHIM_PROFILE=purelymail (the default) changes only what makes
Purelymail different from Dovecot as a generic IMAP server:

* CAPABILITY (untagged responses and [CAPABILITY ...] codes) never lists
  LIST-EXTENDED, LIST-STATUS or SPECIAL-USE (nor STARTTLS/LOGINDISABLED, which
  only describe the plaintext backend), and LIST marks no folder roles;
* a LIST or LSUB that uses LIST-EXTENDED syntax (selection options or RETURN)
  is answered BAD without reaching Dovecot;
* after any tagged NO or BAD the server says BYE and closes the connection.

Optional quirk, switched by a file in BATTLE_SHIM_CONTROL: `nil-sizes` turns
every RFC822.SIZE value into NIL.

BATTLE_SHIM_PROFILE=latency relays Dovecot unchanged but answers every
command BATTLE_SHIM_COMMAND_DELAY_MS late, as a remote provider does (Gmail
takes a second or more per command). It logs one line per command name and
one per IDLE, with the selected folder, its start and how long it held the
connection, so the driver can tell what the Node spent its connection on,
and one line per completed command with the bytes the server sent for it
(what Gmail counts against an account's daily IMAP download limit).

Credentials and message content are never logged.
"""

import asyncio
import os
import re
import ssl
import sys
import time

LITERAL = re.compile(rb"\{(\d+)\+?\}\r\n$")
TAGGED = re.compile(rb"^[^\s*+][^\s]* (OK|NO|BAD)(?: |\r\n)", re.IGNORECASE)
TAGGED_FAILURE = re.compile(rb"^([^\s*+][^\s]*) (NO|BAD)(?: |\r\n)", re.IGNORECASE)
COMMAND = re.compile(rb"^([^\s]+) ([A-Za-z]+)(?: (.*))?\r\n$", re.DOTALL)
EXTENDED_LIST = re.compile(rb"(^\(|\sRETURN\s*\()", re.IGNORECASE)
CAPABILITY_CODE = re.compile(rb"\[CAPABILITY ([^\]]*)\]", re.IGNORECASE)
REMOVED = {b"LIST-EXTENDED", b"LIST-STATUS", b"SPECIAL-USE", b"STARTTLS", b"LOGINDISABLED"}
LIST_ATTRIBUTES = re.compile(rb"^(\* (?:LIST|LSUB) \()([^)]*)(\))", re.IGNORECASE)
SPECIAL_USE_ATTRIBUTES = {b"\\ALL", b"\\ARCHIVE", b"\\DRAFTS", b"\\FLAGGED", b"\\JUNK", b"\\SENT", b"\\TRASH", b"\\IMPORTANT"}
RFC822_SIZE = re.compile(rb"RFC822\.SIZE \d+", re.IGNORECASE)
MAX_LINE = 64 * 1024 * 1024

CONTROL = os.environ.get("BATTLE_SHIM_CONTROL", "")
LATENCY = os.environ.get("BATTLE_SHIM_PROFILE", "purelymail") == "latency"
COMMAND_DELAY = int(os.environ.get("BATTLE_SHIM_COMMAND_DELAY_MS", "0")) / 1000.0
SELECTED = re.compile(rb'^(?:"((?:[^"\\]|\\.)*)"|(\S+))', re.IGNORECASE)


def log(message):
    sys.stdout.write("battle-shim " + message + "\n")
    sys.stdout.flush()


def quirk(name):
    return bool(CONTROL) and os.path.exists(os.path.join(CONTROL, name))


def strip_capabilities(tokens):
    return b" ".join(token for token in tokens.split(b" ") if token.upper() not in REMOVED)


def rewrite_server_segment(segment):
    if LATENCY:
        return segment
    if segment.upper().startswith(b"* CAPABILITY "):
        body = segment[len(b"* CAPABILITY "):-2]
        segment = b"* CAPABILITY " + strip_capabilities(body) + b"\r\n"
    # Without SPECIAL-USE a server marks no folder roles.
    segment = LIST_ATTRIBUTES.sub(lambda match: match.group(1) + b" ".join(flag for flag in match.group(2).split() if flag.upper() not in SPECIAL_USE_ATTRIBUTES) + match.group(3), segment)
    segment = CAPABILITY_CODE.sub(lambda match: b"[CAPABILITY " + strip_capabilities(match.group(1)) + b"]", segment)
    if quirk("nil-sizes"):
        segment = RFC822_SIZE.sub(b"RFC822.SIZE NIL", segment)
    return segment


async def read_response(reader):
    """One server response: line segments with any literals in between."""
    parts = []
    while True:
        segment = await reader.readuntil(b"\r\n")
        parts.append(("line", segment))
        match = LITERAL.search(segment)
        if not match:
            return parts
        parts.append(("literal", await reader.readexactly(int(match.group(1)))))


async def server_to_client(upstream, client, state):
    try:
        while True:
            parts = await read_response(upstream)
            first = parts[0][1]
            out = bytearray()
            for kind, value in parts:
                out += rewrite_server_segment(value) if kind == "line" else value
            client.write(bytes(out))
            await client.drain()
            if LATENCY:
                state["unlogged"] = state.get("unlogged", 0) + len(out)
                if TAGGED.match(first):
                    log("reply bytes=%d at=%.3f" % (state.pop("unlogged"), time.time()))
            if TAGGED.match(first):
                state["outstanding"] = max(0, state.get("outstanding", 0) - 1)
                if state["outstanding"] == 0:
                    state["idle"].set()
            if TAGGED_FAILURE.match(first) and not state.get("closing") and not LATENCY:
                log("tagged failure; closing with BYE")
                await say_bye(client, state)
                return
    except (asyncio.IncompleteReadError, ConnectionError, ssl.SSLError, asyncio.LimitOverrunError):
        return


async def say_bye(client, state):
    state["closing"] = True
    try:
        client.write(b"* BYE Purelymail-profile endpoint closes the connection after an error\r\n")
        await client.drain()
    except (ConnectionError, ssl.SSLError):
        pass
    client.close()


async def client_to_server(reader, upstream, client, state):
    try:
        while True:
            first = await reader.readuntil(b"\r\n")
            command = COMMAND.match(first)
            if not LATENCY and command and command.group(2).upper() in (b"LIST", b"LSUB") and command.group(3) is not None and EXTENDED_LIST.search(command.group(3)):
                tag = command.group(1)
                # Answer in order: earlier pipelined commands finish first.
                await state["idle"].wait()
                log("LIST-EXTENDED syntax refused with BAD")
                client.write(tag + b" BAD Error in IMAP command LIST: Unsupported arguments\r\n")
                await client.drain()
                await say_bye(client, state)
                upstream.close()
                return
            if command:
                state["outstanding"] = state.get("outstanding", 0) + 1
                state["idle"].clear()
            if LATENCY:
                await observe_command(command, first, state)
            upstream.write(first)
            await upstream.drain()
            segment = first
            while True:
                match = LITERAL.search(segment)
                if not match:
                    break
                upstream.write(await reader.readexactly(int(match.group(1))))
                segment = await reader.readuntil(b"\r\n")
                upstream.write(segment)
                await upstream.drain()
    except (asyncio.IncompleteReadError, ConnectionError, ssl.SSLError, asyncio.LimitOverrunError):
        return
    finally:
        upstream.close()


async def observe_command(command, line, state):
    """Latency profile: delay each command and log what it was."""
    if not command:
        if line.strip().upper() == b"DONE" and state.get("idle_started"):
            started = state.pop("idle_started")
            log("idle mailbox=%s start=%.3f seconds=%.3f" % (state.get("selected", "-"), started, time.time() - started))
        return
    name = command.group(2).upper()
    arguments = command.group(3) or b""
    if name == b"UID":
        name += b" " + arguments.split(b" ", 1)[0].upper()
    if name in (b"SELECT", b"EXAMINE"):
        match = SELECTED.match(arguments)
        if match:
            state["selected"] = (match.group(1) or match.group(2) or b"-").decode("utf-8", "replace")
    now = time.time()
    if name == b"IDLE":
        state["idle_started"] = now
        log("idle-start mailbox=%s at=%.3f" % (state.get("selected", "-"), now))
    log("command name=%s at=%.3f" % (name.decode("ascii", "replace").replace(" ", "_"), now))
    if COMMAND_DELAY > 0:
        await asyncio.sleep(COMMAND_DELAY)


async def handle(client_reader, client_writer):
    host, port = os.environ["BATTLE_SHIM_UPSTREAM"].rsplit(":", 1)
    try:
        upstream_reader, upstream_writer = await asyncio.open_connection(host, int(port), limit=MAX_LINE)
    except OSError:
        log("upstream unavailable")
        client_writer.write(b"* BYE upstream unavailable\r\n")
        client_writer.close()
        return
    log("connection")
    state = {"idle": asyncio.Event()}
    state["idle"].set()
    tasks = [
        asyncio.create_task(server_to_client(upstream_reader, client_writer, state)),
        asyncio.create_task(client_to_server(client_reader, upstream_writer, client_writer, state)),
    ]
    await asyncio.wait(tasks, return_when=asyncio.FIRST_COMPLETED)
    for task in tasks:
        task.cancel()
    if state.get("idle_started"):
        started = state.pop("idle_started")
        log("idle mailbox=%s start=%.3f seconds=%.3f closed" % (state.get("selected", "-"), started, time.time() - started))
    if LATENCY and state.get("unlogged"):
        log("reply bytes=%d at=%.3f" % (state.pop("unlogged"), time.time()))
    upstream_writer.close()
    client_writer.close()


async def main():
    context = ssl.create_default_context(ssl.Purpose.CLIENT_AUTH)
    context.minimum_version = ssl.TLSVersion.TLSv1_2
    context.load_cert_chain(os.environ["BATTLE_SHIM_TLS_CERT"], os.environ["BATTLE_SHIM_TLS_KEY"])
    server = await asyncio.start_server(handle, "0.0.0.0", int(os.environ.get("BATTLE_SHIM_LISTEN_PORT", "993")), ssl=context, limit=MAX_LINE)
    log("listening")
    async with server:
        await server.serve_forever()


if __name__ == "__main__":
    asyncio.run(main())
