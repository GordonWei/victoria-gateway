# Tiny stand-in for Telegram/Slack: prints each summary victoria-gateway
# POSTs to its webhook channel. `docker compose logs -f receiver` to watch.
import http.server
import json


class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        try:
            a = json.loads(body or b"{}")
        except ValueError:
            a = {"summary": body.decode("utf-8", "replace")}
        by = a.get("analyzed_by", "?")
        if a.get("escalated_to"):
            by += " (escalated to " + a["escalated_to"] + ")"
        print("=" * 72)
        print(f"{a.get('alert_name')} on {a.get('host')} | analyzed by: {by}")
        print("-" * 72)
        print(a.get("summary") or a.get("error") or "(empty)")
        print(flush=True)
        self.send_response(200)
        self.end_headers()

    def log_message(self, *args):
        pass


http.server.ThreadingHTTPServer(("", 8080), Handler).serve_forever()
