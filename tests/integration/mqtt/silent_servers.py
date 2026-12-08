# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""Servers that never answer, for TC63: TCP on 10.0.0.6:1883 accepts and stays silent, UDP on 10.0.0.53:53 reads DNS queries and drops them."""

import socket
import threading


def silent_tcp(host, port):
    """Accepts every connection and keeps it open without reading or writing."""
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind((host, port))
    srv.listen(64)
    held = []
    while True:
        conn, _ = srv.accept()
        held.append(conn)


def silent_udp(host, port):
    """Reads every datagram and never replies."""
    srv = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    srv.bind((host, port))
    while True:
        srv.recvfrom(4096)


def main():
    threading.Thread(target=silent_tcp, args=("10.0.0.6", 1883), daemon=True).start()
    silent_udp("10.0.0.53", 53)


if __name__ == "__main__":
    main()
