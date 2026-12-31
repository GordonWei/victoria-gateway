# Stand-in for two services of a real app, picked by the ROLE variable:
# "shop" (default) logs a checkout error every ~15s, "search" logs a slow
# search every ~20s; both log normal requests too and expose Prometheus
# counters on :8000/metrics. Prometheus alerts on the counters;
# victoria-gateway then reads that service's container logs to explain why.
#
# They are two containers on purpose: with both faults in one container's
# log, the small first-pass model blames one for the other (see README.md).
import datetime
import http.server
import os
import threading
import time

ROLE = os.environ.get("ROLE", "shop")
counts = {"requests": 0, "checkout_errors": 0, "slow_requests": 0}
lock = threading.Lock()


def log(level, msg):
    now = datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="seconds")
    print(f"{now} {level} {msg}", flush=True)


def traffic():
    i = 0
    while True:
        i += 1
        with lock:
            counts["requests"] += 1
        log("INFO", f"GET /api/{'cart' if ROLE == 'shop' else 'search'} 200 12ms")
        if ROLE == "shop" and i % 3 == 0:
            with lock:
                counts["checkout_errors"] += 1
            log("ERROR", f"checkout failed: payment-gateway 192.0.2.12:8443 connection refused (order={i}, retries=3)")
        if ROLE == "search" and i % 4 == 0:
            with lock:
                counts["slow_requests"] += 1
            log("WARN", "GET /api/search took 4870ms: db pool exhausted (20/20 in use)")
        time.sleep(5)


class Metrics(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        with lock:
            c = dict(counts)
        body = (
            "# TYPE demo_requests_total counter\n"
            f"demo_requests_total {c['requests']}\n"
            "# TYPE demo_checkout_errors_total counter\n"
            f"demo_checkout_errors_total {c['checkout_errors']}\n"
            "# TYPE demo_slow_requests_total counter\n"
            f"demo_slow_requests_total {c['slow_requests']}\n"
        ).encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/plain; version=0.0.4")
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


threading.Thread(target=traffic, daemon=True).start()
http.server.ThreadingHTTPServer(("", 8000), Metrics).serve_forever()
