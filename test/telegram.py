# 假的 Telegram：把收到的消息逐条追加到文件。用法：telegram.py <文件> <监听地址>
import json, sys
from http.server import BaseHTTPRequestHandler, HTTPServer


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.path.endswith("/sendMessage"):
            with open(sys.argv[1], "a", encoding="utf-8") as f:
                f.write(body["text"] + "\n---\n")
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b'{"ok":true}')


HTTPServer((sys.argv[2], 8099), Handler).serve_forever()
