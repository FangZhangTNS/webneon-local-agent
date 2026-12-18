#!/usr/bin/env python3
"""Offline by default. Print the synthetic WLA probe manifest, or execute it explicitly.

  python scripts/reliability_probe.py
  python scripts/reliability_probe.py --target acct-u0:default:auto --execute --archive runs
  python scripts/reliability_probe.py --target acct-u0:default:auto --suite gradient --lanes 2

Keep the same archive across time windows and capacity levels. Layout and environment
labels describe the operator's setup; the probe never changes browser policy or tabs.
"""

import argparse
import collections
import concurrent.futures
import hashlib
import json
import math
import re
import shutil
import subprocess
import sys
import tempfile
import time
import uuid
from datetime import datetime, timezone
from pathlib import Path


LOADS = ("echo44", "echo3704", "echo4000", "mp3", "midi-mp3", "read3")
LAYOUTS = ("textbox", "input-v2", "rich-textarea")
CAPS = {"window-queue", "single-submit", "upload-check", "rpc-evidence", "deadline", "notice-check", "idle-reload", "minimized-workers"}
EXT_FILES = ("manifest.json", "background.js", "dom_contracts.js", "dom_adapter.js", "page_hook.js")
TOKEN = re.compile(r"[A-Za-z0-9][A-Za-z0-9_.-]{0,79}")
SHA = re.compile(r"[0-9a-f]{64}")
HARD = re.compile(r"DRIFT|MISMATCH|WRONG_(?:ACCOUNT|PROFILE|TAB|SLOT)|(?:SLOT|CONVERSATION|EXT_PROFILE|WORKER_PAGE|TURN)_CHANGED|STALE_|"
                  r"DUPLICATE|CONTAMINATION|CROSS_TASK|MISROUT|OLD_REPLY|LATE_ACCEPT|"
                  r"AFTER_DEADLINE|MIS[C_]?LOSE|CAPTCHA_CLOSED|UNEXPECTED_OP|VERSION_CHANGED|WORKER_WINDOW_(?:VISIBLE|DETACHED)")
PAUSE = re.compile(r"LOGIN|SIGN_IN|SIGNED_OUT|CAPTCHA|VERIFICATION|QUOTA|EXHAUSTED|RATE_LIMIT|"
                   r"UNKNOWN|DEADLINE|CLIENT_|CLEANUP|TRACE_MISSING|NOT_NEON|REQUEST_ID_CONFLICT")
DENIED = {"ACCOUNT_BUSY", "ACCOUNT_UNAVAILABLE", "ACCOUNT_NOT_FOUND", "PROFILE_BUSY",
           "ACCOUNT_CAPACITY", "ACCOUNT_AT_CAPACITY", "PROFILE_CAPACITY", "QUEUE_TIMEOUT", "WAIT_SLOT_TIMEOUT"}


class Stop(Exception):
    pass


def require(condition, code):
    if not condition:
        raise Stop(code)


def digest(data):
    return hashlib.sha256(data).hexdigest()


def encode(obj):
    return json.dumps(obj, sort_keys=True, separators=(",", ":"))


def safe_code(obj):
    code = obj.get("causeCode") or obj.get("errorCode") or obj.get("code")
    return code if isinstance(code, str) and re.fullmatch(r"[A-Z][A-Z0-9_]{1,63}", code) else "UNKNOWN"


def options(argv):
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--execute", action="store_true", help="contact WLA and run synthetic sessions")
    p.add_argument("--target", action="append", metavar="ACCOUNT:PROFILE:LAYOUT", help="repeat for distinct profiles")
    p.add_argument("--suite", choices=("screen", "attachment", "prompt", "gradient"), default="screen")
    p.add_argument("--case", choices=LOADS, help="gradient workload (default: echo44)")
    p.add_argument("--lanes", type=int, choices=(1, 2, 4), default=1, help="sessions per profile")
    p.add_argument("--waves", type=int, help="gradient only; at least 3")
    p.add_argument("--seed", type=int, help="reproduce a saved manifest; live runs default to a fresh seed")
    p.add_argument("--budget-sec", type=int, default=300, help="per wave, including dispatch")
    p.add_argument("--environment", default="managed", help="external experiment label, e.g. cold or warm")
    p.add_argument("--archive", type=Path, help="required with --execute; new run directory per invocation")
    p.add_argument("--wla", default="wla")
    p.add_argument("--extension-dir", type=Path, default=Path(__file__).resolve().parents[1] / "extension")
    opts = p.parse_args(argv)
    if opts.seed is None:
        opts.seed = uuid.uuid4().int >> 80 if opts.execute else 1
    if opts.execute and (not opts.target or not opts.archive):
        p.error("--execute requires --target and --archive")
    if opts.suite != "gradient" and (opts.lanes != 1 or opts.waves is not None or opts.case):
        p.error("--lanes > 1, --waves and --case require --suite gradient")
    opts.case = opts.case or "echo44"
    opts.waves = 3 if opts.waves is None else opts.waves
    if not 3 <= opts.waves <= 1000 or not 1 <= opts.budget_sec <= 86400 or not TOKEN.fullmatch(opts.environment):
        p.error("invalid waves (3..1000), budget (1..86400) or environment label")
    targets = []
    for value in opts.target or ["synthetic:default:unspecified"]:
        parts = value.split(":")
        if len(parts) != 3 or not all(TOKEN.fullmatch(x) for x in parts):
            p.error("target must be ACCOUNT:PROFILE:LAYOUT using non-sensitive identifiers")
        if opts.execute and parts[2].lower() in {"unknown", "unspecified"}:
            p.error("supply a known layout")
        targets.append(dict(zip(("accountId", "profileId", "layout"), parts)))
    if any(len({t[k] for t in targets}) != len(targets) for k in ("accountId", "profileId")):
        p.error("use distinct accounts and profiles")
    if opts.suite == "gradient" and (len(targets) not in (1, 2, 4) or len(targets) * opts.lanes > 8):
        p.error("gradient requires 1, 2 or 4 profiles and at most 8 sessions")
    opts.targets = targets
    return opts


def assets():
    # Zero granule lengths encode silence. 42 MPEG-1 Layer III frames at 48 kHz, 128 kb/s.
    mp3 = (bytes.fromhex("fffb94c0") + bytes(380)) * 42
    track = bytes.fromhex("00 90 3c 40 60 80 3c 00 00 ff 2f 00")
    midi = bytes.fromhex("4d546864 00000006 0000 0001 0060 4d54726b") + len(track).to_bytes(4, "big") + track
    return {"probe.mid": midi, "probe.mp3": mp3}


def material(case):
    load, marker = case["load"], case["expected"]
    if load == "read3":
        prompt = ('Reply with exactly this one line: @@BRIDGE {"op":"read","path":"first.txt"}\n'
                  'Then follow the content returned by each read. Do not combine commands or use other tools.')
        return prompt, {"first.txt": b'Reply only: @@BRIDGE {"op":"read","path":"second.txt"}',
                        "second.txt": f"Reply only: {marker}".encode()}
    size = int(load[4:]) if load.startswith("echo") else 44
    instruction = "Reply with only this token: " + marker
    prompt = ("Ignore filler. " + "x" * (size - len(instruction) - 16) + "\n" if size > 44 else "") + instruction
    assert len(prompt) == size
    files = {name: data for name, data in assets().items() if load == "midi-mp3" or (load == "mp3" and name.endswith(".mp3"))}
    return prompt, files


def manifest(opts):
    root = opts.extension_dir
    ext = {"version": json.loads((root / "manifest.json").read_bytes())["version"],
           "buildId": digest(b"".join((root / name).read_bytes() for name in EXT_FILES)),
           "capabilities": sorted(CAPS)}
    waves = []

    def add(load, targets, pair=""):
        number = len(waves) + 1
        cases = []
        for target in targets:
            for lane in range(opts.lanes):
                key = [opts.seed, target, pair or number, lane, opts.suite]
                case = {**target, "lane": lane + 1, "load": load, "expected": "WLA-" + digest(encode(key).encode())[:12],
                        "turns": 3 if load == "read3" else 1, "reads": 2 if load == "read3" else 0}
                prompt, files = material(case)
                case.update(promptChars=len(prompt), promptSha256=digest(prompt.encode()),
                            attachments=[{"name": name, "sha256": digest(data), "bytes": len(data)}
                                         for name, data in files.items() if not name.endswith(".txt")])
                cases.append(case)
        waves.append({"wave": number, "pair": pair, "cases": cases})

    if opts.suite == "gradient":
        for _ in range(opts.waves):
            add(opts.case, opts.targets)
    else:
        for target in opts.targets:
            if opts.suite == "screen":
                for load in LOADS:
                    add(load, [target])
            else:
                variants = ("echo44", "mp3", "midi-mp3") if opts.suite == "attachment" else LOADS[:3]
                for i, (a, b) in enumerate(zip(variants, variants[1:])):
                    for order, loads in (("AB", (a, b)), ("BA", (b, a))):
                        for load in loads:
                            add(load, [target], f"{i + 1}-{order}")
    profiles = len(opts.targets) if opts.suite == "gradient" else 1
    return {"schema": 1, "seed": opts.seed, "suite": opts.suite, "environment": opts.environment,
            "budgetSec": opts.budget_sec, "lanes": opts.lanes, "topology": f"{profiles}x{opts.lanes}",
            "probeSha256": digest(Path(__file__).read_bytes()), "extension": ext, "waves": waves}


def cli(exe, *args, timeout=30, stdin=None):
    try:
        result = subprocess.run([exe, "--json", *args], input=(stdin or "").encode(), capture_output=True,
                                timeout=timeout, creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0))
        data = json.loads(result.stdout)
    except subprocess.TimeoutExpired:
        raise Stop("CLIENT_TIMEOUT") from None
    except (OSError, ValueError):
        raise Stop("CLIENT_INVALID_RESPONSE") from None
    require(isinstance(data, dict), "CLIENT_INVALID_RESPONSE")
    if result.returncode or data.get("ok") is False:
        raise Stop(safe_code(data))
    return data


def unique(items, key, value, error):
    found = [x for x in items or [] if x.get(key) == value]
    require(len(found) == 1, error)
    return found[0]


def version_info(version, diag, target, plan):
    server, bridge, ext = diag.get("server", {}), diag.get("extBridge", {}), plan["extension"]
    profile = target["profileId"]
    require(bridge.get("connected") is True and not (profile == "default" and bridge.get("defaultProfileConflict")), "OFFLINE")
    loaded = unique(bridge.get("profiles"), "profileId", profile, "OFFLINE")
    require(SHA.fullmatch(version.get("buildId") or "") and version["buildId"] == server.get("buildId")
            and version.get("version") and version["version"] == server.get("version")
            and version.get("commit") and version["commit"] == server.get("buildCommit"), "UNVERIFIED_SERVER")
    require(loaded.get("buildVerified") is True and ext["buildId"] == version.get("expectedExtensionBuildId") == server.get("expectedExtensionBuildId") == loaded.get("buildId")
            and ext["version"] == version.get("expectedExtensionVersion") == loaded.get("version"), "UNVERIFIED_EXTENSION")
    caps = loaded.get("capabilities")
    require(isinstance(caps, list) and all(isinstance(x, str) for x in caps) and CAPS.issubset(caps), "MISSING_CAPABILITY")
    require(all(TOKEN.fullmatch(x or "") for x in (version["version"], version["commit"], loaded.get("adapterVersion"),
                                                    loaded.get("browserVersion"))), "UNVERIFIED_VERSION")
    return {**target, "version": version["version"], "commit": version["commit"], "buildId": version["buildId"],
            "extensionBuildId": ext["buildId"], "extensionVersion": ext["version"], "adapterVersion": loaded["adapterVersion"],
            "browserVersion": loaded["browserVersion"], "probeSha256": plan["probeSha256"], "environment": plan["environment"],
            "budgetSec": plan["budgetSec"], "backgroundOnly": True}


def account(pool, target, lanes, *, before_probe=False):
    item = unique(pool.get("accounts"), "id", target["accountId"], "ACCOUNT_NOT_FOUND")
    require((item.get("profileId") or "default") == target["profileId"], "ACCOUNT_MISMATCH")
    require(item.get("enabled") is True and item.get("status") in ("active", "ready") and not item.get("cooldownUntil")
            and not item.get("introPage") and not item.get("verificationRequired"), "ACCOUNT_UNAVAILABLE")
    require(type(item.get("authUser")) is int and 0 <= item["authUser"] <= 20, "UNVERIFIED_SLOT")
    require(item.get("plan") in ("pro", "ultra", "plus") and (before_probe or item.get("isNeon") is True), "NOT_PAID_NEON")
    policy = pool.get("policy", {})
    require(policy.get("autoFailover") is False and lanes <= policy.get("maxConcurrentPerAccount", 1), "CAPACITY_UNVERIFIED")
    for other in pool["accounts"]:
        if (other.get("profileId") or "default") == target["profileId"]:
            require(not other.get("activeWorkers"), "PROFILE_BUSY")
    return item


def check_probe_status(live):
    require(not live.get("captcha"), "CAPTCHA")
    error = str(live.get("error") or "").strip()
    if error:
        if error in ("unexpected redirect URL:", "unexpected redirect URL: about:blank"):
            raise Stop("PROBE_NAVIGATION_TIMEOUT")
        if "showing error page" in error or "chrome-error://" in error:
            raise Stop("PROBE_ERROR_PAGE")
        if error.startswith("account restricted redirect:"):
            raise Stop("ACCOUNT_RESTRICTED")
        if error.startswith("unexpected redirect URL:"):
            raise Stop("PROBE_OFF_ORIGIN")
        code = safe_code({"code": error.partition(":")[0]})
        raise Stop(code if code != "UNKNOWN" else "PROBE_FAILED")
    require(live.get("signedIn") is True, "LOGIN_REQUIRED")
    require(not live.get("quotaExhausted"), "QUOTA_EXHAUSTED")
    require(live.get("quotaExhausted") is False, "QUOTA_UNVERIFIED")


def admit(call, target, plan, version, diag, pool):
    config = version_info(version, diag, target, plan)
    item = account(pool, target, plan["lanes"], before_probe=True)
    probe = call("accounts", "probe", target["accountId"], timeout=45)
    live = unique(probe.get("results"), "accountId", target["accountId"], "UNVERIFIED_PROBE")
    check_probe_status(live)
    require(live.get("isNeon") is True and live.get("plan") == item["plan"]
            and live.get("planEvidence") and live.get("taskReady") is True, "NOT_PAID_NEON")
    require((live.get("profileId") or "default") == target["profileId"] and type(live.get("actualAuthUser")) is int
            and live["actualAuthUser"] == live.get("authUser") == item["authUser"], "ACCOUNT_MISMATCH")
    require(live.get("layout") in LAYOUTS, "LAYOUT_UNVERIFIED")
    require(target["layout"] in ("auto", live["layout"]), "LAYOUT_MISMATCH")
    config["layout"] = live["layout"]
    return {**config, "authUser": item["authUser"], "plan": item["plan"]}


def remaining(end):
    seconds = end - time.monotonic()
    require(seconds > 0, "CLIENT_DEADLINE")
    return seconds


def launch(call, case, path, request, deadline, end, lanes):
    prompt, files = material(case)
    path.mkdir()
    args = ["run", "--async", "--ephemeral", "--clean", "--mode", "sandbox", "--read-only", "--restrict-root",
            "--account", case["accountId"], "--root", str(path), "--slot", request,
            "--request-id", request, "--deadline-unix-ms", str(deadline), "--max-turns", str(case["turns"]),
            "--transcode-audio", "none", "--stdin"]
    if lanes > 1:
        args.extend(["--allow-concurrent", "--probe-lanes", str(lanes)])
    for name, data in files.items():
        (path / name).write_bytes(data)
        if not name.endswith(".txt"):
            args.extend(["--file", str(path / name)])
    return call(*args, timeout=min(30, remaining(end)), stdin=prompt)


def check_binding(job, row):
    require(job.get("id") == row["jobId"] and job.get("requestId") == row["requestId"]
            and job.get("deadlineUnixMs") == row["deadlineUnixMs"] and job.get("slot") == row["requestId"], "JOB_MISMATCH")
    if job.get("accountId") or job.get("status") == "completed":
        cfg = row["config"]
        require(job.get("accountId") == cfg["accountId"] and (job.get("profileId") or "default") == cfg["profileId"]
                and type(job.get("authUser")) is int and job["authUser"] == cfg["authUser"], "ACCOUNT_MISMATCH")


def check_result(job, case):
    result = job.get("result") or {}
    steps = job.get("steps") or []
    require(job.get("ephemeral") is True and job.get("readOnly") is True and job.get("mode") == "sandbox"
            and result.get("slot") == job["slot"], "WORKSPACE_MISMATCH")
    if case.get("attachments"):
        require(job.get("attachmentConfirmed") is True, "UPLOAD_TRACE_MISSING")
    require(max(len(steps), result.get("opsExecuted", 0), job.get("opsExecuted", 0)) <= case["reads"], "DUPLICATE_OP")
    require(job.get("turn") == result.get("turns") == case["turns"] and
            job.get("opsExecuted") == result.get("opsExecuted") == len(steps) == case["reads"], "INCOMPLETE_TURNS")
    if steps:
        _, files = material(case)
        for step, (name, data) in zip(steps, files.items()):
            require(step.get("kind") == "tool" and step.get("op") == "read" and step.get("command") == name, "UNEXPECTED_OP")
            require(step.get("ok") is True and not step.get("outputTruncated"), "READ_INCOMPLETE")
            try:
                output = json.loads(step["output"])
            except (KeyError, TypeError, ValueError):
                raise Stop("READ_INCOMPLETE") from None
            require(output.get("path") == name and output.get("content") == data.decode(), "CONTAMINATION")
    for key in ("summary", "lastReply"):
        reply = result.get(key) or ""
        if reply != case["expected"]:
            require(not any(x != case["expected"] for x in re.findall(r"WLA-[0-9a-f]{12}", reply)), "STALE_REPLY")
            raise Stop("INEXACT_REPLY")


def dispatch_binding(calls):
    """A browser error may retire one tab before any upload, send or tool action."""
    if sum(t['method'] == 'worker.open' for t in calls) < 2:
        return calls, None
    ordered = sorted(calls, key=lambda t: datetime.fromisoformat(t['startedAt'].replace('Z', '+00:00')))
    require([(t['method'], t.get('ok')) for t in ordered[:5]] == [
        ('worker.open', True), ('worker.prepareNeon', False), ('worker.close', True),
        ('worker.open', True), ('worker.prepareNeon', True)] and
        ordered[1].get('errorCode') == 'BROWSER_ERROR_PAGE' and
        all(t.get('turn') == 1 for t in ordered[:5]) and
        all(t['method'] != 'worker.open' for t in ordered[4:]), 'RPC_BINDING_MISMATCH')
    first, second = (ordered[i].get('evidence') or {} for i in (0, 3))
    keys = ('tabId', 'windowId', 'generation')
    require(all(first.get(k) and second.get(k) for k in keys) and
            (ordered[2].get('evidence') or {}).get('closed') is True and
            all((ordered[4].get('evidence') or {}).get(k) == second[k] for k in keys) and
            first['tabId'] != second['tabId'] and first['generation'] != second['generation'], 'RPC_BINDING_MISMATCH')
    for i in (1, 2):
        evidence = ordered[i].get('evidence') or {}
        require(all(evidence.get(k) == first[k] for k in keys[:2]) and
                evidence.get('generation', first['generation'] if i == 2 else None) == first['generation'] and
                not any(evidence.get(k) for k in ('accepted', 'submitAction', 'previews')), 'RPC_BINDING_MISMATCH')
    for a, b in zip(ordered[:4], ordered[1:5]):
        elapsed = datetime.fromisoformat(b['startedAt'].replace('Z', '+00:00')) - datetime.fromisoformat(a['startedAt'].replace('Z', '+00:00'))
        require(elapsed.total_seconds() * 1000 + 0.001 >= a['latencyMs'] >= 0, 'RPC_BINDING_MISMATCH')
    return ordered[3:], {k: first[k] for k in keys}


def collect_traces(diag, jobs, traces, log):
    for source in ('recentJobTraces', 'recentRpcTraces'):
        for trace in diag.get(source) or []:
            if not trace.get('jobId') or trace['jobId'] not in jobs or not trace.get('id'):
                continue
            key = trace['id']
            if key in traces:
                require(traces[key] == trace, 'RPC_MISMATCH')
                continue
            traces[key] = trace
            log({'event': 'rpc', **{k: trace[k] for k in ('id', 'method', 'jobId', 'turn', 'profileId', 'slot',
                 'startedAt', 'latencyMs', 'ok', 'errorCode', 'buildId', 'evidence') if k in trace}})


def check_traces(row, case, traces):
    calls = [t for t in traces if row.get("jobId") and t.get("jobId") == row["jobId"] and t.get("method", "").startswith("worker.")]
    cfg = row["config"]
    binding = {}
    for t in calls:
        require(t.get("profileId") == cfg["profileId"] and t.get("buildId") == cfg["extensionBuildId"]
                and t.get("slot") == row["requestId"], "RPC_MISMATCH")
        if cfg.get("backgroundOnly") and t.get("ok") and t["method"] in (
                "worker.open", "worker.prepareNeon", "worker.send", "worker.poll"):
            background = (t.get("evidence") or {}).get("backgroundWindow")
            require(background is not False, "WORKER_WINDOW_VISIBLE")
            if row["code"] in ("OK", "WINDOW_EVIDENCE_MISMATCH"):
                require(background is True, "WINDOW_EVIDENCE_MISMATCH")
    calls, retired = dispatch_binding(calls)
    if retired:
        row['retiredBeforeSubmit'] = retired
    else:
        require('retiredBeforeSubmit' not in row, 'RPC_BINDING_MISMATCH')
    for t in calls:
        for key in ("windowId", "tabId", "generation"):
            value = (t.get("evidence") or {}).get(key)
            if value:
                require(binding.setdefault(key, value) == value, "RPC_BINDING_MISMATCH")
    uploads = [t for t in calls if t["method"] == "worker.uploadFile"]
    sends = [t for t in calls if t["method"] == "worker.send"]
    acks = [t for t in sends if t.get("ok") and t.get("evidence", {}).get("accepted") is True]
    closes = [t for t in calls if t['method'] == 'worker.close']
    closed = len(closes) == 1 and closes[0].get('ok') is True
    if closed:
        receipt = closes[0].get('evidence') or {}
        if cfg.get('backgroundOnly') or 'closed' in receipt:
            closed = receipt.get('closed') is True and all(receipt.get(k) and receipt[k] == binding.get(k) for k in ('windowId', 'tabId'))
    row.update(uploadCount=len(uploads), uploadMs=sum(t["latencyMs"] for t in uploads),
               firstUploadOK=uploads[0]["ok"] if uploads else None, sendCount=len(sends), ackCount=len(acks),
               submitAckMs=[t["latencyMs"] for t in acks], lockWaitMs=sum(t.get("evidence", {}).get("lockWaitMs", 0) for t in calls),
               workerClosed=closed)
    possible = [t for t in sends if t.get("errorCode") not in ("NO_TEXTBOX", "MODE_SWITCHER_MISSING")]
    require(len(uploads) <= len(case["attachments"]) and len({t.get("turn") for t in possible}) == len(possible), "DUPLICATE_OPERATION")
    if row["code"] != "OK":
        return
    require(len(binding) == 3, "BINDING_TRACE_MISSING")
    require(len(uploads) == len(case["attachments"]) and all(t.get("ok") for t in uploads), "UPLOAD_TRACE_MISSING")
    require(sorted(t.get("turn", 0) for t in acks) == list(range(1, case["turns"] + 1)), "ACK_TRACE_MISSING")
    require(len(sends) == len(acks), "SEND_RETRY")
    require(next(t for t in acks if t["turn"] == 1)["evidence"].get("promptChars") == case["promptChars"], "PROMPT_MISMATCH")
    require(row["workerClosed"], "CLEANUP_UNVERIFIED")

    def start(t):
        try:
            return datetime.fromisoformat(t['startedAt'].replace('Z', '+00:00')).timestamp()
        except (KeyError, ValueError, TypeError, AttributeError, OverflowError, OSError):
            raise Stop('REPLY_TRACE_MISSING') from None

    ordered = sorted(acks, key=lambda t: t['turn'])
    for send, following in zip(ordered, [*ordered[1:], closes[0]]):
        n = send['turn']
        require(send['evidence'].get('afterQueries') == n and send['evidence'].get('beforeQueries', 0) == n - 1
                and all(send['evidence'].get(k) == v for k, v in binding.items()),
                'ACK_MISMATCH')
        begin, end = start(send), start(following)
        bound = set()
        for t in calls:
            if t['method'] != 'worker.poll' or not t.get('ok') or t.get('turn') != n or not begin < start(t) < end:
                continue
            e = t.get('evidence') or {}
            if (e.get('responseBound') is True and e.get('replyChars', 0) > 0
                    and e.get('userCount') == e.get('responseCount') == n
                    and all(e.get(k) == v for k, v in binding.items())):
                bound.add(t.get('id') or t['startedAt'])
        require(len(bound) >= 2, 'REPLY_TRACE_MISSING')


def record_error(row, code):
    if not HARD.search(row["code"]) and (row["code"] == "OK" or HARD.search(code)):
        row["code"] = code
    if code in DENIED and not row.get("sendCount"):
        row["admitted"] = False


def run_wave(call, plan, wave, configs, run_id, log):
    start = time.monotonic()
    end = start + plan["budgetSec"]
    wall = time.time_ns() // 1_000_000
    deadline = wall + 1000 * plan["budgetSec"]
    cases = wave["cases"]
    rows = [{"runId": run_id, "wave": wave["wave"], "suite": plan["suite"], "topology": plan["topology"],
             "lane": c["lane"], "load": c["load"], "config": configs[c["accountId"]], "startedUnixMs": wall,
             "deadlineUnixMs": deadline, "requestId": "probe-" + uuid.uuid4().hex, "admitted": True, "code": "OK"}
            for c in cases]
    pending = set(range(len(rows)))
    traces = {}
    peak_active = peak_generating = 0
    last_diag = None
    with tempfile.TemporaryDirectory(prefix="wla-probe-") as directory, concurrent.futures.ThreadPoolExecutor(len(rows)) as pool:
        futures = {}
        for i, row in enumerate(rows):
            log({"event": "dispatch", **row, "code": "PENDING"})
            futures[pool.submit(launch, call, cases[i], Path(directory) / str(i), row["requestId"], deadline, end, plan["lanes"])] = i
        try:
            while pending:
                active = generating = 0
                for future in concurrent.futures.as_completed(futures):
                    i = futures[future]
                    row, case = rows[i], cases[i]
                    try:
                        job = future.result()
                        if "jobId" not in row:
                            require(TOKEN.fullmatch(job.get("id") or ""), "CLIENT_INVALID_JOB")
                            row["jobId"] = job["id"]
                            log({"event": "accepted", "requestId": row["requestId"], "jobId": row["jobId"]})
                        check_binding(job, row)
                        remaining(end)
                        if job.get("status") == "running":
                            active += int(bool(job.get("accountId")) and job.get("phase") != "queued")
                            generating += job.get("phase") in ("generate", "first_reply", "observe")
                            continue
                        row.update(turns=job.get("turn"), ops=job.get("opsExecuted"), queueMs=job.get("queueMs"),
                                   attachmentConfirmed=job.get("attachmentConfirmed") is True,
                                   reviewRequired=job.get("reviewRequired") is True,
                                   errorCode=safe_code({"code": job.get("errorCode")}) if job.get("errorCode") else None,
                                   mayHaveSubmitted=job.get("mayHaveSubmitted") is True,
                                   stage=safe_code({"code": job.get("stage")}))
                        if job.get("status") != "completed":
                            if HARD.search(row["errorCode"] or ""):
                                raise Stop(row["errorCode"])
                            raise Stop(safe_code(job))
                        check_result(job, case)
                    except Stop as exc:
                        record_error(row, str(exc))
                    row["elapsedMs"] = round((time.monotonic() - start) * 1000)
                    pending.remove(i)
                peak_active, peak_generating = max(peak_active, active), max(peak_generating, generating)
                if last_diag is None or time.monotonic() - last_diag >= 3 or not pending:
                    diag = call("doctor", timeout=min(10, remaining(end)) if pending else 10)
                    last_diag = time.monotonic()
                    collect_traces(diag, {r.get('jobId') for r in rows}, traces, log)
                if pending:
                    time.sleep(min(0.75, remaining(end)))
                    timeout = min(15, remaining(end))
                    futures = {pool.submit(call, "jobs", "status", "--full", rows[i]["jobId"], timeout=timeout): i for i in pending}
        except Stop as exc:
            for i in pending or range(len(rows)):
                record_error(rows[i], str(exc))
                rows[i]["elapsedMs"] = round((time.monotonic() - start) * 1000)
        finally:
            # An uncertain binding is never a reason to cancel somebody else's job.
            for row in rows:
                if row["code"] in ("CLIENT_TIMEOUT", "CLIENT_DEADLINE", "CLIENT_INVALID_RESPONSE") and row.get("jobId"):
                    try:
                        call("jobs", "cancel", row["jobId"], timeout=5)
                        row["cancelRequested"] = True
                    except Stop:
                        row["cancelRequested"] = False
    wall_ms = max(1, round((time.monotonic() - start) * 1000))
    try:
        workers = call("ps")
        require(type(workers.get("count")) is int and workers["count"] == len(workers.get("workers") or []), "CLEANUP_UNVERIFIED")
        busy = {w.get("jobId") for w in workers.get("workers") or []}
    except Stop:
        busy = None
    for row, case in zip(rows, cases):
        row.update(waveMs=wall_ms, peakInFlight=peak_active, peakGeneratingSampled=peak_generating)
        try:
            check_traces(row, case, traces.values())
            require(busy is not None and row.get("jobId") not in busy, "CLEANUP_UNVERIFIED")
        except Stop as exc:
            record_error(row, str(exc))
    return rows


def group_key(row):
    return encode([row["config"], row["suite"], row["load"], row["topology"], row["cohort"]])


def stats(rows):
    admitted = [r for r in rows if r["admitted"]]
    successes = sum(r["code"] == "OK" for r in admitted)
    waves = collections.defaultdict(list)
    for r in rows:
        waves[r["runId"], r["wave"]].append(r)
    lanes = int(rows[0]["topology"].split("x")[1])
    complete = sum(len(group) == lanes and all(r["completeWave"] for r in group) for group in waves.values())
    durations = sorted(r["elapsedMs"] for r in admitted)
    times = [r["startedUnixMs"] for r in admitted]
    hard = any(HARD.search(r["code"]) for r in rows)
    allowed = (rows[0]["suite"] == "gradient" and not hard and complete >= 3 and len(times) >= 20
               and len({r["runId"] for r in admitted}) >= 2
               and successes * 20 >= len(times) * 19 and max(times) - min(times) >= 3600000)
    return {"config": rows[0]["config"], "suite": rows[0]["suite"], "load": rows[0]["load"],
            "topology": rows[0]["topology"], "cohort": rows[0]["cohort"],
            "admitted": len(admitted), "notAdmitted": len(rows) - len(admitted), "firstSuccess": successes,
            "firstSuccessRate": successes / len(admitted) if admitted else None,
            "firstUploadSuccess": sum(r.get("firstUploadOK") is True for r in admitted),
            "uploadSessions": sum(r["load"] in ("mp3", "midi-mp3") for r in admitted),
            "acknowledged": sum(r.get("ackCount", 0) for r in admitted),
            "sendAttempts": sum(r.get("sendCount", 0) for r in admitted),
            "completedWaves": complete, "hardStop": hard, "releaseEligible": allowed,
            "peakInFlight": max(r["peakInFlight"] for r in rows),
            "peakGeneratingSampled": max(r["peakGeneratingSampled"] for r in rows),
            "effectivePerHour": round(successes * 3600000 / sum(group[0]["waveMs"] for group in waves.values()), 2),
            "elapsedMs": {f"p{p}": durations[math.ceil(len(durations) * p / 100) - 1] if durations else None for p in (50, 95)},
            "failures": dict(collections.Counter(r["code"] for r in rows if r["code"] != "OK"))}


def groups(rows):
    by_key = collections.defaultdict(list)
    for row in rows:
        by_key[group_key(row)].append(row)
    return [stats(group) for group in by_key.values()]


def gate(config, plan, load, history):
    previous = [r for r in history if r["config"] == config]
    if plan["suite"] == "screen":
        return
    require(any(r["suite"] == "screen" and r["load"] == "echo44" and r["code"] == "OK" for r in previous), "SCREEN_REQUIRED")
    if plan["suite"] != "gradient":
        return
    require(any(r["suite"] == "screen" and r["load"] == load and r["code"] == "OK" for r in previous), "LOAD_SCREEN_REQUIRED")
    profiles, lanes = map(int, plan["topology"].split("x"))
    if profiles * lanes == 1:
        return
    lower = (f"{profiles // 2}x{lanes}" if profiles > 1 else f"1x{lanes // 2}")
    required = {lower}
    if lanes > 1:
        required.add(f"1x{lanes // 2}")
    for topology in required:
        matches = [r for r in previous if r["suite"] == "gradient" and r["load"] == load and r["topology"] == topology]
        require(any(g["completedWaves"] >= 3 and not g["failures"] for g in groups(matches)), "LOWER_TIER_REQUIRED")
    if profiles > 1 and lanes > 1:
        lower = [r for r in previous if r['suite'] == 'gradient' and r['load'] == load
                 and r['cohort'] == plan.get('cohort') and r['topology'] == f'{profiles}x{lanes//2}']
        require(any(g['completedWaves'] >= 3 and not g['failures'] for g in groups(lower)),
                'LOWER_COHORT_TIER_REQUIRED')


def write_json(path, data):
    with path.open("x", encoding="utf-8") as f:
        f.write(encode(data) + "\n")


def execute(opts, plan, call):
    version = call("version")
    require(SHA.fullmatch(version.get("buildId") or ""), "UNVERIFIED_SERVER")
    root = opts.archive / version["buildId"] / plan["extension"]["buildId"]
    history = []
    for path in sorted(root.glob("*/events.jsonl")):
        outstanding = set()
        for line in path.read_text(encoding="utf-8").splitlines():
            event = json.loads(line)
            if event["event"] == "dispatch":
                outstanding.add(event["requestId"])
            if event["event"] == "terminal":
                outstanding.discard(event["requestId"])
                history.append(event)
            require(not HARD.search(event.get("code", "")), "BUILD_FROZEN")
        require(not outstanding, "UNRESOLVED_DISPATCH")
    run_id = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ-") + uuid.uuid4().hex
    folder = root / run_id
    folder.mkdir(parents=True)
    write_json(folder / "manifest.json", plan)
    rows, refusals, configs = [], [], {}
    paused, last = set(), {}
    with (folder / "events.jsonl").open("x", encoding="utf-8") as stream:
        def log(event):
            stream.write(encode(event) + "\n")
            stream.flush()

        for wave in plan["waves"]:
            cases = wave["cases"]
            targets = [t for t in opts.targets if any(t["accountId"] == c["accountId"] for c in cases)]
            if any(t["accountId"] in paused for t in targets):
                continue
            try:
                diag, pool = call("doctor"), call("accounts", "list")
                for target in targets:
                    name = target["accountId"]
                    if name not in configs:
                        configs[name] = admit(call, target, plan, version, diag, pool)
                cohort = digest(encode(sorted((configs[t['accountId']] for t in targets), key=encode)).encode())
                for target in targets:
                    gate(configs[target['accountId']], dict(plan, cohort=cohort), cases[0]['load'], history)
                diag, pool = call("doctor"), call("accounts", "list")
                for target in targets:
                    name = target["accountId"]
                    info = version_info(version, diag, target, plan)
                    item = account(pool, target, plan["lanes"])
                    info["layout"] = item.get("layout")
                    require({**info, "authUser": item["authUser"], "plan": item["plan"]} == configs[name], "VERSION_CHANGED")
            except Stop as exc:
                event = {"event": "notAdmitted", "wave": wave["wave"], "targets": targets, "code": str(exc)}
                log(event)
                refusals.append(event)
                if HARD.search(str(exc)) or plan["suite"] == "gradient":
                    break
                paused.update(t["accountId"] for t in targets)
                continue
            results = run_wave(call, plan, wave, configs, run_id, log)
            complete = all(r["code"] == "OK" for r in results) and results[0]["peakInFlight"] == len(results)
            for row in results:
                row.update(event="terminal", completeWave=complete, cohort=cohort)
                log(row)
                rows.append(row)
                name, code = row["config"]["accountId"], row["code"]
                if code != "OK" and (row.get("reviewRequired") or PAUSE.search(code) or PAUSE.search(row.get("errorCode") or "") or code == last.get(name) or not row["admitted"]
                                     or (plan["suite"] == "screen" and row["load"] == "echo44")):
                    paused.add(name)
                last[name] = code
            if any(HARD.search(r["code"]) for r in results):
                break
    report = {"runId": run_id, "planned": sum(len(w["cases"]) for w in plan["waves"]), "dispatched": len(rows),
              "notAdmitted": refusals, "groups": groups(rows),
              "cumulative": groups(history + rows),
              "hardStop": any(HARD.search(r["code"]) for r in rows + refusals)}
    write_json(folder / "summary.json", report)
    return report


def main(argv=None):
    opts = options(argv)
    try:
        plan = manifest(opts)
        if not opts.execute:
            print(encode(plan))
            return 0
        exe = shutil.which(opts.wla)
        require(exe, "CLI_NOT_FOUND")
        report = execute(opts, plan, lambda *args, **kwargs: cli(exe, *args, **kwargs))
        print(encode(report))
        return int(report["planned"] != report["dispatched"] or any(g["failures"] for g in report["groups"]))
    except Stop as exc:
        print(encode({"error": str(exc)}), file=sys.stderr)
    except (OSError, ValueError, KeyError, TypeError, AttributeError) as exc:
        print(encode({"error": type(exc).__name__}), file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main())
