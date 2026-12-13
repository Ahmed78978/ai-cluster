"""Keep an owned AI Cluster relay and Cloudflare Quick Tunnel reachable."""

import argparse
import contextlib
import json
import os
from pathlib import Path
import queue
import random
import re
import socket
import subprocess
import sys
import threading
import time
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener


RELAY_HOST = "127.0.0.1"
RELAY_PORT = 7445
RELAY_HTTP = f"http://{RELAY_HOST}:{RELAY_PORT}"
PROBE_PATH = "/v1/worker/relay-probe"
PROBE_REPLY = b"invalid relay credentials\n"
UPDATE_PATH = "/_aicluster/origin"
USER_AGENT = "AI-Cluster-Relay/0.1.5"
REFRESH_INTERVAL = 240
LABEL = r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?"
WORKER_HOST = re.compile(rf"{LABEL}\.{LABEL}\.workers\.dev\Z")
QUICK_URL = re.compile(rf"https://{LABEL}\.trycloudflare\.com\Z")
ANNOUNCEMENT = re.compile(rf"(?:^|[\s|])(https://{LABEL}\.trycloudflare\.com)(?=$|[\s|])")


class RetrySession(Exception):
    """Restart the owned tunnel without changing any other tunnel."""


class InvalidConfiguration(Exception):
    """Operator action is required before attempting the update again."""


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


LOCAL_HTTP = build_opener(ProxyHandler({}), NoRedirect)
REMOTE_HTTP = build_opener(NoRedirect)


def worker_origin(value):
    try:
        url = urlsplit(value)
    except ValueError as exc:
        raise InvalidConfiguration("invalid workers.dev URL") from exc
    if not (
        url.scheme == "https" and WORKER_HOST.fullmatch(url.netloc)
        and url.path in ("", "/") and not url.query and not url.fragment
        and "?" not in value and "#" not in value
    ):
        raise InvalidConfiguration("provide the bare HTTPS status URL on workers.dev")
    return f"https://{url.netloc}"


def announce_origin(line):
    match = ANNOUNCEMENT.search(line)
    return match.group(1) if match else None


def read_credentials(relay_file, origin_file):
    try:
        if relay_file.samefile(origin_file):
            raise InvalidConfiguration("relay and Worker origin keys require separate files")
        relay = relay_file.read_text(encoding="ascii").strip()
        update = origin_file.read_text(encoding="ascii").strip()
    except (OSError, UnicodeError) as exc:
        raise InvalidConfiguration("unable to read the private credential files as ASCII") from exc
    if not relay or not relay.isprintable() or any(c.isspace() for c in relay):
        raise InvalidConfiguration("relay token file does not contain one valid token")
    if not re.fullmatch(r"[0-9a-f]{64}", update) or update == relay:
        raise InvalidConfiguration("Worker origin key must be a distinct 64-character lowercase hex secret")
    return update


def ensure_port_available():
    try:
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as listener:
            if hasattr(socket, "SO_EXCLUSIVEADDRUSE"):
                listener.setsockopt(socket.SOL_SOCKET, socket.SO_EXCLUSIVEADDRUSE, 1)
            listener.bind((RELAY_HOST, RELAY_PORT))
    except OSError as exc:
        raise InvalidConfiguration("local relay port 7445 is already in use or unavailable") from exc


def child_process(arguments, *, capture=False, env=None):
    return subprocess.Popen(
        arguments,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE if capture else subprocess.DEVNULL,
        stderr=subprocess.STDOUT if capture else subprocess.DEVNULL,
        encoding="utf-8" if capture else None,
        errors="replace" if capture else None,
        creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0),
        env=env,
    )


def stop_child(child):
    try:
        if child.poll() is None:
            child.terminate()
        try:
            child.wait(timeout=5)
        except subprocess.TimeoutExpired:
            if child.poll() is None:
                child.kill()
            child.wait(timeout=5)
    finally:
        if child.stdout is not None:
            child.stdout.close()


def capture_announcement(child):
    messages = queue.Queue(maxsize=1)

    def read_lines():
        try:
            found = False
            for line in child.stdout:
                origin = announce_origin(line)
                if origin and not found:
                    messages.put_nowait(origin)
                    found = True
        except (OSError, ValueError):
            pass

    threading.Thread(target=read_lines, daemon=True, name="quick-tunnel-output").start()
    return messages


def wait_announcement(child, messages, timeout=45):
    deadline = time.monotonic() + timeout
    while child.poll() is None and time.monotonic() < deadline:
        try:
            return messages.get(timeout=min(0.25, max(0, deadline - time.monotonic())))
        except queue.Empty:
            continue
    raise RetrySession("the owned Quick Tunnel did not announce an origin")


def probe_unauthorized(opener, origin):
    return unauthorized_probe_status(opener, origin) == "relay authentication confirmed"


def unauthorized_probe_status(opener, origin):
    try:
        with opener.open(Request(origin + PROBE_PATH, headers={"User-Agent": USER_AGENT}, method="GET"), timeout=5) as response:
            return f"HTTP {response.status}"
    except HTTPError as exc:
        with exc:
            try:
                if exc.code == 401 and exc.read(len(PROBE_REPLY) + 1) == PROBE_REPLY:
                    return "relay authentication confirmed"
                return f"HTTP {exc.code}"
            except (TimeoutError, OSError):
                return "response could not be read"
    except (URLError, TimeoutError, OSError):
        return "network request failed"


def wait_probe(opener, origin, child, timeout):
    deadline = time.monotonic() + timeout
    status = "no response"
    while child.poll() is None and time.monotonic() < deadline:
        status = unauthorized_probe_status(opener, origin)
        if status == "relay authentication confirmed" and child.poll() is None:
            return
        time.sleep(0.5)
    scope = "local relay" if origin == RELAY_HTTP else "public Quick Tunnel"
    raise RetrySession(f"{scope} failed the relay authentication probe ({status})")


def publish(opener, endpoint, update_key, origin):
    if not QUICK_URL.fullmatch(origin):
        raise InvalidConfiguration("refusing to publish an invalid Quick Tunnel origin")
    request = Request(
        endpoint + UPDATE_PATH,
        data=json.dumps({"origin": origin}).encode("ascii"),
        headers={
            "Authorization": "Bearer " + update_key,
            "Content-Type": "application/json",
            "User-Agent": USER_AGENT,
        },
        method="PUT",
    )
    try:
        with opener.open(request, timeout=8) as reply:
            if reply.status != 204:
                raise InvalidConfiguration(f"Worker returned unexpected HTTP {reply.status}")
    except HTTPError as exc:
        with exc:
            if exc.code in (408, 425, 429) or 500 <= exc.code < 600:
                return False
            raise InvalidConfiguration(f"Worker origin update rejected with HTTP {exc.code}") from None
    except (URLError, TimeoutError, OSError):
        return False
    return True


def publish_with_retry(endpoint, update_key, origin, relay, tunnel):
    for attempt in range(6):
        if relay.poll() is not None or tunnel.poll() is not None:
            raise RetrySession("an owned child exited before publishing the origin")
        if publish(REMOTE_HTTP, endpoint, update_key, origin):
            return
        if attempt < 5:
            time.sleep(min(16, 2**attempt) + random.random())
    raise RetrySession("the Worker origin update did not succeed after retries")


def supervise(args):
    endpoint = worker_origin(args.worker)
    update_key = read_credentials(args.token_file, args.origin_key_file)
    relay_args = [
        str(args.aicluster), "relay", "--listen", f"{RELAY_HOST}:{RELAY_PORT}",
        "--token-file", str(args.token_file), "--log-file",
        str(args.origin_key_file.parent / "relay-server.log"),
    ]
    tunnel_args = [
        str(args.cloudflared), "tunnel", "--config", "", "--no-autoupdate",
        "--protocol", "http2", "--edge-ip-version", "4", "--url", RELAY_HTTP,
        "--logfile", str(args.origin_key_file.parent / "cloudflare-relay-connector.log"),
    ]
    tunnel_env = {
        name: value for name, value in os.environ.items()
        if not name.upper().startswith(("TUNNEL_", "CLOUDFLARED_"))
    }
    relay = None
    retry_delay = 1
    try:
        while True:
            tunnel = None
            try:
                if relay is None or relay.poll() is not None:
                    if relay is not None:
                        stop_child(relay)
                    ensure_port_available()
                    relay = child_process(relay_args)
                    try:
                        wait_probe(LOCAL_HTTP, RELAY_HTTP, relay, timeout=12)
                    except RetrySession:
                        stop_child(relay)
                        relay = None
                        raise
                tunnel = child_process(tunnel_args, capture=True, env=tunnel_env)
                origin = wait_announcement(tunnel, capture_announcement(tunnel))
                wait_probe(REMOTE_HTTP, origin, tunnel, timeout=90)
                publish_with_retry(endpoint, update_key, origin, relay, tunnel)
                print("Verified the Quick Tunnel and published its origin to the Worker.", flush=True)
                refresh = time.monotonic() + REFRESH_INTERVAL
                while relay.poll() is None and tunnel.poll() is None:
                    if time.monotonic() >= refresh:
                        if not probe_unauthorized(REMOTE_HTTP, origin):
                            raise RetrySession("the owned Quick Tunnel stopped passing the relay health probe")
                        publish_with_retry(endpoint, update_key, origin, relay, tunnel)
                        retry_delay = 1
                        refresh = time.monotonic() + REFRESH_INTERVAL
                    time.sleep(0.5)
                raise RetrySession("an owned relay or tunnel process exited")
            except RetrySession as exc:
                print(f"{exc}; retrying in {retry_delay}s.", file=sys.stderr, flush=True)
            finally:
                if tunnel is not None:
                    stop_child(tunnel)
            time.sleep(retry_delay + random.random())
            retry_delay = min(retry_delay * 2, 60)
    finally:
        if relay is not None:
            stop_child(relay)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--aicluster", type=Path, required=True)
    parser.add_argument("--cloudflared", type=Path, required=True)
    parser.add_argument("--token-file", type=Path, required=True)
    parser.add_argument("--origin-key-file", type=Path, required=True)
    parser.add_argument("--worker", required=True, help="bare HTTPS URL of your Workers.dev relay")
    args = parser.parse_args()
    try:
        for name in ("aicluster", "cloudflared", "token_file", "origin_key_file"):
            setattr(args, name, getattr(args, name).resolve(strict=True))
        with (args.origin_key_file.parent / "relay-supervisor.log").open("a", encoding="utf-8", buffering=1) as output:
            with contextlib.redirect_stdout(output), contextlib.redirect_stderr(output):
                supervise(args)
    except KeyboardInterrupt:
        print("Owned relay and tunnel stopped.", flush=True)
        return 0
    except InvalidConfiguration as exc:
        print(exc, file=sys.stderr)
        return 1
    except (OSError, subprocess.SubprocessError):
        print("Could not start or manage an owned process or read an input file.", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
