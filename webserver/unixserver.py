# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

import socket
import threading
import os
from webserver.logger import get_logger, LogParser

logger, _ = get_logger("runtime", use_buffer=True)
parser = LogParser(logger)


class UnixLogServer:
    def __init__(self, socket_path="/run/runtime/log_runtime.socket"):
        self.socket_path = socket_path
        self.server_socket = None
        self.clients = []
        self.lock = threading.Lock()
        self.running = False

    def start(self):
        """Start the Unix socket server"""
        if self.running:
            logger.warning("Server already running")
            return

        try:
            # Ensure the socket does not already exist
            try:
                os.unlink(self.socket_path)
            except OSError:
                if os.path.exists(self.socket_path):
                    raise

            self.server_socket = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            self.server_socket.bind(self.socket_path)
            self.server_socket.listen(1)
            self.running = True
            threading.Thread(target=self._accept_clients, daemon=True).start()
            logger.info("Log server started at %s", self.socket_path)
        except (OSError, socket.error) as e:
            logger.error("Failed to start server: %s", e)
        except Exception as e:
            logger.error("Failed to start server (unexpected): %s", e)

    def _accept_clients(self):
        """Accept incoming client connections"""
        while self.running:
            try:
                client_sock, _ = self.server_socket.accept()
                with self.lock:
                    if not self.running:
                        client_sock.close()
                        return
                    self.clients.append(client_sock)
                threading.Thread(target=self._handle_client, args=(client_sock,), daemon=True).start()
                logger.info("Client connected")
            except (OSError, socket.error) as e:
                logger.error("Socket error: %s", e)
            except Exception as e:
                logger.error("Error accepting client: %s", e)

    def _handle_client(self, client_sock: socket.socket):
        """Handle communication with a connected client"""
        try:
            with client_sock.makefile('r') as f:
                for line in f:
                    parser.parse_and_log(line)
        except (OSError, socket.error) as e:
            logger.error("Socket error: %s", e)
        except Exception as e:
            logger.error("Error handling client: %s", e)
        finally:
            with self.lock:
                if client_sock in self.clients:
                    self.clients.remove(client_sock)
            client_sock.close()
            logger.info("Client disconnected")

    def stop(self):
        """Stop the Unix socket server"""
        if not self.running:
            logger.warning("Server not running")
            return

        self.running = False
        if self.server_socket:
            self.server_socket.close()
            self.server_socket = None
        with self.lock:
            for client in self.clients:
                # makefile() holds a reference, so close alone cannot wake a blocked reader.
                try:
                    client.shutdown(socket.SHUT_RDWR)
                except OSError:
                    pass  # The peer may already have disconnected.
                client.close()
            self.clients.clear()
        try:
            os.unlink(self.socket_path)
        except OSError:
            if os.path.exists(self.socket_path):
                logger.error("Failed to remove socket file")
        except Exception as e:
            logger.error("Error during server shutdown: %s", e)
        logger.info("Log server stopped")
