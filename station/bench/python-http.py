#!/usr/bin/python3 -ISB
import os
import socketserver
import signal
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


class Server(ThreadingHTTPServer):
    # HTTPServer.server_bind performs reverse DNS even on 0.0.0.0. The
    # benchmark namespace intentionally has no upstream DNS.
    def server_bind(self):
        socketserver.TCPServer.server_bind(self)
        self.server_name, self.server_port = self.server_address[:2]


class Handler(BaseHTTPRequestHandler):
    disable_nagle_algorithm = True
    protocol_version = "HTTP/1.1"

    def do_GET(self):
        data = ("ok version=%s slot=%s\n" % (os.environ["APP_VERSION"], os.getenv("SLOT", ""))).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *args):
        pass


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
    Server(("0.0.0.0", int(os.environ["PORT"])), Handler).serve_forever()
