import contextlib
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import signal
import subprocess
import sys
import time
from urllib.error import HTTPError
from urllib.request import HTTPRedirectHandler, Request, build_opener


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


opener = build_opener(NoRedirect)
api_root = "https://api.cloudflare.com/client/v4"
coordinator = Path(__file__).resolve().parents[1] / "coordinator"
dns_label = re.compile(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?")
owner_binding = "CI_WORKER_OWNER"


def required(key, pattern=None):
    value = os.environ.get(key, "")
    if not value or (pattern and not re.fullmatch(pattern, value)):
        raise RuntimeError(f"Missing or invalid {key}")
    return value


def request(url, token, *, method="GET", payload=None):
    headers = {"Authorization": f"Bearer {token}", "Accept": "application/json",
               "User-Agent": "cfzt-operator-live-ci"}
    data = None
    if payload is not None:
        headers["Content-Type"] = "application/json"
        data = json.dumps(payload).encode()
    try:
        response = opener.open(Request(url, data=data, headers=headers, method=method), timeout=8)
    except HTTPError as error:
        response = error
    with response:
        try:
            body = json.loads(response.read(64 * 1024))
        except ValueError:
            body = None
        return response.code, body if isinstance(body, dict) else {}


def workers_api(account, token, path, *, method="GET", missing_ok=False):
    try:
        status, body = request(f"{api_root}/accounts/{account}/workers/{path}", token, method=method)
    except OSError:
        raise RuntimeError("Cloudflare Workers API request failed") from None
    codes = [error["code"] for error in body.get("errors") or []
             if isinstance(error, dict) and type(error.get("code")) is int]
    if missing_ok and status == 404 and set(codes).intersection({10007, 10090, 10092}):
        return None
    if status == 204 and method == "DELETE":
        return None
    if 200 <= status < 300 and body.get("success") is True:
        result = body.get("result")
        if method == "DELETE" or isinstance(result, dict):
            return result
    raise RuntimeError(f"Cloudflare Workers API {method} returned HTTP {status}, codes {codes}")


def deploy(account, name, owner, bindings):
    env = os.environ.copy()
    for key in ("CF_API_TOKEN", "WRANGLER_CI_OVERRIDE_NAME", "WRANGLER_CI_MATCH_TAG"):
        env.pop(key, None)
    env.update(CLOUDFLARE_ACCOUNT_ID=account, CLOUDFLARE_API_BASE_URL=api_root,
               WRANGLER_SEND_METRICS="false", WRANGLER_WRITE_LOGS="false")
    args = [str(coordinator / "node_modules/.bin/wrangler"), "deploy", "--config", "wrangler.toml",
            "--name", name, "--strict", "--var", f"ACCOUNT_ID:{account}",
            "--var", f"{owner_binding}:{owner}", "--secrets-file", "/dev/fd/0"]
    # Feed the secrets to Wrangler over stdin. Keep its diagnostics out of the CI log.
    with subprocess.Popen(args, cwd=coordinator, env=env, start_new_session=True,
                          stdin=subprocess.PIPE, stdout=subprocess.DEVNULL,
                          stderr=subprocess.DEVNULL) as process:
        try:
            process.communicate(json.dumps(bindings).encode(), timeout=120)
        except BaseException:
            with contextlib.suppress(ProcessLookupError):
                os.killpg(process.pid, signal.SIGKILL)
            raise
    if process.returncode:
        raise RuntimeError(f"Wrangler failed to deploy {name} (exit {process.returncode})")


def wait_ready(url, account, sites, hostname, group):
    deadline = time.monotonic() + 60
    while True:
        for site, token in sites:
            payload = {"AccountID": account, "SiteID": site, "Op": "Failover.Inspect", "Scope": {
                "Kind": "Exposure", "UID": "ci-readiness", "Hostname": hostname, "Group": group,
            }}
            try:
                status, body = request(f"{url}/v1/execute", token, method="POST", payload=payload)
            except OSError:
                failure = "network request failed"
                break
            result = body.get("Result")
            if (status != 200 or not isinstance(result, dict) or result.get("Action") != "Wait"
                    or result.get("Owner") != "" or result.get("Generation") != 0):
                failure = f"unexpected readiness response (HTTP {status})"
                break
        else:
            return
        if time.monotonic() >= deadline:
            raise RuntimeError(f"Disposable coordinator did not become ready: {failure}")
        time.sleep(3)


def setup(state_path, run_suffix, account, deploy_token):
    zone = required("CF_TEST_ZONE")
    if "." not in zone or not all(dns_label.fullmatch(part) for part in zone.split(".")):
        raise RuntimeError("CF_TEST_ZONE must be a lowercase DNS zone name")
    management_token = required("CF_API_TOKEN")
    github_env = Path(required("GITHUB_ENV"))
    if state_path.exists():
        raise RuntimeError("This run already has disposable Worker state")
    if not (coordinator / "node_modules/.bin/wrangler").is_file():
        raise RuntimeError("Install the pinned Wrangler with npm ci in coordinator first")

    nonce = secrets.token_hex(12)
    name = f"cfzt-ci-{run_suffix}-{nonce}"
    owner = secrets.token_hex(16)
    subdomain = workers_api(account, deploy_token, "subdomain").get("subdomain", "")
    if not isinstance(subdomain, str) or not dns_label.fullmatch(subdomain):
        raise RuntimeError("The Cloudflare account needs a workers.dev subdomain")

    groups = {role: f"cfzt-{role}-{run_suffix}-{nonce[:12]}"
              for role in ("failover", "evidence", "health", "switchover")}
    hosts = {role: f"{group}.{zone}" for role, group in groups.items()}
    if any(len(host) > 253 for host in hosts.values()):
        raise RuntimeError("CF_TEST_ZONE is too long for the disposable test hostnames")
    primary_id, peer_id = f"{name}-primary", f"{name}-peer"
    primary_token, peer_token = secrets.token_urlsafe(32), secrets.token_urlsafe(32)
    if os.environ.get("GITHUB_ACTIONS") == "true":
        for token in (primary_token, peer_token):
            print(f"::add-mask::{token}", flush=True)
    sites = [
        {"id": primary_id, "tokenSHA256": hashlib.sha256(primary_token.encode()).hexdigest(),
         "suffixes": [zone], "groups": list(groups.values()),
         "policyAdmin": True, "force": True, "switchover": True},
        {"id": peer_id, "tokenSHA256": hashlib.sha256(peer_token.encode()).hexdigest(),
         "suffixes": list(hosts.values()), "groups": list(groups.values()), "force": True},
    ]
    # Persist ownership before uploading so the separate cleanup step can handle partial deploys.
    if workers_api(account, deploy_token, f"services/{name}", missing_ok=True) is not None:
        raise RuntimeError(f"Disposable Worker name {name} is already in use")
    with state_path.open("x") as state:
        json.dump({"account": account, "name": name, "owner": owner}, state)
    print(f"Deploying disposable coordinator {name}", flush=True)
    deploy(account, name, owner, {"CF_API_TOKEN": management_token, "SITES_JSON": json.dumps(sites)})

    url = f"https://{name}.{subdomain}.workers.dev"
    wait_ready(url, account, ((primary_id, primary_token), (peer_id, peer_token)),
               hosts["failover"], groups["failover"])
    env = {
        "CF_COORDINATOR_URL": url,
        "CF_COORDINATOR_TOKEN": primary_token,
        "CF_COORDINATOR_SITE_ID": primary_id,
        "CF_COORDINATOR_PEER_TOKEN": peer_token,
        "CF_COORDINATOR_PEER_SITE_ID": peer_id,
        "CF_SMOKE_FAILOVER_GROUP": groups["failover"],
        "CF_SMOKE_FAILOVER_HOSTNAME": hosts["failover"],
        "CF_CI_EVIDENCE_GROUP": groups["evidence"],
        "CF_CI_HEALTH_GROUP": groups["health"],
        "CF_CI_SWITCHOVER_GROUP": groups["switchover"],
    }
    with github_env.open("a") as output:
        output.writelines(f"{key}={value}\n" for key, value in env.items())
    print(f"Disposable coordinator {name} is ready")


def cleanup(state_path, run_suffix):
    if not state_path.exists():
        return
    account = required("CF_ACCOUNT_ID", r"[0-9a-f]{32}")
    token = required("CLOUDFLARE_API_TOKEN")
    state = json.loads(state_path.read_text())
    if not isinstance(state, dict):
        raise RuntimeError("Invalid disposable Worker ownership state")
    name, owner = state.get("name", ""), state.get("owner", "")
    if (state.get("account") != account or not isinstance(name, str) or not isinstance(owner, str)
            or not re.fullmatch(rf"cfzt-ci-{run_suffix}-[0-9a-f]{{24}}", name)
            or not re.fullmatch(r"[0-9a-f]{32}", owner)):
        raise RuntimeError("Invalid disposable Worker ownership state")

    service = f"services/{name}"
    for attempt in range(4):
        try:
            if workers_api(account, token, service, missing_ok=True) is not None:
                settings = workers_api(account, token, f"scripts/{name}/settings")
                bindings = settings.get("bindings", [])
                if not isinstance(bindings, list) or not any(
                    binding.get("name") == owner_binding and binding.get("type") == "plain_text"
                    and binding.get("text") == owner for binding in bindings if isinstance(binding, dict)
                ):
                    raise RuntimeError(f"Cannot verify ownership of disposable Worker {name}")
                workers_api(account, token, f"{service}?force=false", method="DELETE", missing_ok=True)
                print(f"Deleted disposable coordinator {name}")
                break
        except RuntimeError:
            if attempt == 3:
                raise
        # A failed upload can take time to become visible to the management API.
        if attempt < 3:
            time.sleep(3)
    state_path.unlink()


def main():
    if len(sys.argv) != 2 or sys.argv[1] not in {"setup", "cleanup"}:
        raise RuntimeError("Usage: bash hack/live-ci-worker.sh {setup|cleanup}")
    run_id = required("GITHUB_RUN_ID", r"[0-9]{1,20}")
    attempt = required("GITHUB_RUN_ATTEMPT", r"[0-9]{1,6}")
    run_suffix = f"{run_id}-{attempt}"
    state_path = Path(required("RUNNER_TEMP")) / f"cfzt-live-worker-{run_suffix}.json"
    if sys.argv[1] == "cleanup":
        cleanup(state_path, run_suffix)
    else:
        setup(state_path, run_suffix, required("CF_ACCOUNT_ID", r"[0-9a-f]{32}"),
              required("CLOUDFLARE_API_TOKEN"))


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, lambda signum, frame: sys.exit(128 + signum))
    try:
        main()
    except RuntimeError as error:
        sys.exit(str(error))
    except subprocess.TimeoutExpired:
        sys.exit("Wrangler did not finish deploying the disposable Worker before the deadline")
    except (OSError, ValueError):
        sys.exit("Failed to read or write disposable Worker state or invoke Wrangler")
