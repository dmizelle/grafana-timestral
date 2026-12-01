"""Provisions the service account the Timestral plugin backend needs.

Creates a Grafana service account and token, then patches the demo Timestral
datasource with the token so backend queries can reach /api/ds/query.
Idempotent: safe to re-run on every `docker compose up`. The demo Grafana runs
with anonymous Admin access, so no credentials are used here.
"""

import json
import os
import sys
import time
import urllib.request

GRAFANA_URL = os.environ.get("GRAFANA_URL", "http://grafana:3000")
DATASOURCE_UID = os.environ.get("TIMESTRAL_DATASOURCE_UID", "timestral")
SA_NAME = "timestral-plugin"
TOKEN_NAME = "grafana-timestral-demo"


def call(method, path, body=None):
    req = urllib.request.Request(
        GRAFANA_URL + path,
        data=json.dumps(body).encode() if body is not None else None,
        method=method,
        headers={"Content-Type": "application/json"},
    )
    with urllib.request.urlopen(req) as res:
        return res.status, json.loads(res.read() or b"null")


def main():
    for _ in range(60):
        try:
            call("GET", "/api/health")
            break
        except OSError:
            time.sleep(2)
    else:
        sys.exit("Grafana did not become healthy")

    accounts = call("GET", f"/api/serviceaccounts/search?query={SA_NAME}")[1]
    account = next(
        (a for a in accounts.get("serviceAccounts", []) if a["name"] == SA_NAME), None
    )
    if account is None:
        account = call(
            "POST",
            "/api/serviceaccounts",
            {"name": SA_NAME, "role": "Viewer", "isDisabled": False},
        )[1]
    sa_id = account["id"]

    # A token secret cannot be read back, so replace the demo token on each run.
    for token in call("GET", f"/api/serviceaccounts/{sa_id}/tokens")[1]:
        if token["name"] == TOKEN_NAME:
            call("DELETE", f"/api/serviceaccounts/{sa_id}/tokens/{token['id']}")
    token = call(
        "POST",
        f"/api/serviceaccounts/{sa_id}/tokens",
        {"name": TOKEN_NAME, "secondsToLive": None},
    )[1]

    datasource = call("GET", f"/api/datasources/uid/{DATASOURCE_UID}")[1]
    datasource.setdefault("secureJsonData", {})["grafanaSaToken"] = token["key"]
    call("PUT", f"/api/datasources/uid/{DATASOURCE_UID}", datasource)
    print("Timestral datasource is ready for backend queries.")


if __name__ == "__main__":
    main()
