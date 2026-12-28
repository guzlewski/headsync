#!/usr/bin/env python3
"""Fake Authentik and Headscale APIs for tests/smoke.sh.

Usage: fake_api.py STATE_DIR

Listens on two free ports on 127.0.0.1, one per API, and writes them to STATE_DIR/ports: Authentik's, then
Headscale's. Each answers 404 to requests for the other API, and repeats a wrong token in its answer.
Serves the policy in STATE_DIR/policy and saves every policy written to it there, counting writes in
STATE_DIR/writes. Appends the ID of every node it expires to STATE_DIR/expired, and of every pre-auth
key to STATE_DIR/expired_keys.
"""
import json
import pathlib
import re
import sys
import threading
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlsplit

AUTHENTIK_TOKEN = "authentik-token"
HEADSCALE_KEY = "headscale-key"
ISSUER = "https://sso.test"
GROUPS = {
    "headscale-ops": ["carol", "frank"],
    "headscale-admins": ["alice", "erin"],
    "headscale-dev": ["bob"],
    "headscale": ["alice", "carol", "erin"],
    "vpn-admins": ["carol"],
}
# Each user's number in Authentik, and whether they're active
MEMBERS = {"alice": (1, True), "bob": (2, True), "carol": (3, True), "erin": (4, False), "frank": (5, True)}


def user(name, provider="oidc"):
    provider_id = f"{ISSUER}/{name}-uid" if provider == "oidc" else ""
    return {"name": name, "email": f"{name}@example.com", "provider": provider, "providerId": provider_id}


def node(node_id, name, owner, tags=()):
    return {"id": str(node_id), "givenName": name, "expiry": None, "tags": list(tags), "user": owner}


NODES = [
    node(1, "alice-laptop", user("alice")),
    node(2, "bob-phone", user("bob")),
    node(3, "router", user("tagged-devices", provider=""), tags=["tag:router"]),
    node(4, "dave-server", user("dave", provider="")),
    node(5, "orphan", None),
]

USERS = [user("alice"), user("bob"), user("carol"), user("dave", provider="")]


def key(key_id, owner, tags=()):
    return {"id": str(key_id), "user": owner, "reusable": True, "used": False, "expiration": None, "aclTags": list(tags)}


KEYS = [
    key(1, user("bob")),
    key(2, user("alice")),
    key(3, user("bob"), tags=["tag:router"]),
    key(4, user("dave", provider="")),
    key(5, None, tags=["tag:router"]),
    key(6, None),
]

state = pathlib.Path(sys.argv[1])


def group(name, with_users):
    users = []
    for username in GROUPS[name]:
        pk, is_active = MEMBERS[username]
        users.append({"pk": pk, "username": username, "is_active": is_active, "uid": f"{username}-uid", "email": f"{username}@example.com"})
    return {"pk": f"pk-{name}", "name": name, "parents": [], "children": [], "users": [u["pk"] for u in users], "users_obj": users if with_users else None}


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        url = urlsplit(self.path)
        query = {k: v[0] for k, v in parse_qs(url.query).items()}
        if self.refused():
            return
        with_users = query.get("include_users") == "true"
        single = re.fullmatch(r"/api/v3/core/groups/pk-([^/]+)/", url.path)
        if url.path == "/api/v3/core/groups/":
            self.page([group(name, with_users) for name in GROUPS])
        elif single and single[1] in GROUPS:
            self.reply(200, group(single[1], with_users))
        elif url.path == "/api/v1/node":
            self.reply(200, {"nodes": NODES})
        elif url.path == "/api/v1/preauthkey":
            self.reply(200, {"preAuthKeys": KEYS})
        elif url.path == "/api/v1/user":
            self.reply(200, {"users": USERS})
        elif url.path == "/api/v1/policy":
            self.reply(200, {"policy": (state / "policy").read_text()})
        else:
            self.reply(404, {"error": "not found"})

    def do_POST(self):
        if self.refused():
            return
        now = datetime.now(timezone.utc).isoformat()
        if self.path == "/api/v1/preauthkey/expire":
            key_id = json.loads(self.rfile.read(int(self.headers["Content-Length"])))["id"]
            keys = [k for k in KEYS if k["id"] == key_id]
            if not keys:
                return self.reply(404, {"error": "not found"})
            keys[0]["expiration"] = now
            with open(state / "expired_keys", "a") as expired:
                expired.write(key_id + "\n")
            return self.reply(200, {})
        expire = re.fullmatch(r"/api/v1/node/(\d+)/expire", self.path)
        nodes = [n for n in NODES if expire and n["id"] == expire[1]]
        if not nodes:
            return self.reply(404, {"error": "not found"})
        nodes[0]["expiry"] = now
        with open(state / "expired", "a") as expired:
            expired.write(nodes[0]["id"] + "\n")
        self.reply(200, {"node": nodes[0]})

    def do_PUT(self):
        if self.refused():
            return
        if self.path != "/api/v1/policy":
            return self.reply(404, {"error": "not found"})
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        (state / "policy").write_text(body["policy"])
        writes = state / "writes"
        writes.write_text(str(int(writes.read_text()) + 1 if writes.exists() else 1))
        self.reply(200, body)

    def refused(self):
        if not self.path.startswith(self.prefix):
            self.reply(404, {"error": "not found"})
        elif self.headers.get("Authorization") != f"Bearer {self.token}":
            self.reply(401, {"error": f"unauthorized: {self.headers.get('Authorization')}"})
        else:
            return False
        return True

    def page(self, results):
        self.reply(200, {"results": results, "pagination": {"next": 0, "count": len(results)}})

    def reply(self, status, body):
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *args):
        pass


class Authentik(Handler):
    prefix, token = "/api/v3/", AUTHENTIK_TOKEN


class Headscale(Handler):
    prefix, token = "/api/v1/", HEADSCALE_KEY


authentik = ThreadingHTTPServer(("127.0.0.1", 0), Authentik)
headscale = ThreadingHTTPServer(("127.0.0.1", 0), Headscale)
(state / "ports").write_text(f"{authentik.server_port} {headscale.server_port}\n")
threading.Thread(target=authentik.serve_forever, daemon=True).start()
headscale.serve_forever()
