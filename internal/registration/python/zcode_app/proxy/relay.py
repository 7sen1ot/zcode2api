"""One local HTTP relay per account forwards through its authenticated SOCKS5 session.

Chromium cannot authenticate SOCKS5 proxies; the relay keeps the same exit IP.
"""

import asyncio
import struct


async def _open_socks(target_host, target_port, up):
    """Dial target through the SOCKS5 gateway (username/password auth)."""
    reader, writer = await asyncio.open_connection(up["host"], up["port"])
    writer.write(b"\x05\x02\x00\x02")
    await writer.drain()
    ver, method = await reader.readexactly(2)
    if method == 2:
        user = up["username"].encode()
        pwd = up["password"].encode()
        writer.write(bytes([1, len(user)]) + user + bytes([len(pwd)]) + pwd)
        await writer.drain()
        _, status = await reader.readexactly(2)
        if status != 0:
            raise ConnectionError(f"SOCKS5 认证失败 status={status}")
    elif method != 0:
        raise ConnectionError(f"SOCKS5 不支持的认证方式 {method}")

    raw = target_host.encode()
    writer.write(bytes([5, 1, 0, 3, len(raw)]) + raw + struct.pack("!H", target_port))
    await writer.drain()
    _, rep, _, atyp = await reader.readexactly(4)
    if rep != 0:
        raise ConnectionError(f"SOCKS5 CONNECT 被拒 rep={rep}")
    if atyp == 1:
        await reader.readexactly(6)
    elif atyp == 3:
        ln = (await reader.readexactly(1))[0]
        await reader.readexactly(ln + 2)
    else:
        await reader.readexactly(18)
    return reader, writer


async def _pipe(reader, writer):
    try:
        while True:
            chunk = await reader.read(65536)
            if not chunk:
                break
            writer.write(chunk)
            await writer.drain()
    except Exception:  # noqa: BLE001 -连接被任一端关闭都算正常结束
        pass
    finally:
        try:
            writer.close()
        except Exception:
            pass


async def _handle(client_reader, client_writer, up):
    try:
        head = await asyncio.wait_for(client_reader.readuntil(b"\r\n\r\n"), timeout=20)
    except Exception:
        client_writer.close()
        return
    try:
        first = head.split(b"\r\n", 1)[0].decode("latin-1")
        method, uri, _ = first.split(" ")
    except Exception:
        client_writer.close()
        return

    if method.upper() == "CONNECT":
        host, _, port = uri.rpartition(":")
        host, port = host or uri, int(port or 443)
        try:
            r, w = await _open_socks(host, port, up)
        except Exception as exc:  # noqa: BLE001
            client_writer.write(f"HTTP/1.1 502 Bad Gateway\r\n\r\n{exc}".encode())
            await client_writer.drain()
            client_writer.close()
            return
        client_writer.write(b"HTTP/1.1 200 Connection Established\r\n\r\n")
        await client_writer.drain()
        await asyncio.gather(_pipe(client_reader, w), _pipe(r, client_writer))
        return

    # plain HTTP: absolute-URI request, forward as-is through the tunnel
    from urllib.parse import urlsplit

    parts = urlsplit(uri)
    if not parts.hostname:
        client_writer.close()
        return
    try:
        r, w = await _open_socks(parts.hostname, parts.port or 80, up)
    except Exception as exc:  # noqa: BLE001
        client_writer.write(f"HTTP/1.1 502 Bad Gateway\r\n\r\n{exc}".encode())
        await client_writer.drain()
        client_writer.close()
        return
    path = parts.path or "/"
    if parts.query:
        path += "?" + parts.query
    lines = head.split(b"\r\n")
    lines[0] = f"{method} {path} HTTP/1.1".encode()
    w.write(b"\r\n".join(lines))
    await w.drain()
    await asyncio.gather(_pipe(client_reader, w), _pipe(r, client_writer))


class Relay:
    """Async local proxy; `await start()` gives you the port, `await stop()` kills it."""

    def __init__(self, upstream):
        self.upstream = upstream
        self.server = None
        self.port = None

    async def start(self, host="127.0.0.1", port=0):
        self.server = await asyncio.start_server(
            lambda r, w: _handle(r, w, self.upstream), host, port)
        self.port = self.server.sockets[0].getsockname()[1]
        return self.port

    async def stop(self):
        if self.server:
            self.server.close()
            try:
                await self.server.wait_closed()
            except Exception:
                pass

    def playwright_proxy(self):
        return {"server": f"http://127.0.0.1:{self.port}"}
