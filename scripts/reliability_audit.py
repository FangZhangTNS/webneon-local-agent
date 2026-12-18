"""Audit synthetic runs. Only --capture-phases creates a file; no mode submits work."""

import argparse
import collections
import json
import math
import re
import subprocess
from datetime import datetime, timedelta
from pathlib import Path

import reliability_probe as probe
from reliability_probe import require


def audit_turns(row, case, calls):
    def successful(method):
        return [t for t in calls if t["method"] == method and t.get("ok")]

    def start(t):
        return datetime.fromisoformat(t["startedAt"].replace("Z", "+00:00")).timestamp()

    opened = successful("worker.open")
    require(len(opened) == 1, "OPEN_TRACE_MISSING")
    identity = opened[0]["evidence"]
    require(all(identity.get(k) for k in ("tabId", "windowId", "generation")), "BINDING_TRACE_MISSING")
    sends = sorted(successful("worker.send"), key=start)
    uploads = sorted(successful("worker.uploadFile"), key=start)
    closed = successful("worker.close")
    require(len(sends) == case["turns"] and len(closed) == 1, "INCOMPLETE_TURNS")
    if row.get('config', {}).get('backgroundOnly'):
        prepared = successful('worker.prepareNeon')
        require(len(prepared) == 1 and start(opened[0]) < start(prepared[0]) < start(sends[0]) and
                all(start(prepared[0]) < start(upload) for upload in uploads), 'PREPARE_TRACE_MISSING')
        require(closed[0].get('evidence', {}).get('closed') is True and
                all(closed[0]['evidence'].get(k) == identity[k] for k in ('tabId', 'windowId')), 'CLEANUP_UNVERIFIED')
    if case["attachments"]:
        require(row.get("attachmentConfirmed") is True and len(uploads) == len(case["attachments"]), "UPLOAD_TRACE_MISSING")
        for count, upload in enumerate(uploads, 1):
            require(upload["evidence"].get("previews") == count and start(upload) < start(sends[0]), "PREVIEW_TRACE_MISSING")
    for n, send in enumerate(sends, 1):
        ack = send["evidence"]
        require(send["turn"] == n and ack.get("accepted") and ack.get("beforeQueries", 0) == n - 1
                and ack.get("afterQueries") == n, "ACK_MISMATCH")
        # A pre-send poll carries the new turn number but still observes the preceding reply.
        end = start(sends[n] if n < len(sends) else closed[0])
        polls = [t for t in successful("worker.poll") if t.get("turn") == n and start(send) < start(t) < end]
        bound = [t for t in polls if t["evidence"].get("responseBound") and t["evidence"].get("replyChars")]
        require(len(bound) >= 2, "REPLY_TRACE_MISSING")
        for t in bound:
            e = t["evidence"]
            require(e.get("responseCount") == e.get("userCount") == n, "REPLY_MISMATCH")
    require(row.get("ops") == case["reads"] and row["turns"] == case["turns"], "UNEXPECTED_OP")
    return identity


def audit_phases(row, identity, receipt):
    require(receipt["requestId"] == row["requestId"] and receipt["jobId"] == row["jobId"] and
            receipt["status"] == "completed", "JOB_MISMATCH")
    phases = receipt["phases"]
    seq = [e["seq"] for e in phases]
    require(seq == sorted(set(seq)), "DUPLICATE_PHASE")
    opened = [e for e in phases if "generation" in e]
    replacements = [e for e in phases if e['phase'] == 'replace_before_submit']
    if row.get('retiredBeforeSubmit'):
        require(len(opened) == 2 and len(replacements) == 1 and
                opened[0]['seq'] < replacements[0]['seq'] < opened[1]['seq'] and
                all(opened[0][k] == row['retiredBeforeSubmit'][k] for k in ('generation', 'windowId', 'tabId')) and
                all(e['phase'] in ('prepare', 'opening', 'queued', 'replace_before_submit')
                    for e in phases if e['seq'] < opened[1]['seq']), 'RPC_BINDING_MISMATCH')
        opened = opened[1:]
    else:
        require(not replacements, 'RPC_BINDING_MISMATCH')
    require(len(opened) == 1 and all(opened[0][k] == identity[k] for k in ("generation", "windowId", "tabId")),
            "RPC_BINDING_MISMATCH")
    expected = []
    for turn in range(1, row["turns"] + 1):
        expected.extend((turn, name) for name in ("submit", "ack", "first_reply", "extract"))
        if turn <= row["ops"]:
            expected.extend([(turn, "tool_start"), (turn, "tool_complete")])
    watched = {"submit", "ack", "first_reply", "extract", "tool_start", "tool_complete", "tool_unknown"}
    require([(e.get("turn"), e["phase"]) for e in phases if e["phase"] in watched] == expected,
            "TURN_PHASE_MISMATCH")
    require([e.get("confirmed") for e in phases if e["phase"] == "attachments_ready"] ==
            ([row["uploadCount"]] if row["uploadCount"] else []), "UPLOAD_TRACE_MISSING")


def audit_dispatch(initial, row):
    require(initial.get("code") == "PENDING" and initial.get("event") == "dispatch" and
            all(initial.get(k) == row[k] for k in ("requestId", "config", "suite", "topology", "runId", "load",
                                                   "wave", "lane", "startedUnixMs", "deadlineUnixMs")), "DISPATCH_MISMATCH")
    require(row["deadlineUnixMs"] == row["startedUnixMs"] + row["config"]["budgetSec"] * 1000,
            "DEADLINE_MISMATCH")


def reply_wait_peak(receipts):
    """Measure overlapping ACK-to-extraction intervals, excluding gaps between turns."""
    edges = []
    for receipt in receipts:
        start = None
        for phase in receipt["phases"]:
            if phase["phase"] == "ack":
                require(start is None, "DUPLICATE_PHASE")
                start = datetime.fromisoformat(phase["timestamp"].replace("Z", "+00:00"))
            elif phase["phase"] == "extract":
                end = datetime.fromisoformat(phase["timestamp"].replace("Z", "+00:00"))
                require(start is not None and start < end, "TURN_PHASE_MISMATCH")
                edges.extend(((start, 1), (end, -1)))
                start = None
        require(start is None, "INCOMPLETE_TURNS")
    peak = active = 0
    for _, delta in sorted(edges):
        active += delta
        peak = max(peak, active)
    return peak


def audit_snapshots(rows, snapshots):
    jobs = {r["jobId"]: r for r in rows}
    require(len(jobs) == len(rows) and len({r["startedUnixMs"] for r in rows}) == 1, "RECOVERY_MISMATCH")
    start = rows[0]["startedUnixMs"]
    last = start
    completed = {}
    peak = generating = 0
    for point in snapshots:
        now, samples = point["utcMs"], point["snap"]
        require(last < now and len(samples) == len(jobs) and {s["id"] for s in samples} == jobs.keys(),
                "RECOVERY_MISMATCH")
        last = now
        active = waiting = 0
        for s in samples:
            key = s["id"]
            row = jobs[key]
            if s["status"] == "running":
                require(key not in completed and not s.get("finishedAt"), "RECOVERY_MISMATCH")
                active += s["phase"] not in (None, "queued", "cleanup", "canceling", "done")
                waiting += s["phase"] in ("generate", "first_reply", "observe")
                continue
            require(s["status"] == "completed" and not s.get("errorCode") and s.get("finishedAt") and
                    s["turn"] == row["turns"] and s["opsExecuted"] == row["ops"], "RECOVERY_MISMATCH")
            finish = datetime.fromisoformat(s["finishedAt"].replace("Z", "+00:00"))
            require(finish.tzinfo and start <= finish.timestamp()*1000 <= now < row["deadlineUnixMs"],
                    "RECOVERY_AFTER_DEADLINE")
            require(completed.setdefault(key, (now, s))[1] == s, "RECOVERY_MISMATCH")
        peak, generating = max(peak, active), max(generating, waiting)
    require(completed.keys() == jobs.keys() and peak == len(jobs), "RECOVERY_INCOMPLETE")
    duration = max(time for time, _ in completed.values()) - start
    for key, row in jobs.items():
        require(row["code"] == "OK" and row["completeWave"] and row["elapsedMs"] == completed[key][0] - start
                and row["waveMs"] == duration and row["peakInFlight"] == peak and
                row["peakGeneratingSampled"] == generating, "RECOVERY_MISMATCH")


def audit_recovery(folder, rows, receipts, traces):
    info = json.loads((folder / "recovery-check.json").read_bytes())
    group = [r for r in rows if r["wave"] == info["wave"]]
    require(group and group == [r for r in rows if r.get("recoveredFromSnapshots")] and
            info["jobIds"] == {r["requestId"]: r["jobId"] for r in group}, "RECOVERY_MISMATCH")
    original = (folder / "events-before-recovery.jsonl").read_bytes()
    require((folder / "events.jsonl").read_bytes().startswith(original) and
            probe.digest(original) == info["sha256"]["events.jsonl"], "RECOVERY_MISMATCH")
    files = [folder / "manifest.json", folder / "recovery-snapshots.json", *folder.glob("recovery-rpc-*.json")]
    require(all(probe.digest(f.read_bytes()) == info["sha256"].get(f.name) for f in files), "RECOVERY_MISMATCH")
    audit_snapshots(group, json.loads(files[1].read_bytes()))
    recorded = {t["id"]: t for r in group for t in traces[r["jobId"]]}
    seen = set()
    for f in files[2:]:
        for t in json.loads(f.read_bytes()):
            require(recorded.get(t["id"]) == dict(t, event="rpc"), "RECOVERY_MISMATCH")
            seen.add(t["id"])
    for line in original.splitlines():
        t = json.loads(line)
        if t["event"] == "rpc" and t["jobId"] in info["jobIds"].values():
            seen.add(t["id"])
    require(seen == recorded.keys() and len(seen) == info["rpcAfter"] and
            all(r["jobId"] in receipts for r in group), "RECOVERY_INCOMPLETE")


def audit(folder, *, phase_checks=None):
    plan = json.loads((folder / "manifest.json").read_bytes())
    report = json.loads((folder / "summary.json").read_bytes())
    require(folder.name == report["runId"] and folder.parent.name == plan["extension"]["buildId"], "BUILD_MISMATCH")
    cases = {(wave["wave"], c["accountId"], c["lane"]): c for wave in plan["waves"] for c in wave["cases"]}
    require(len(cases) == report["planned"] == sum(len(w["cases"]) for w in plan["waves"]), "MANIFEST_MISMATCH")
    for case in cases.values():
        prompt, files = probe.material(case)
        require(len(prompt) == case["promptChars"] and probe.digest(prompt.encode()) == case["promptSha256"] and
                case["attachments"] == [dict(name=k, bytes=len(v), sha256=probe.digest(v)) for k, v in files.items()
                                         if not k.endswith(".txt")], "MATERIAL_MISMATCH")
    events = [json.loads(line) for line in (folder / "events.jsonl").read_text(encoding="utf-8").splitlines()]
    rows = [t for t in events if t["event"] == "terminal"]
    dispatched = {t["requestId"]: t for t in events if t["event"] == "dispatch"}
    require(sum(t["event"] == "dispatch" for t in events) == len(dispatched) == len(rows) == report["dispatched"] and
            set(dispatched) == {t["requestId"] for t in rows}, "UNRESOLVED_DISPATCH")
    require([t for t in events if t["event"] == "notAdmitted"] == report["notAdmitted"], "ADMISSION_MISMATCH")
    jobs, traces = {}, collections.defaultdict(list)
    rpc_ids = set()
    for t in events:
        if t["event"] == "accepted":
            require(t["jobId"] not in jobs and t["requestId"] in dispatched, "DUPLICATE_JOB")
            jobs[t["jobId"]] = t["requestId"]
        if t["event"] == "rpc":
            require(t["id"] not in rpc_ids and t["jobId"] in jobs, "RPC_MISMATCH")
            rpc_ids.add(t["id"])
            traces[t["jobId"]].append(t)
    slots, starts = set(), {}
    phase_file = folder / "phase-check.json"
    receipts = {}
    if phase_checks is not None or phase_file.exists():
        checks = phase_checks if phase_checks is not None else json.loads(phase_file.read_bytes())
        receipts = {r["jobId"]: r for r in checks}
        require(len(receipts) == len(checks) and receipts.keys() == jobs.keys(), "JOB_MISMATCH")
    recovered = sum(bool(r.get("recoveredFromSnapshots")) for r in rows)
    if recovered or (folder / "recovery-check.json").exists():
        audit_recovery(folder, rows, receipts, traces)
    intervals = collections.defaultdict(list)
    for row in rows:
        audit_dispatch(dispatched[row["requestId"]], row)
        cfg = row["config"]
        case = cases.pop((row["wave"], cfg["accountId"], row["lane"]), None)
        require(case and row["load"] == case["load"] and cfg["profileId"] == case["profileId"] and
                cfg["budgetSec"] == plan["budgetSec"] and cfg["environment"] == plan["environment"] and
                cfg["probeSha256"] == plan["probeSha256"] and cfg["buildId"] == folder.parent.parent.name and
                cfg["extensionBuildId"] == folder.parent.name and row["runId"] == folder.name and
                row["suite"] == plan["suite"] and row["topology"] == plan["topology"], "MANIFEST_MISMATCH")
        require(("minimized-workers" in plan["extension"]["capabilities"]) == (cfg.get("backgroundOnly") is True),
                "WINDOW_EVIDENCE_MISMATCH")
        if not row.get("jobId"):
            require(row["code"] != "OK", "JOB_TRACE_MISSING")
            continue
        require(jobs.pop(row["jobId"], None) == row["requestId"], "JOB_MISMATCH")
        calls = traces.pop(row["jobId"], [])
        replay = dict(row)
        try:
            probe.check_traces(replay, case, calls)
        except probe.Stop as exc:
            require(str(exc) == row['code'] and probe.HARD.search(row['code']) and report['hardStop'], str(exc))
            continue
        require(replay == row, "RPC_SUMMARY_MISMATCH")
        if row["code"] == "OK":
            calls, _ = probe.dispatch_binding(calls)
            ident = audit_turns(row, case, calls)
            if receipts:
                audit_phases(row, ident, receipts[row["jobId"]])
            key = row["wave"], cfg["profileId"], ident["tabId"]
            require(key not in slots, "DUPLICATE_TAB")
            slots.add(key)
            starts[row["requestId"]] = ident
            if plan["suite"] == "gradient":
                opened, closed = (next(t for t in calls if t["ok"] and t["method"] == method)
                                  for method in ("worker.open", "worker.close"))
                ready = datetime.fromisoformat(opened["startedAt"].replace("Z", "+00:00")) + timedelta(milliseconds=opened["latencyMs"] + 1)
                intervals[row["wave"]].append((ready, datetime.fromisoformat(closed["startedAt"].replace("Z", "+00:00"))))
        elif receipts:
            receipt = receipts[row['jobId']]
            require(receipt['requestId'] == row['requestId'] and receipt['status'] in ('failed','canceled','completed')
                    and not row['completeWave'], 'TERMINAL_MISMATCH')
    hard = any(probe.HARD.search(r["code"]) or probe.HARD.search(r.get("errorCode") or "")
               for r in rows + report["notAdmitted"])
    require(not jobs and not traces and probe.groups(rows) == report["groups"] and hard == report["hardStop"],
            "SUMMARY_MISMATCH")
    result = dict(runId=folder.name, suite=plan["suite"], planned=report["planned"], dispatched=len(rows),
                  passed=len(slots), failures=dict(collections.Counter(r["code"] for r in rows if r["code"] != "OK")),
                  hardStop=report["hardStop"], notAdmitted=len(report["notAdmitted"]))
    if recovered:
        result["recoveredFromSnapshots"] = recovered
    if plan.get("workerStarts") and len(slots) == report["planned"]:
        observations = json.loads((folder / "worker-starts.json").read_bytes())
        result["controls"] = audit_controls(plan, rows, observations, starts)
    if plan["suite"] == "gradient":
        result["workerOverlapMs"] = wave_overlap(plan, rows, intervals)
        if receipts:
            result["peakAwaitingReply"] = [reply_wait_peak(receipts[r["jobId"]] for r in rows if r["wave"] == wave)
                                           for wave in sorted({r["wave"] for r in rows if r["completeWave"]})]
    return result


def wave_overlap(plan, rows, intervals):
    overlap = []
    for wave in plan["waves"]:
        group = [r for r in rows if r["wave"] == wave["wave"]]
        if not group or not all(r["completeWave"] for r in group):
            continue
        spans = intervals[wave["wave"]]
        require(len(spans) == len(group) == len(wave["cases"]), "WAVE_MISMATCH")
        duration = min(end for _, end in spans) - max(start for start, _ in spans)
        require(duration.total_seconds() > 0, "NO_WORKER_OVERLAP")
        overlap.append(round(duration.total_seconds() * 1000, 3))
    return overlap


def audit_controls(plan, rows, observations, starts):
    modes = plan["workerStarts"]
    expected = ["cold", "warm", "warm", "cold"] if plan["suite"] == "reuse" else ["cold"] * 8
    require(modes == expected and len(rows) == len(observations) == len(modes) == len(plan["waves"]), "CONTROL_MISMATCH")
    durations = collections.defaultdict(list)
    seen = set()
    for i, (wave, row, obs) in enumerate(zip(plan["waves"], rows, observations)):
        key = row["requestId"]
        require(key == obs["requestId"] and obs["mode"] == modes[i] and wave["wave"] == row["wave"] and
                all(obs[k] == starts[key][k] for k in ("windowId", "tabId", "generation")), "START_MISMATCH")
        if obs["mode"] == "cold":
            require(not obs["before"] and obs["tabId"] not in seen, "COLD_START_MISMATCH")
        else:
            prev = observations[i - 1]
            require(obs["before"] == [obs["windowId"]] == [prev["windowId"]] and prev["tabId"] == obs["tabId"]
                    and prev["generation"] != obs["generation"], "WARM_START_MISMATCH")
        seen.add(obs["tabId"])
        durations[row["load"] + ":" + modes[i]].append(row["elapsedMs"])
        if i % 2:
            other = plan["waves"][i - 1]
            a, b = other["cases"][0], wave["cases"][0]
            require(rows[i-1]["config"] == row["config"] and other["pair"] == wave["pair"] and
                    a["expected"] == b["expected"] and
                    (a["promptSha256"] == b["promptSha256"]) == (plan["suite"] != "prompt") and
                    (a["attachments"] == b["attachments"]) == (plan["suite"] != "attachment"), "CONTROL_MISMATCH")
    return {name: dict(n=len(values), p50Ms=sorted(values)[(len(values)-1)//2],
                       p95Ms=sorted(values)[math.ceil(len(values)*.95)-1]) for name, values in durations.items()}


def audit_journal(row, receipt, events):
    require(row['code'] == 'OK' and events and all(e['jobId'] == row['jobId'] and e['seq'] == i
            for i, e in enumerate(events, 1)), 'EVENT_GAP')
    require(events[0]['type'] == 'accepted' and events[0]['data']['deadlineUnixMs'] == row['deadlineUnixMs']
            and events[-1]['type'] == 'terminal' and events[-1]['data']['status'] == 'completed'
            and events[-1]['data']['cleanupStatus'] == 'completed', 'TERMINAL_MISMATCH')
    cfg = row['config']
    require([e['data'] for e in events if e['type'] == 'account'] ==
            [{k: cfg[k] for k in ('accountId', 'profileId', 'authUser')}], 'ACCOUNT_MISMATCH')
    def phase_key(e):
        return e.get('turn'), e['phase'], e['seq'], e.get('timestamp')

    expected = [phase_key(e) for e in receipt['phases']]
    actual = [phase_key(e['data']) for e in events if e['type'] in ('phase', 'terminal')]
    require(actual == expected, 'TURN_PHASE_MISMATCH')
    require([e['data'] for e in events if e['type'] == 'binding'] ==
            [{k: e[k] for k in ('tabId','windowId','generation')} for e in receipt['phases'] if 'generation' in e],
            'RPC_BINDING_MISMATCH')
    phases = [e['data'] for e in events if e['type'] == 'phase' and e['data']['phase'] == 'attachments_ready']
    require([e.get('attachmentConfirmed') for e in phases] == ([True] if row['uploadCount'] else []), 'UPLOAD_TRACE_MISSING')
    ops = [e for e in events if e['type'] == 'operation']
    steps = [e for e in events if e['type'] == 'step']
    require(len(ops) == 2*row['ops'] and len(steps) == row['ops'], 'DUPLICATE_OP')
    for turn, step in enumerate(steps, 1):
        start, finish = ops[2*turn-2:2*turn]
        op, result = start['data'], step['data']
        boundaries = [e['seq'] for e in events if e['type'] == 'phase' and e['data'].get('turn') == turn
                      and e['data']['phase'] in ('extract','tool_start','tool_complete')]
        require(len(boundaries) == 3 and boundaries[0] < start['seq'] < boundaries[1] < finish['seq'] < boundaries[2] < step['seq']
                and op['turn'] == turn and op['index'] == 1 and op['op'] == 'read' and probe.SHA.fullmatch(op['digest'])
                and op['status'] == 'started' and finish['data'] == dict(op, status='completed')
                and result['stepIndex'] == turn-1 and result['stepStatus'] == 'completed' and result['ok'] is True
                and result['op'] == 'read' and result['turn'] == turn, 'OP_RECEIPT_MISMATCH')


def phase_receipt(row, job, logs):
    probe.check_binding(job, row)
    require(job['buildId'] == row['config']['buildId'] and
            job['expectedExtensionBuildId'] == row['config']['extensionBuildId'], 'BUILD_MISMATCH')
    require(logs['id'] == job['id'] and logs['status'] == job['status'] == 'completed' and
            job['cleanupStatus'] == 'completed' and job['stage'] == 'FINISH' and not job.get('reviewRequired') and
            job['turn'] == row['turns'] and job['opsExecuted'] == row['ops'], 'TERMINAL_MISMATCH')
    phases = []
    for entry in logs['logs']:
        if entry['stream'] != 'phase':
            continue
        require(entry['jobId'] == job['id'], 'JOB_MISMATCH')
        phase = {k: entry[k] for k in ('turn', 'phase', 'seq', 'timestamp') if k in entry}
        for key, value in re.findall(r'\b(submitAckMs|uploadMs|firstReplyMs|extractMs|elapsedMs|'
                                     r'generation|tabId|windowId|confirmed|attempt)=(\d+)\b', entry.get('message', '')):
            phase[key] = int(value)
        phases.append(phase)
    bindings = [e for e in phases if 'generation' in e]
    require(bindings and all(bindings[-1].get(k) == job[k] for k in ('generation', 'tabId', 'windowId')),
            'BINDING_TRACE_MISSING')
    return dict(jobId=job['id'], requestId=job['requestId'], status=job['status'], queueMs=job.get('queueMs'), phases=phases)


def failure_receipt(row, job, events):
    """Retain failure evidence without treating a completed transport as a passed probe."""
    probe.check_binding(job, row)
    require(job['buildId'] == row['config']['buildId'] and
            job['expectedExtensionBuildId'] == row['config']['extensionBuildId'], 'BUILD_MISMATCH')
    require(events and len(events) == job['lastSeq'] and all(e['jobId'] == row['jobId'] and e['seq'] == i
            for i, e in enumerate(events, 1)), 'EVENT_GAP')
    end = events[-1]['data']
    require(row['code'] != 'OK' and not row['completeWave'] and events[0]['type'] == 'accepted' and
            events[0]['data']['deadlineUnixMs'] == row['deadlineUnixMs'] and events[-1]['type'] == 'terminal' and
            job['status'] in ('failed', 'canceled', 'completed') and end['status'] == job['status'] and
            end.get('errorCode') == job.get('errorCode') and end.get('cleanupStatus') == job.get('cleanupStatus') and
            (not row.get('errorCode') or row['errorCode'] == end.get('errorCode')), 'TERMINAL_MISMATCH')
    accounts = [e['data'] for e in events if e['type'] == 'account']
    expected = [{k: row['config'][k] for k in ('accountId','profileId','authUser')}] if job.get('accountId') else []
    require(accounts == expected, 'ACCOUNT_MISMATCH')
    phases = [{k: e['data'][k] for k in ('phase','seq','timestamp')} for e in events if e['type'] in ('phase','terminal')]
    return dict(jobId=job['id'], requestId=job['requestId'], status=job['status'], phases=phases)


def check_journals(folder, exe, *, capture=False):
    dest = folder / 'phase-check.json'
    if capture:
        require(not dest.exists(), 'PHASE_FILE_EXISTS')
    else:
        require(dest.is_file(), 'PHASE_TRACE_MISSING')
    result = audit(folder)
    require(result['dispatched'] > 0, 'EMPTY_RUN')
    receipts = {} if capture else {r['jobId']: r for r in json.loads(dest.read_bytes())}
    checks = []
    total = 0
    records = list(map(json.loads, (folder/'events.jsonl').read_bytes().splitlines()))
    for row in records:
        if row['event'] != 'terminal' or not row.get('jobId'):
            continue
        require(probe.TOKEN.fullmatch(row['requestId']), 'INVALID_REQUEST_ID')
        key = ['--request-id', row['requestId']]
        raw = subprocess.run([exe, '--contract', 'v1', '--non-interactive', 'jobs', 'logs', '--jsonl', *key],
                             capture_output=True, timeout=20)
        require(raw.returncode == 0, 'JOURNAL_UNAVAILABLE')
        events = [json.loads(line) for line in raw.stdout.splitlines()]
        if capture or row['code'] != 'OK':
            job = probe.cli(exe, '--non-interactive', 'jobs', 'get', *key)
        if row['code'] == 'OK':
            if capture:
                logs = probe.cli(exe, '--non-interactive', 'jobs', 'logs', *key)
                receipt = phase_receipt(row, job, logs)
            else:
                receipt = receipts.pop(row['jobId'])
            audit_journal(row, receipt, events)
        else:
            receipt = failure_receipt(row, job, events)
            if not capture:
                require(receipts.pop(row['jobId']) == receipt, 'TERMINAL_MISMATCH')
            if row['code'] == 'WORKER_RESET_TIMEOUT':
                from reliability_report import check_reset
                calls = [e for e in records if e['event'] == 'rpc' and e['jobId'] == row['jobId']]
                check_reset(row, receipt, calls, events)
        checks.append(receipt)
        total += len(events)
    require(not receipts, 'JOB_MISMATCH')
    if capture:
        audit(folder, phase_checks=checks)
        probe.write_json(dest, checks)
    return dict(jobs=len(checks), events=total, passed=result['passed'], failures=result['failures'], hardStop=result['hardStop'])


def support_matrix(folders):
    """Summarize completed archives without exporting account, session or machine identifiers."""
    buckets = collections.defaultdict(list)
    seen = set()
    refusals = 0
    for folder in sorted(folders):
        result = audit(folder)
        require(result['runId'] not in seen, 'DUPLICATE_RUN')
        seen.add(result['runId'])
        refusals += result['notAdmitted']
        for line in (folder / 'events.jsonl').read_text(encoding='utf-8').splitlines():
            row = json.loads(line)
            if row['event'] != 'terminal':
                continue
            cfg = row['config']
            require(all(probe.SHA.fullmatch(cfg[k]) for k in ('buildId', 'extensionBuildId', 'probeSha256'))
                    and all(re.fullmatch(r'[0-9]+(?:\.[0-9]+){2,3}', cfg[k]) for k in ('extensionVersion','browserVersion'))
                    and cfg['layout'] in probe.LAYOUTS and row['load'] in probe.LOADS
                    and row['suite'] in ('gradient','screen','attachment','prompt','reuse')
                    and re.fullmatch('[124]x[124]',row['topology']), 'UNSUPPORTED_MATRIX_DIMENSION')
            key = tuple(cfg[k] for k in ('buildId','extensionBuildId','probeSha256','extensionVersion','browserVersion','layout'))
            buckets[key + (row['suite'],row['load'],row['topology'])].append(row)
    groups = []
    for key, rows in sorted(buckets.items()):
        start = min(r['startedUnixMs'] for r in rows)
        end = max(r['startedUnixMs'] + r['waveMs'] for r in rows)
        admitted = [r for r in rows if r['admitted']]
        group = dict(zip(('buildId','extensionBuildId','probeSha256','extensionVersion','browserVersion','layout',
                          'suite','load','topology'), key))
        group.update(dispatched=len(rows), admitted=len(admitted), firstSuccess=sum(r['code']=='OK' for r in admitted),
                     profiles=len({r['config']['profileId'] for r in rows}), spanMs=end-start,
                     hardErrors=sum(bool(probe.HARD.search(r['code']) or probe.HARD.search(r.get('errorCode') or '')) for r in rows))
        groups.append(group)
    return dict(runs=len(seen), preflightRefusals=refusals, groups=groups)


def audit_ladder(rows, topology, profiles):
    """Replay admission in chronological order, without letting a later run qualify an earlier one."""
    chosen = [r for r in rows if r["config"]["profileId"] in profiles and r["suite"] == "gradient"
              and r["topology"] == topology]
    if not chosen:
        raise probe.Stop("COHORT_MISSING_OR_MIXED")
    configs = {probe.encode(r["config"]) for r in chosen}
    history = []
    batches = collections.defaultdict(list)
    for row in rows:
        if row["suite"] in ("screen", "gradient") and probe.encode(row["config"]) in configs:
            batches[row["runId"]].append(row)
    for batch in sorted(batches.values(), key=lambda group: min(r["startedUnixMs"] for r in group)):
        start = min(r["startedUnixMs"] for r in batch)
        previous = [r for r in history if r["startedUnixMs"] + r["waveMs"] <= start]
        if batch[0]["suite"] == "gradient":
            for row in {r["config"]["profileId"]: r for r in batch}.values():
                probe.gate(row["config"], row, row["load"], previous)
        history.extend(batch)


def capacity(rows, topology, profiles):
    count, lanes = map(int, topology.split("x"))
    require(count == len(set(profiles)) == len(profiles) and count in (1, 2, 4) and lanes in (2, 4)
            and count * lanes <= 8, "INVALID_TOPOLOGY")
    selected = [r for r in rows if r["suite"] == "gradient" and r["topology"] == topology and
                r["config"]["profileId"] in profiles]
    require(not any(probe.HARD.search(r["code"]) or probe.HARD.search(r.get("errorCode") or "") for r in rows),
            "BUILD_FROZEN")
    require(len({r["cohort"] for r in selected}) == 1, "COHORT_MISSING_OR_MIXED")
    configs = {r["config"]["profileId"]: r["config"] for r in selected}
    require(set(configs) == set(profiles) and len({c["accountId"] for c in configs.values()}) == count,
            "PROFILE_MISMATCH")
    cohort = probe.digest(probe.encode(sorted(configs.values(), key=probe.encode)).encode())
    require(all(r["cohort"] == cohort and r["config"] == configs[r["config"]["profileId"]] for r in selected),
            "COHORT_MISMATCH")
    require(len({r["requestId"] for r in selected}) == len(selected) == len({r["jobId"] for r in selected}),
            "DUPLICATE_JOB")
    waves = collections.defaultdict(list)
    for row in selected:
        waves[row["runId"], row["wave"]].append(row)
    required = {(pid, lane) for pid in profiles for lane in range(1, lanes + 1)}
    for group in waves.values():
        require(len(group) == count * lanes and {(r["config"]["profileId"], r["lane"]) for r in group} == required
                and len({r["load"] for r in group}) == 1 and all(r["admitted"] and not r.get("reviewRequired") and
                r["peakInFlight"] == count * lanes for r in group), "INCOMPLETE_WAVE")
    groups = probe.groups(selected)
    require(len(groups) == len(probe.LOADS)*count and
            {(g["config"]["profileId"], g["load"]) for g in groups} == {(p, load) for p in profiles for load in probe.LOADS},
            "INCOMPLETE_LOADS")
    require(all(g["releaseEligible"] for g in groups), "INSUFFICIENT_EVIDENCE")
    return dict(cumulative=groups, hardStop=False, runIds=sorted({r["runId"] for r in selected}))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("folders", type=Path, nargs="+")
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--capacity", choices=("1x2", "1x4", "2x2", "4x2", "2x4"), help="audit one entire build archive")
    modes.add_argument('--matrix', action='store_true', help='summarize complete build/extension archives; no account identifiers or capacity grants')
    modes.add_argument('--journal', action='store_true', help='compare completed probe runs with read-only v1 service events')
    modes.add_argument('--capture-phases', action='store_true', help='save verified terminal phase receipts before log eviction; never overwrite')
    parser.add_argument('--wla', default='wla', help='executable for --journal or --capture-phases')
    parser.add_argument("--profile", action="append", default=[])
    opts = parser.parse_args()
    if opts.journal or opts.capture_phases:
        print(probe.encode([check_journals(folder, opts.wla, capture=opts.capture_phases) for folder in opts.folders]))
    elif opts.matrix:
        folders = [m.parent for root in opts.folders for m in root.glob('*/manifest.json')]
        require(folders and all((f/'summary.json').is_file() for f in folders), 'INCOMPLETE_ARCHIVE')
        print(probe.encode(support_matrix(folders)))
    elif opts.capacity:
        require(len(opts.folders) == 1 and opts.profile, "SPECIFY_BUILD_AND_PROFILES")
        rows = []
        for f in sorted(opts.folders[0].glob("*/manifest.json")):
            run = audit(f.parent)
            require(not run["hardStop"], "BUILD_FROZEN")
            if run["suite"] == "gradient" and run["dispatched"]:
                require((f.parent / "phase-check.json").is_file(), "PHASE_TRACE_MISSING")
            rows.extend(t for t in map(json.loads, (f.parent/"events.jsonl").read_text(encoding="utf-8").splitlines())
                        if t["event"] == "terminal")
        release = capacity(rows, opts.capacity, opts.profile)
        audit_ladder(rows, opts.capacity, opts.profile)
        print(probe.encode(release))
    else:
        for folder in opts.folders:
            print(probe.encode(audit(folder)))
