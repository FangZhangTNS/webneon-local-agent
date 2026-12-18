"""Print an anonymized snapshot. Only --journal reads WLA; no mode submits work."""

import argparse
import collections
import json
import math
import re
from datetime import datetime
from pathlib import Path

import reliability_audit as audit
from reliability_probe import HARD, Stop, check_binding, digest, encode, require


def check_terminal(row, case, job, receipt, entries):
    check_binding(job, row)
    require(job['buildId'] == row['config']['buildId'] and
            job['expectedExtensionBuildId'] == row['config']['extensionBuildId'], 'BUILD_MISMATCH')
    require(row['code'] == 'OK' and row['admitted'] and row['completeWave'] and not row.get('reviewRequired') and
            job['status'] == 'completed' and job['stage'] == 'FINISH' and job['cleanupStatus'] == 'completed'
            and job['turn'] == row['turns'] == case['turns'] and job['opsExecuted'] == row['ops'] == case['reads']
            and job['replySha256'] == job['summarySha256'] == digest(case['expected'].encode()), 'TERMINAL_MISMATCH')
    require(entries and len(entries) == job['lastSeq'] and all(e['seq'] == n for n, e in enumerate(entries, 1))
            and entries[0]['type'] == 'accepted' and entries[0]['deadlineUnixMs'] == row['deadlineUnixMs']
            and entries[-1]['type'] == 'terminal' and entries[-1]['status'] == 'completed'
            and entries[-1]['cleanupStatus'] == 'completed' and entries[-1]['timestamp'] == job['finishedAt'], 'EVENT_GAP')
    def phase(e):
        return e.get('turn'), e['phase'], e['timestamp']
    require([phase(e) for e in entries if e['type'] in ('phase', 'terminal')] ==
            [phase(e) for e in receipt['phases']], 'TURN_PHASE_MISMATCH')
    audit.audit_phases(row, job, receipt)
    start, finish = (datetime.fromisoformat(job[k].replace('Z', '+00:00')) for k in ('startedAt', 'finishedAt'))
    require(start.tzinfo and finish.tzinfo and start < finish and row['startedUnixMs'] <= start.timestamp()*1000
            and finish.timestamp()*1000 < row['deadlineUnixMs'], 'RECOVERY_AFTER_DEADLINE')
    require(math.ceil(finish.timestamp()*1000) - row['startedUnixMs'] == row['elapsedMs'] and
            row['timingSource'] == 'terminalUTC' and row['peakSource'] == 'phaseIntervals', 'RECOVERY_MISMATCH')
    for e in receipt['phases']:
        stamp = datetime.fromisoformat(e['timestamp'].replace('Z', '+00:00'))
        require(stamp.tzinfo and start <= stamp <= finish, 'RECOVERY_AFTER_DEADLINE')
        start = stamp


def check_journal_recovery(folder, plan, rows, receipts, evidence):
    info = json.loads((evidence/'review.json').read_bytes())
    for name in ('events.jsonl', 'manifest.json', 'phase-check.json', 'summary.json',
                 'terminal-receipts.json', 'tail-rpc.json', 'journal.json'):
        base = evidence if name in ('terminal-receipts.json', 'tail-rpc.json', 'journal.json') else folder
        require(digest((base/name).read_bytes()) == info['sha256'][name], 'RECOVERY_MISMATCH')
    original = (evidence/'original.jsonl').read_bytes()
    require(digest(original) == info['originalSha'] and len(original) == info['originalBytes'] and
            (folder/'events.jsonl').read_bytes().startswith(original), 'RECOVERY_MISMATCH')
    before = list(map(json.loads, original.splitlines()))
    pending = {e['requestId'] for e in before if e['event'] == 'dispatch'} - {
        e['requestId'] for e in before if e['event'] == 'terminal'}
    recovered = [r for r in rows if r.get('recoveredFromJournal')]
    require(recovered and {r['requestId'] for r in recovered} == pending and
            recovered == [r for r in rows if r['wave'] == info['wave']], 'RECOVERY_MISMATCH')
    traces = {r['id']: r for r in before if r['event'] == 'rpc'}
    require(len(traces) == info['rpcBefore'], 'RECOVERY_MISMATCH')
    for record in json.loads((evidence/'tail-rpc.json').read_bytes()):
        trace = dict(record, event='rpc')
        require(trace['slot'] in pending and traces.setdefault(trace['id'], trace) == trace, 'RPC_MISMATCH')
    recorded = {r['id']: r for r in map(json.loads, (folder/'events.jsonl').read_bytes().splitlines()) if r['event'] == 'rpc'}
    require(len(traces) == info['rpcAfter'] and traces == recorded, 'RECOVERY_INCOMPLETE')
    jobs = json.loads((evidence/'terminal-receipts.json').read_bytes())
    pages = json.loads((evidence/'journal.json').read_bytes())
    require(len(recovered) == info['jobs'] == len(jobs) == len(pages), 'RECOVERY_INCOMPLETE')
    jobs = {j['id']: j for j in jobs}
    pages = {page['jobId']: page['events'] for page in pages}
    require(jobs.keys() == pages.keys() == {r['jobId'] for r in recovered}, 'JOB_MISMATCH')
    cases = {(c['accountId'], c['lane']): c for wave in plan['waves'] if wave['wave'] == info['wave'] for c in wave['cases']}
    for row in recovered:
        jid = row['jobId']
        check_terminal(row, cases[row['config']['accountId'], row['lane']], jobs[jid], receipts[jid], pages[jid])
    width = len(recovered)
    longest = max(r['elapsedMs'] for r in recovered)
    require(all(r['waveMs'] == longest and r['peakInFlight'] == r['peakGeneratingSampled'] == width
                for r in recovered), 'RECOVERY_MISMATCH')
    wave = [receipts[r['jobId']] for r in recovered]
    require(all(t > 0 for t in common_wait(wave, recovered[0]['turns'])), 'NO_REPLY_OVERLAP')
    return len(recovered)


def check_reset(row, receipt, calls, events):
    """Prove failure before submission. A terminal receipt alone cannot prove tab cleanup."""
    code = 'WORKER_RESET_TIMEOUT'
    require(row['code'] == row['errorCode'] == code and row['stage'] == 'PREPARE' and
            row['mayHaveSubmitted'] is False and row['turns'] == row['ops'] == row['uploadCount'] ==
            row['sendCount'] == row['ackCount'] == 0 and not row['completeWave'], 'RESET_ACTION_MISMATCH')
    require(len(calls) == 1 and calls[0]['method'] == 'worker.open' and calls[0]['ok'] is False and
            calls[0]['errorCode'] == code and calls[0]['slot'] == row['requestId'] and
            calls[0]['profileId'] == row['config']['profileId'] and calls[0]['jobId'] == row['jobId'] and
            all(calls[0]['evidence'].get(k) for k in ('tabId', 'windowId', 'generation')), 'RESET_RPC_MISMATCH')
    require(receipt['status'] == 'failed' and receipt['jobId'] == row['jobId'] and
            receipt['requestId'] == row['requestId'], 'JOB_MISMATCH')
    require(all(e['seq'] == n and e['jobId'] == row['jobId'] for n, e in enumerate(events, 1)), 'EVENT_GAP')
    require([e['type'] for e in events if e['type'] != 'log'] ==
            ['accepted', 'phase', 'account', 'phase', 'terminal'], 'RESET_ACTION_MISMATCH')
    require(events[0]['type'] == 'accepted' and events[0]['data']['deadlineUnixMs'] == row['deadlineUnixMs'] and
            events[-1]['type'] == 'terminal' and events[-1]['data']['status'] == 'failed' and
            events[-1]['data']['errorCode'] == events[-1]['data']['causeCode'] == code, 'TERMINAL_MISMATCH')
    account = next(e['data'] for e in events if e['type'] == 'account')
    require(account == {k: row['config'][k] for k in ('accountId', 'profileId', 'authUser')}, 'ACCOUNT_MISMATCH')
    phases = [e['data'] for e in events if e['type'] in ('phase', 'terminal')]
    require([e['phase'] for e in phases] == ['prepare', 'opening', 'failed'] and
            [{k: e[k] for k in ('phase', 'seq', 'timestamp')} for e in phases] == receipt['phases'], 'TURN_PHASE_MISMATCH')


def journal(folder, exe):
    return audit.check_journals(folder, exe)


def common_wait(receipts, turns):
    """Intersect each turn separately: tool execution is not reply time."""
    intervals = [[] for _ in range(turns)]
    for receipt in receipts:
        previous = None
        phases = [p for p in receipt['phases'] if p['phase'] in ('ack', 'extract')]
        require(len(phases) == 2 * turns, 'INCOMPLETE_TURNS')
        for i, group in enumerate(intervals):
            start, end = phases[2*i:2*i+2]
            require((start['phase'], end['phase']) == ('ack', 'extract') and
                    start['turn'] == end['turn'] == i+1, 'TURN_PHASE_MISMATCH')
            a, b = (datetime.fromisoformat(p['timestamp'].replace('Z', '+00:00')) for p in (start, end))
            require(a.tzinfo and b.tzinfo and a < b and (previous is None or previous <= a), 'TURN_PHASE_MISMATCH')
            group.append((a, b))
            previous = b
    result = []
    for group in intervals:
        require(group, 'INCOMPLETE_WAVE')
        duration = min(b for a, b in group) - max(a for a, b in group)
        result.append(max(0, round(duration.total_seconds() * 1000, 3)))
    return result


def summarize(rows, *, timing=True):
    admitted = [r for r in rows if r['admitted']]
    passed = [r for r in admitted if r['code'] == 'OK']
    starts = [r['startedUnixMs'] for r in rows]
    uploads = [r for r in admitted if r['load'] in ('mp3', 'midi-mp3')]
    summary = dict(dispatched=len(rows), admitted=len(admitted), firstSuccess=len(passed),
                   reviewRequired=sum(bool(r.get('reviewRequired')) for r in rows),
                   hardErrors=sum(bool(HARD.search(r['code']) or HARD.search(r.get('errorCode') or '')) for r in rows),
                   uploadSessions=len(uploads), firstUploadSuccess=sum(r.get('firstUploadOK') is True for r in uploads),
                   spanMs=max(r['startedUnixMs'] + r['waveMs'] for r in rows) - min(starts))
    for key in ('sendCount', 'ackCount', 'uploadCount', 'ops'):
        summary[key] = sum(r[key] for r in rows) if all(type(r.get(key)) is int for r in rows) else None
    if timing:
        times = sorted(r['elapsedMs'] for r in passed)
        require(all(type(t) is int and t >= 0 for t in times), 'INVALID_DURATION')
        summary['successMs'] = {f'p{n}': times[math.ceil(len(times)*n/100)-1] if times else None for n in (50, 95)}
    return summary


def gradient(rows, receipts, result):
    waves = collections.defaultdict(list)
    for r in rows:
        waves[r['wave']].append(r)
    count, lanes = map(int, rows[0]['topology'].split('x'))
    elapsed = 0
    waits = []
    for _, group in sorted(waves.items()):
        require(len({(r['startedUnixMs'], r['waveMs'], r['completeWave']) for r in group}) == 1, 'WAVE_MISMATCH')
        require(group[0]['waveMs'] > 0, 'INVALID_DURATION')
        elapsed += group[0]['waveMs']
        if not group[0]['completeWave']:
            continue
        profiles = {r['config']['profileId'] for r in group}
        require(len(profiles) == count and len(group) == count*lanes and
                {(r['config']['profileId'], r['lane']) for r in group} ==
                {(pid, i+1) for pid in profiles for i in range(lanes)} and
                all(r['code'] == 'OK' and r['admitted'] and r['peakInFlight'] == count*lanes for r in group),
                'INCOMPLETE_WAVE')
        waits.append(common_wait([receipts[r['jobId']] for r in group], group[0]['turns']))
    peaks = result.get('peakAwaitingReply', [])
    require(len(waits) == len(result['workerOverlapMs']) == len(peaks), 'WAVE_MISMATCH')
    return dict(completeWaves=len(waits), workerOverlapMs=result['workerOverlapMs'],
                peakAwaitingReply=peaks, commonWaitMs=waits,
                effectivePerHour=round(result['passed']*3600000/elapsed, 2))


def snapshot(root, through=None):
    folders = sorted(m.parent for m in root.glob('*/manifest.json'))
    if through:
        require(re.fullmatch(r'[0-9]{8}T[0-9]{6}Z', through), 'INVALID_CUTOFF')
        require(sum(d.name.startswith(through + '-') for d in folders) == 1, 'AMBIGUOUS_CUTOFF')
        folders = [d for d in folders if d.name[:16] <= through]
    require(folders and all((d/'summary.json').is_file() for d in folders), 'INCOMPLETE_ARCHIVE')
    matrix = audit.support_matrix(folders)
    labels = {}
    configs, requests, jobs = {}, set(), set()
    batches, all_rows = [], []
    planned = 0
    for folder in folders:
        plan = json.loads((folder/'manifest.json').read_bytes())
        result = audit.audit(folder)
        planned += result['planned']
        rows = [r for r in map(json.loads, (folder/'events.jsonl').read_bytes().splitlines()) if r['event'] == 'terminal']
        if not rows:
            require(result['notAdmitted'], 'EMPTY_RUN')
            continue
        phase_file = folder/'phase-check.json'
        require(phase_file.is_file() or not any(r.get('jobId') for r in rows), 'PHASE_TRACE_MISSING')
        receipts = {r['jobId']: r for r in json.loads(phase_file.read_bytes())} if phase_file.is_file() else {}
        by_profile = collections.defaultdict(list)
        for r in rows:
            require(r['requestId'] not in requests and (not r.get('jobId') or r['jobId'] not in jobs), 'DUPLICATE_JOB')
            requests.add(r['requestId'])
            if r.get('jobId'):
                jobs.add(r['jobId'])
            cfg = r['config']
            pid = cfg['profileId']
            labels.setdefault(pid, f'P{len(labels)+1}')
            require(configs.setdefault(pid, cfg) == cfg, 'CONFIG_CHANGED')
            by_profile[pid].append(r)
        all_rows.extend(rows)
        groups = []
        for pid, samples in sorted(by_profile.items()):
            variants = collections.defaultdict(list)
            for r in samples:
                mode = plan['workerStarts'][r['wave']-1] if 'controls' in result else None
                variants[r['load'], mode].append(r)
            for (load, mode), selected in sorted(variants.items()):
                require(mode in (None, 'cold', 'warm'), 'START_MISMATCH')
                groups.append(dict(profile=labels[pid], load=load, mode=mode, **summarize(selected)))
        batch = dict(suite=result['suite'], topology=rows[0]['topology'], groups=groups,
                     **summarize(rows, timing=result['suite'] == 'gradient'))
        if any(r.get('recoveredFromJournal') for r in rows):
            evidence = root/'journal-recovery'/folder.name
            require((evidence/'review.json').is_file(), 'RECOVERY_INCOMPLETE')
            batch['serverTimedJobs'] = check_journal_recovery(folder, plan, rows, receipts, evidence)
        if result['suite'] == 'gradient':
            require(len({r['load'] for r in rows}) == 1, 'WAVE_MISMATCH')
            batch.update(gradient(rows, receipts, result))
        batches.append(batch)
    profiles = {labels[pid]: {k: cfg[k] for k in ('layout', 'browserVersion', 'extensionVersion', 'probeSha256')}
                for pid, cfg in configs.items()}
    return dict(through=through, planned=planned, matrix=matrix, profiles=profiles, batches=batches,
                totals=summarize(all_rows, timing=False) if all_rows else None)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('root', type=Path, help='one build/extension archive, or one run for --journal')
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument('--through', help='include runs through this unique UTC batch prefix (YYYYMMDDTHHMMSSZ)')
    modes.add_argument('--journal', action='store_true', help='check terminal jobs against v1 events')
    parser.add_argument('--wla', default='wla', help='executable for --journal')
    args = parser.parse_args()
    try:
        print(encode(journal(args.root, args.wla) if args.journal else snapshot(args.root, args.through)))
    except Stop as exc:
        parser.error(str(exc))
