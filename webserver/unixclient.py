# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

import os
import socket
from threading import Lock
from typing import Optional
from webserver.logger import get_logger
from webserver.socket_fields import has_control_character

logger, _ = get_logger(use_buffer=True)
mutex = Lock()

# Longest command line the runtime accepts: COMMAND_BUFFER_SIZE - 1 in core/src/plc_app/unix_socket.h.
MAX_COMMAND_LENGTH = 8191
# Largest reply read: MAX_RESPONSE_SIZE in unix_socket.h plus margin.
MAX_REPLY_SIZE = 65536 + 256
# Reply for a command over MAX_COMMAND_LENGTH; the runtime sends the same for one it receives.
TOO_LONG_REPLY = "COMMAND:ERROR_TOO_LONG"
# Reply for a command that is not exactly one line; such a command is never sent.
INVALID_REPLY = "COMMAND:ERROR_INVALID"


def _is_one_line(msg: str) -> bool:
    """Whether ``msg`` is one non-empty command line: no control character but one final newline."""
    body = msg[:-1] if msg.endswith("\n") else msg
    return bool(body) and not has_control_character(body)


class SyncUnixClient:
    def __init__(self, socket_path="/run/runtime/plc_runtime.socket"):
        self.socket_path = socket_path
        self.sock: Optional[socket.socket] = None

    def is_connected(self):
        with mutex:
            if self.sock is None:
                return False
            return True

    def connect(self):
        """Connect to the Unix socket server"""
        # Release any prior socket before claiming a new fd. Without this,
        # repeated reconnect attempts (e.g. while the runtime is down)
        # leak a socket fd per call and eventually hit EMFILE.
        self.close()

        if not os.path.exists(self.socket_path):
            raise FileNotFoundError(f"Socket not found: {self.socket_path}")

        sock = None
        try:
            logger.debug("Connecting to socket %s", self.socket_path)
            sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            sock.settimeout(1.0)  # 1s timeout on blocking calls
            sock.connect(self.socket_path)
            # Only publish the socket after a successful connect, so
            # is_connected() never returns True for an unconnected fd.
            self.sock = sock
            logger.debug("Connected to server socket %s", self.socket_path)
        except Exception as e:
            # The caller decides whether a failure is worth reporting (plc_main may still be booting)
            logger.debug("Failed to connect: %s", e)
            if sock is not None:
                try:
                    sock.close()
                except OSError:
                    pass

    def send_message(self, msg: str):
        if not self.sock:
            raise RuntimeError("Socket not connected")
        if not _is_one_line(msg):
            logger.error("Command of %d characters not sent: it is not one line", len(msg))
            return

        with mutex:
            data = msg.encode()
            try:
                self.sock.sendall(data)
                # logger.info("Sent message: %s", data)
            except Exception as e:
                logger.error("Error sending message: %s", e)

    def recv_message(self, timeout: float = 0.5) -> Optional[str]:
        """Receive message from the server. Reads until newline to ensure complete message."""
        if not self.sock:
            raise RuntimeError("Socket not connected")

        with mutex:
            self.sock.settimeout(timeout)
            try:
                buffer = bytearray()
                max_size = 65536 + 256

                while len(buffer) < max_size:
                    chunk = self.sock.recv(4096)
                    if not chunk:
                        if buffer:
                            break
                        return None

                    buffer.extend(chunk)

                    if b"\n" in buffer:
                        break

                if not buffer:
                    return None

                message = buffer.decode("utf-8").strip()
                logger.debug(
                    "Received message: %s",
                    message[:200] + "..." if len(message) > 200 else message,
                )
                return message
            except socket.timeout:
                logger.warning("Timeout waiting for message")
                return None
            except Exception:
                return None

    def send_and_receive(self, msg: str, timeout: float = 0.5) -> Optional[str]:
        """
        Send a message and receive its one-line reply atomically with mutex held.

        A reply that does not arrive, or more than one line, means the stream is out of step with
        the requests; the connection is then reopened so a late reply is never read as the answer
        to a later request.
        """
        if not self.sock:
            raise RuntimeError("Socket not connected")
        if not _is_one_line(msg):
            logger.error("Command of %d characters not sent: it is not one line", len(msg))
            return INVALID_REPLY

        data = msg.encode()
        if len(data.rstrip(b"\n")) > MAX_COMMAND_LENGTH:
            logger.error(
                "Command of %d bytes not sent: the runtime accepts at most %d",
                len(data),
                MAX_COMMAND_LENGTH,
            )
            return TOO_LONG_REPLY

        with mutex:
            self._discard_pending_locked()
            try:
                self.sock.sendall(data)
            except OSError as e:
                logger.error("Error sending message: %s", e)
                self._reopen_locked()
                return None

            buffer = bytearray()
            try:
                self.sock.settimeout(timeout)
                while b"\n" not in buffer and len(buffer) < MAX_REPLY_SIZE:
                    chunk = self.sock.recv(4096)
                    if not chunk:
                        break
                    buffer.extend(chunk)
            except TimeoutError:
                logger.warning("Timeout waiting for reply to %s", msg[:40].strip())
                self._reopen_locked()
                return None
            except OSError as e:
                logger.error("Error receiving reply: %s", e)
                self._reopen_locked()
                return None

            line, sep, rest = bytes(buffer).partition(b"\n")
            if not sep or rest.strip():
                logger.warning(
                    "Reply out of step with the request (%s); reopening the runtime socket",
                    "incomplete" if not sep else "extra data after the reply",
                )
                self._reopen_locked()
                if not sep:
                    return None

            message = line.decode("utf-8", errors="replace").strip()
            logger.debug(
                "Received message: %s",
                message[:200] + "..." if len(message) > 200 else message,
            )
            return message or None

    def _discard_pending_locked(self) -> None:
        """Drop bytes already waiting on the socket, such as the reply to a send_message call."""
        if self.sock is None:
            return
        dropped = 0
        try:
            self.sock.setblocking(False)
            while True:
                chunk = self.sock.recv(4096)
                if not chunk:
                    break
                dropped += len(chunk)
        except (BlockingIOError, InterruptedError):
            pass
        except OSError as e:
            logger.debug("Error draining runtime socket: %s", e)
        finally:
            if self.sock is not None:
                self.sock.setblocking(True)
        if dropped:
            logger.warning("Discarded %d stale bytes from the runtime socket", dropped)

    def _reopen_locked(self) -> None:
        """Replace the connection with a new one; caller holds the mutex."""
        old, self.sock = self.sock, None
        if old is not None:
            try:
                old.close()
            except OSError:
                pass
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            sock.settimeout(1.0)
            sock.connect(self.socket_path)
        except OSError as e:
            logger.warning("Could not reopen the runtime socket: %s", e)
            sock.close()
            return
        self.sock = sock

    def close(self):
        if self.sock:
            logger.debug("Closing connection")
            try:
                self.sock.close()
            finally:
                self.sock = None
