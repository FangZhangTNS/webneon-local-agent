import json
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import patch
from types import SimpleNamespace

import reliability_probe as p
import reliability_audit as audit
import reliability_report as report


class ProbeTests(unittest.TestCase):
    def test_failure_capture_is_observation_only_and_retains_failure(self):
        cfg = dict(profileId='p', accountId='a', authUser=0, buildId='b', extensionBuildId='e')
        row = dict(event='terminal', config=cfg, requestId='r', jobId='j', deadlineUnixMs=100,
                   code='DEADLINE_EXCEEDED', errorCode='DEADLINE_EXCEEDED', completeWave=False)
        job = dict(cfg, id='j', requestId='r', slot='r', deadlineUnixMs=100, expectedExtensionBuildId='e',
                   status='failed', errorCode=row['code'], cleanupStatus='completed', lastSeq=3)
        end = dict(status='failed', errorCode=row['code'], cleanupStatus='completed', phase='failed',
                   seq=2, timestamp='2026-01-01T01:02:03Z', message='private')
        events = [dict(jobId='j', seq=i, type=t, data=d) for i, (t,d) in enumerate([
            ('accepted', dict(deadlineUnixMs=100)), ('account', dict(profileId='p', accountId='a', authUser=0)),
            ('terminal', end)], 1)]
        result = dict(dispatched=1, passed=0, failures={row['code']:1}, hardStop=False)
        raw = SimpleNamespace(returncode=0, stdout=b'\n'.join(p.encode(e).encode() for e in events))
        with TemporaryDirectory() as tmp, patch.object(audit, 'audit', return_value=result), \
                patch.object(p, 'cli', return_value=job) as get, patch.object(audit.subprocess, 'run', return_value=raw) as logs:
            folder = Path(tmp)
            (folder/'events.jsonl').write_text(p.encode(row), encoding='utf-8')
            captured = audit.check_journals(folder, 'fixture', capture=True)
            self.assertEqual(captured['passed'], 0)
            self.assertEqual(captured['failures'], result['failures'])
            self.assertNotIn(b'private', (folder/'phase-check.json').read_bytes())
            self.assertEqual(report.journal(folder, 'fixture'), captured)
            get.assert_called_with('fixture', '--non-interactive', 'jobs', 'get', '--request-id', 'r')
            self.assertEqual(logs.call_args.args[0][-5:], ['jobs','logs','--jsonl','--request-id','r'])
            with self.assertRaisesRegex(p.Stop, 'PHASE_FILE_EXISTS'):
                audit.check_journals(folder, 'fixture', capture=True)
        for bad in (events[1:], [*events[:-1], dict(events[-1], data=dict(end, status='completed'))]):
            with self.assertRaises(p.Stop):
                audit.failure_receipt(row, job, bad)

    def test_rich_textarea_matrix(self):
        cfg = dict(buildId='a'*64, extensionBuildId='b'*64, probeSha256='c'*64, profileId='p',
                   layout='rich-textarea', extensionVersion='0.1.0', browserVersion='127.0.1.0')
        row = dict(event='terminal', config=cfg, suite='screen', topology='1x1', load='echo44',
                   startedUnixMs=1, waveMs=50, admitted=True, code='OK')
        with TemporaryDirectory() as tmp, patch.object(audit, 'audit', return_value=dict(runId='r',notAdmitted=0)):
            (Path(tmp)/'events.jsonl').write_text(p.encode(row), encoding='utf-8')
            self.assertEqual(audit.support_matrix([Path(tmp)])['groups'][0]['layout'], 'rich-textarea')

    def test_multilane_gate_requires_identical_lower_cohort(self):
        cfg = dict(profileId='p')
        base = dict(config=cfg, suite='gradient', load='echo44', code='OK', admitted=True, completeWave=True,
                    peakInFlight=2, peakGeneratingSampled=1, startedUnixMs=1, elapsedMs=1, waveMs=1)
        history = [dict(base, suite='screen')]
        def tier(topology, cohort):
            return [dict(base, topology=topology, cohort=cohort, runId=topology, wave=i, lane=j)
                    for i in range(3) for j in range(int(topology[-1]))]
        for topology in ('1x1', '1x2', '2x1'):
            history.extend(tier(topology, 'other'))
        plan = dict(suite='gradient', topology='2x2', cohort='same')
        with self.assertRaisesRegex(p.Stop, 'LOWER_COHORT_TIER_REQUIRED'):
            p.gate(cfg, plan, 'echo44', history)
        p.gate(cfg, plan, 'echo44', history + tier('2x1', 'same'))

    def test_recovered_terminal_needs_exact_marker_binding_time_and_journal(self):
        cfg = dict(profileId='p', accountId='a', authUser=0, buildId='b', extensionBuildId='e')
        row = dict(config=cfg, requestId='r', jobId='j', turns=1, ops=0, uploadCount=0, startedUnixMs=0,
                   deadlineUnixMs=5000, elapsedMs=4000, timingSource='terminalUTC', peakSource='phaseIntervals',
                   code='OK', admitted=True, completeWave=True)
        binding = dict(windowId=1, tabId=2, generation=3)
        stamp = lambda n: f'1970-01-01T00:00:0{n}Z'
        case = dict(expected='marker', turns=1, reads=0)
        job = dict(cfg, **binding, id='j', requestId='r', slot='r', status='completed', stage='FINISH',
                   cleanupStatus='completed', startedAt=stamp(0), finishedAt=stamp(4), turn=1, opsExecuted=0,
                   lastSeq=7, expectedExtensionBuildId='e', deadlineUnixMs=5000,
                   replySha256=p.digest(b'marker'), summarySha256=p.digest(b'marker'))
        phases = [dict(seq=i+1, phase=key, timestamp=stamp(min(4, i)), turn=1) for i, key in enumerate(
            ('prepare', 'submit', 'ack', 'first_reply', 'extract', 'done'))]
        phases[0].update(binding)
        receipt = dict(jobId='j', requestId='r', status='completed', phases=phases)
        events = [dict(seq=1, type='accepted', deadlineUnixMs=5000)]
        events.extend(dict(e, type='phase', seq=i+2) for i, e in enumerate(phases))
        events[-1].update(type='terminal', status='completed', cleanupStatus='completed')
        report.check_terminal(row, case, job, receipt, events)
        for change in (dict(replySha256='bad'), dict(generation=5), dict(slot='other'), dict(lastSeq=6)):
            with self.assertRaises(p.Stop):
                report.check_terminal(row, case, dict(job, **change), receipt, events)
        with self.assertRaisesRegex(p.Stop, 'RECOVERY_AFTER_DEADLINE'):
            late = dict(receipt, phases=[*phases[:-1], dict(phases[-1], timestamp=stamp(5))])
            report.check_terminal(row, case, dict(job, finishedAt=stamp(5)), late,
                                  [*events[:-1], dict(events[-1], timestamp=stamp(5))])

    def test_reset_evidence_rejects_unexpected_calls_and_missing_events(self):
        cfg = dict(profileId='p', accountId='a', authUser=0)
        code = 'WORKER_RESET_TIMEOUT'
        row = dict(jobId='j', requestId='r', config=cfg, deadlineUnixMs=100, code=code, errorCode=code,
                   stage='PREPARE', mayHaveSubmitted=False, completeWave=False, turns=0, ops=0,
                   uploadCount=0, sendCount=0, ackCount=0)
        call = dict(jobId='j', slot='r', profileId='p', method='worker.open', ok=False, errorCode=code,
                    evidence=dict(tabId=1, windowId=2, generation=3))
        phases = [dict(phase=name, seq=i, timestamp=f'2026-01-01T01:02:0{i}Z')
                  for i, name in enumerate(('prepare', 'opening', 'failed'), 1)]
        receipt = dict(jobId='j', requestId='r', status='failed', phases=phases)
        terminal = dict(phases[-1], status='failed', errorCode=code, causeCode=code, cleanupStatus='completed')
        trace = [('accepted', dict(deadlineUnixMs=100)), ('phase', phases[0]), ('account', cfg),
                 ('phase', phases[1]), ('terminal', terminal)]
        def events(items):
            return [dict(seq=i, jobId='j', type=t, data=data) for i, (t, data) in enumerate(items, 1)]
        report.check_reset(row, receipt, [call], events(trace))
        for changed, calls, logs in [(dict(row, mayHaveSubmitted=True), [call], events(trace)),
                                     (row, [call, dict(call, method='worker.send')], events(trace)),
                                     (row, [call], events(trace)[1:]),
                                     (row, [call], events([*trace[:-1], ('operation', {}), trace[-1]])),
                                     (row, [dict(call, slot='other')], events(trace))]:
            with self.assertRaises(p.Stop):
                report.check_reset(changed, receipt, calls, logs)

    def test_common_wait_requires_every_lane_in_the_same_turn(self):
        def job(*times):
            return dict(phases=[dict(turn=i//2+1, phase=('ack', 'extract')[i%2],
                                     timestamp=f'2026-01-01T00:00:{t:02d}Z') for i, t in enumerate(times)])
        a, b = job(1, 4, 6, 10), job(5, 9, 10, 14)
        self.assertEqual(audit.reply_wait_peak([a, b]), 2)
        self.assertEqual(report.common_wait([a, b], 2), [0, 0])
        self.assertEqual(report.common_wait([a, job(2, 5, 8, 12)], 2), [2000, 2000])
        with self.assertRaisesRegex(p.Stop, 'TURN_PHASE_MISMATCH'):
            report.common_wait([a, job(2, 8, 7, 12)], 2)
        with self.assertRaisesRegex(p.Stop, 'INCOMPLETE_TURNS'):
            report.common_wait([a, job(2, 8)], 2)

    def test_report_keeps_unknown_outcomes_and_missing_action_counts(self):
        ok = dict(admitted=True, code='OK', load='mp3', startedUnixMs=123, waveMs=100,
                  elapsedMs=82, sendCount=1, ackCount=1, firstUploadOK=True, requestId='private-key')
        unknown = dict(ok, code='SUBMIT_UNKNOWN', reviewRequired=True, elapsedMs=10, ackCount=0)
        failed = dict(ok, code='RPC_BINDING_MISMATCH', sendCount=None, ackCount=None, firstUploadOK=False)
        denied = dict(ok, code='ACCOUNT_BUSY', admitted=False, startedUnixMs=950, firstUploadOK=None)
        stats = report.summarize([ok, unknown, failed, denied])
        self.assertEqual((stats['dispatched'], stats['admitted'], stats['firstSuccess']), (4, 3, 1))
        self.assertEqual((stats['reviewRequired'], stats['hardErrors'], stats['spanMs']), (1, 1, 927))
        self.assertEqual((stats['firstUploadSuccess'], stats['uploadSessions']), (2, 3))
        self.assertIsNone(stats['sendCount'])
        self.assertEqual(stats['successMs'], {'p50': 82, 'p95': 82})
        self.assertNotIn('private-key', json.dumps(stats))

    def test_capture_requires_original_phase_binding_and_omits_log_text(self):
        cfg = dict(accountId='a', profileId='p', authUser=0, buildId='b', extensionBuildId='e')
        row = dict(jobId='j', requestId='r', deadlineUnixMs=500, config=cfg, turns=1, ops=0)
        job = dict(cfg, id='j', requestId='r', slot='r', deadlineUnixMs=500, expectedExtensionBuildId='e',
                   status='completed', stage='FINISH', cleanupStatus='completed', turn=1, opsExecuted=0,
                   tabId=3, windowId=4, generation=5, queueMs=0)
        entry = dict(stream='phase', seq=3, jobId='j', turn=1, phase='prepare', timestamp='2026-01-01T00:00:00Z',
                     message='private detail (tabId=3 windowId=4 generation=5)')
        logs = dict(id='j', status='completed', logs=[dict(stream='stdout', message='private'), entry])
        receipt = audit.phase_receipt(row, job, logs)
        self.assertNotIn('private', json.dumps(receipt))
        self.assertEqual(receipt['phases'][0]['generation'], 5)
        for change, code in [(dict(requestId='other'), 'JOB_MISMATCH'), (dict(authUser=1), 'ACCOUNT_MISMATCH'),
                             (dict(buildId='new'), 'BUILD_MISMATCH'), (dict(generation=6), 'BINDING_TRACE_MISSING'),
                             (dict(cleanupStatus='running'), 'TERMINAL_MISMATCH')]:
            with self.assertRaisesRegex(p.Stop, code):
                audit.phase_receipt(row, dict(job, **change), logs)
        with self.assertRaisesRegex(p.Stop, 'BINDING_TRACE_MISSING'):
            audit.phase_receipt(row, job, dict(logs, logs=[dict(entry, message='')]))

    def test_background_contract_rejects_visible_or_missing_receipts(self):
        cfg = dict(profileId='p', extensionBuildId='b', backgroundOnly=True)
        row = dict(jobId='j', requestId='s', config=cfg, code='OK')
        for method in ('worker.open', 'worker.prepareNeon', 'worker.send', 'worker.poll'):
            for evidence, code in [({'backgroundWindow': False}, 'WORKER_WINDOW_VISIBLE'),
                                   ({}, 'WINDOW_EVIDENCE_MISMATCH')]:
                call = dict(jobId='j', slot='s', profileId='p', buildId='b', method=method, ok=True, evidence=evidence)
                for current in ('OK', code):
                    with self.assertRaisesRegex(p.Stop, code):
                        p.check_traces(dict(row, code=current), {}, [call])
                self.assertTrue(p.HARD.search(code))

    def test_durable_events_bind_operation_to_extraction_and_receipt(self):
        account = dict(profileId='p', accountId='a', authUser=0)
        binding = dict(generation=4, tabId=5, windowId=6)
        row = dict(jobId='j', config=account, code='OK', deadlineUnixMs=500, uploadCount=0, ops=1)
        op = dict(turn=1, index=1, op='read', digest='c'*64)
        phases = [dict(turn=1, phase=name, seq=i) for i, name in enumerate(
            ('prepare','extract','tool_start','tool_complete','done'), 1)]
        receipt = dict(phases=[dict(phases[0], **binding), *phases[1:]])
        data = [('accepted', dict(deadlineUnixMs=500)), ('account', account), ('binding', binding),
                ('phase', phases[0]), ('phase', phases[1]), ('operation', dict(op, status='started')),
                ('phase', phases[2]), ('operation', dict(op, status='completed')), ('phase', phases[3]),
                ('step', dict(turn=1, stepIndex=0, op='read', stepStatus='completed', ok=True)),
                ('terminal', dict(phases[4], status='completed', cleanupStatus='completed'))]
        events = [dict(jobId='j', seq=i, type=kind, data=payload) for i,(kind,payload) in enumerate(data,1)]
        audit.audit_journal(row, receipt, events)
        for index, edit in [(1, dict(authUser=1)), (2, dict(generation=3)), (3, dict(timestamp='changed')), (7, dict(digest='a'*64)),
                            (9, dict(stepStatus='not_started')), (10, dict(cleanupStatus='unknown'))]:
            changed = list(events)
            changed[index] = dict(events[index], data=dict(events[index]['data'], **edit))
            with self.assertRaisesRegex(p.Stop, 'MISMATCH'):
                audit.audit_journal(row, receipt, changed)
        with self.assertRaisesRegex(p.Stop, 'EVENT_GAP'):
            audit.audit_journal(row, receipt, events[1:])

    def test_error_page_replacement_requires_two_disjoint_bindings_before_submission(self):
        a, b = [dict(tabId=n, windowId=10, generation=100+n) for n in (1, 2)]
        calls = [dict(method='worker.'+method, ok=i != 1, turn=1, evidence=a if i < 3 else b,
                      startedAt=f'2026-12-17T00:00:0{i}Z', latencyMs=900)
                 for i, method in enumerate(('open', 'prepareNeon', 'close', 'open', 'prepareNeon', 'send'))]
        calls[1]['errorCode'] = 'BROWSER_ERROR_PAGE'
        calls[2]['evidence'] = dict(a, closed=True)
        self.assertEqual(p.dispatch_binding(calls[::-1]), (calls[3:], a))
        for i, change in [(1, dict(errorCode='EXT_RPC_ERROR')), (1, dict(method='worker.send')),
                          (2, dict(ok=False)), (2, dict(latencyMs=1001)), (2, dict(evidence=b)),
                          (2, dict(evidence=a)), (4, dict(evidence=a)),
                          (3, dict(evidence=a)), (4, dict(turn=2)), (5, dict(method='worker.open'))]:
            altered = list(calls)
            altered[i] = dict(calls[i], **change)
            with self.assertRaisesRegex(p.Stop, 'RPC_BINDING_MISMATCH'):
                p.dispatch_binding(altered)
        phases = [dict(a, phase='prepare', seq=1), dict(phase='replace_before_submit', seq=2),
                  dict(b, phase='prepare', seq=3)]
        phases.extend(dict(phase=name, turn=1, seq=i) for i, name in enumerate(('submit', 'ack', 'first_reply', 'extract'), 4))
        row = dict(jobId='j', requestId='r', turns=1, ops=0, uploadCount=0, retiredBeforeSubmit=a)
        receipt = dict(jobId='j', requestId='r', status='completed', phases=phases)
        audit.audit_phases(row, b, receipt)
        phases[1]['phase'] = 'tool_start'
        with self.assertRaisesRegex(p.Stop, 'RPC_BINDING_MISMATCH'):
            audit.audit_phases(row, b, receipt)

    def test_navigation_failure_is_not_a_login_verdict(self):
        for message, expected in [("unexpected redirect URL: ", "PROBE_NAVIGATION_TIMEOUT"),
                                  ("Frame with ID 0 is showing error page", "PROBE_ERROR_PAGE"),
                                  ("unexpected redirect URL: https://example.invalid/private", "PROBE_OFF_ORIGIN"),
                                  ("GEMINI_LANDING_PAGE", "GEMINI_LANDING_PAGE"),
                                  ("AUTH_USER_MISMATCH", "AUTH_USER_MISMATCH"), ("", "LOGIN_REQUIRED")]:
            with self.subTest(message=message), self.assertRaisesRegex(p.Stop, f"^{expected}$"):
                p.check_probe_status({"signedIn": False, "error": message})
        with self.assertRaisesRegex(p.Stop, "^CAPTCHA$"):
            p.check_probe_status({"captcha": True, "signedIn": False, "error": "unexpected redirect URL: "})

    def test_pair_control_and_distinct_lanes(self):
        ab = p.manifest(p.options(["--suite", "attachment"]))["waves"]
        for a, b in zip(ab[::2], ab[1::2]):
            self.assertEqual(a["cases"][0]["promptSha256"], b["cases"][0]["promptSha256"])
            self.assertNotEqual(a["cases"][0]["attachments"], b["cases"][0]["attachments"])
        args = ["--suite", "gradient", "--lanes", "2"]
        for n in range(4):
            args.extend(["--target", f"a{n}:p{n}:auto"])
        waves = p.manifest(p.options(args))["waves"]
        self.assertEqual(len({c["expected"] for w in waves for c in w["cases"]}), 24)

    def test_tool_binding_and_stale_output(self):
        case = p.manifest(p.options([]))["waves"][-1]["cases"][0]
        _, files = p.material(case)
        steps = [dict(kind="tool", op="read", command=name, ok=True,
                      output=json.dumps(dict(path=name, content=data.decode()))) for name, data in files.items()]
        job = dict(ephemeral=True, readOnly=True, mode="sandbox", slot="s", turn=3, opsExecuted=2, steps=steps,
                   result=dict(slot="s", turns=3, opsExecuted=2, summary=case["expected"], lastReply=case["expected"]))
        p.check_result(job, case)
        job["result"]["lastReply"] = "WLA-123456789abc"
        with self.assertRaisesRegex(p.Stop, "STALE_REPLY"):
            p.check_result(job, case)
        steps.append(steps[0])
        with self.assertRaisesRegex(p.Stop, "DUPLICATE_OP"):
            p.check_result(job, case)

    def test_unconfirmed_second_send_is_hard_failure(self):
        row = dict(jobId="j", requestId="s", config=dict(profileId="p", extensionBuildId="b"), code="SUBMIT_UNKNOWN")
        trace = dict(jobId="j", slot="s", profileId="p", buildId="b", method="worker.send", turn=1, latencyMs=3)
        with self.assertRaisesRegex(p.Stop, "DUPLICATE_OPERATION"):
            p.check_traces(row, dict(attachments=[]), [trace, trace])
        p.check_traces(row, dict(attachments=[]), [dict(trace, errorCode="NO_TEXTBOX"), trace])
        self.assertEqual(row["sendCount"], 2)

    def test_job_traces_merge_once_and_never_hide_conflicting_evidence(self):
        one = dict(id='1', jobId='j', method='worker.send', ok=True, prompt='private')
        two = dict(id='2', jobId='j', method='worker.poll', ok=True)
        diag = dict(recentJobTraces=[one, dict(one, id='3', jobId='other')], recentRpcTraces=[one, two])
        traces, log = {}, []
        p.collect_traces(diag, {'j'}, traces, log.append)
        p.collect_traces({'recentRpcTraces': [two]}, {'j'}, traces, log.append)
        self.assertEqual([e['id'] for e in log], ['1', '2'])
        self.assertNotIn('private', json.dumps(log))
        with self.assertRaisesRegex(p.Stop, 'RPC_MISMATCH'):
            p.collect_traces({'recentJobTraces': [dict(one, ok=False)]}, {'j'}, traces, log.append)

    def test_generation_and_reply_evidence_are_required_per_turn(self):
        row = dict(jobId="j", requestId="s", config=dict(profileId="p", extensionBuildId="b", backgroundOnly=True), code="OK")
        base = dict(jobId="j", slot="s", profileId="p", buildId="b", latencyMs=1, ok=True)
        binding = dict(windowId=4, tabId=17, generation=8, backgroundWindow=True)
        case = dict(attachments=[], turns=2, promptChars=44)
        calls = [dict(base, method="worker.close", startedAt='2026-01-01T00:00:06Z', evidence=dict(binding, closed=True))]
        for turn in (1, 2):
            calls.append(dict(base, method="worker.send", turn=turn, startedAt=f"2026-01-01T00:00:0{2*turn}Z",
                              evidence=dict(binding, accepted=True, promptChars=44, beforeQueries=turn-1, afterQueries=turn)))
            for sample in (1, 2):
                calls.append(dict(base, method="worker.poll", turn=turn, startedAt=f"2026-01-01T00:00:0{2*turn+1}.{sample}Z",
                                  evidence=dict(binding, responseBound=True, replyChars=16, userCount=turn, responseCount=turn)))
        p.check_traces(row, case, calls)
        with self.assertRaisesRegex(p.Stop, 'CLEANUP_UNVERIFIED'):
            p.check_traces(row, case, [dict(calls[0], evidence=binding), *calls[1:]])
        for stale in (calls[-2], dict(calls[-1], startedAt='2026-01-01T00:00:03Z'),
                      dict(calls[-1], evidence=calls[2]['evidence']), dict(calls[-1], evidence=dict(calls[-1]['evidence'], generation=None))):
            with self.subTest(stale=stale), self.assertRaisesRegex(p.Stop, 'REPLY_TRACE_MISSING'):
                p.check_traces(row, case, [*calls[:-1], stale])
        with self.assertRaisesRegex(p.Stop, "REPLY_TRACE_MISSING"):
            p.check_traces(row, case, calls[:-1])
        calls[-1]["evidence"]["generation"] += 1
        with self.assertRaisesRegex(p.Stop, "RPC_BINDING_MISMATCH"):
            p.check_traces(row, case, calls)

    def test_pre_send_samples_cannot_prove_a_new_reply(self):
        def trace(second, method, turn, **evidence):
            return dict(startedAt=f"2026-01-01T00:00:{second:02d}Z", method="worker."+method,
                        ok=True, turn=turn, evidence=evidence)
        def poll(second, turn, count):
            return trace(second, "poll", turn, userCount=count, responseCount=count, responseBound=True, replyChars=12)
        calls = [trace(0, "open", 1, windowId=1, tabId=2, generation=3),
                 trace(1, "uploadFile", 1, previews=1), trace(2, "uploadFile", 1, previews=2),
                 trace(3, "send", 1, accepted=True, afterQueries=1), poll(4, 1, 1), poll(5, 1, 1),
                 poll(6, 2, 1), poll(7, 2, 1), trace(8, "send", 2, accepted=True, beforeQueries=1, afterQueries=2),
                 trace(12, "close", 2)]
        row = dict(turns=2, ops=1, attachmentConfirmed=True)
        case = dict(turns=2, reads=1, attachments=["a", "b"])
        with self.assertRaisesRegex(p.Stop, "REPLY_TRACE_MISSING"):
            audit.audit_turns(row, case, calls)
        calls.extend([poll(9, 2, 2), poll(10, 2, 2)])
        audit.audit_turns(row, case, calls[::-1])
        quiet = dict(row, config=dict(backgroundOnly=True))
        with self.assertRaisesRegex(p.Stop, 'PREPARE_TRACE_MISSING'):
            audit.audit_turns(quiet, case, calls)
        calls.append(dict(trace(0, 'prepareNeon', 1), startedAt='2026-01-01T00:00:00.500Z'))
        with self.assertRaisesRegex(p.Stop, 'CLEANUP_UNVERIFIED'):
            audit.audit_turns(quiet, case, calls)
        close = next(t for t in calls if t['method'] == 'worker.close')
        close['evidence'] = dict(tabId=2, windowId=1, closed=True)
        audit.audit_turns(quiet, case, calls)
        close['evidence']['tabId'] = 22
        with self.assertRaisesRegex(p.Stop, 'CLEANUP_UNVERIFIED'):
            audit.audit_turns(quiet, case, calls)
        calls[2]["evidence"]["previews"] = 1
        with self.assertRaisesRegex(p.Stop, "PREVIEW_TRACE_MISSING"):
            audit.audit_turns(row, case, calls)

    def test_dispatch_binds_lane_and_original_deadline(self):
        initial = dict(requestId="r", runId="run", wave=1, lane=2, load="echo44", suite="gradient", topology="2x4",
                       startedUnixMs=100, deadlineUnixMs=300100, config=dict(budgetSec=300), event="dispatch", code="PENDING")
        row = dict(initial, event="terminal", code="OK")
        audit.audit_dispatch(initial, row)
        for change in (dict(lane=1), dict(deadlineUnixMs=300101), dict(config=dict(budgetSec=600))):
            with self.assertRaisesRegex(p.Stop, "DISPATCH_MISMATCH"):
                audit.audit_dispatch(initial, dict(row, **change))
        with self.assertRaisesRegex(p.Stop, "DEADLINE_MISMATCH"):
            audit.audit_dispatch(dict(initial, deadlineUnixMs=400100), dict(row, deadlineUnixMs=400100))

    def test_recovery_requires_observed_overlap_and_on_time_completion_without_replay(self):
        rows = [dict(jobId=k, code="OK", startedUnixMs=100, deadlineUnixMs=1000, turns=3, ops=2,
                     peakInFlight=2, peakGeneratingSampled=2, elapsedMs=800, waveMs=800, completeWave=True)
                for k in ("a", "b")]
        live = [dict(id=k, status="running", phase="first_reply") for k in ("a", "b")]
        done = [dict(id=k, status="completed", turn=3, opsExecuted=2, finishedAt="1970-01-01T00:00:00.850Z")
                for k in ("a", "b")]
        first, last = dict(utcMs=600, snap=live), dict(utcMs=900, snap=done)
        audit.audit_snapshots(rows, [first, last])
        for samples, reason in [([last], "RECOVERY_INCOMPLETE"), ([first], "RECOVERY_INCOMPLETE"),
                                ([first, dict(last, utcMs=1000)], "RECOVERY_AFTER_DEADLINE"),
                                ([first, dict(last, snap=[done[0], done[0]])], "RECOVERY_MISMATCH"),
                                ([first, last, dict(first, utcMs=950)], "RECOVERY_MISMATCH")]:
            with self.assertRaisesRegex(p.Stop, reason):
                audit.audit_snapshots(rows, samples)

    def test_tool_execution_cannot_precede_its_own_extraction(self):
        row = dict(jobId="j", requestId="r", ops=1, turns=2, uploadCount=0)
        binding = dict(windowId=1, tabId=2, generation=3)
        phases = [dict(binding, phase="prepare", seq=1)]
        for turn in (1, 2):
            for name in ["submit", "ack", "first_reply", "extract"] + (["tool_start", "tool_complete"] if turn == 1 else []):
                phases.append(dict(seq=len(phases)+1, turn=turn, phase=name))
        receipt = dict(jobId="j", requestId="r", status="completed", phases=phases)
        audit.audit_phases(row, binding, receipt)
        phases[4]["phase"], phases[5]["phase"] = phases[5]["phase"], phases[4]["phase"]
        with self.assertRaisesRegex(p.Stop, "TURN_PHASE_MISMATCH"):
            audit.audit_phases(row, binding, receipt)

    def test_reuse_controls_need_an_actual_recycled_tab_and_new_generation(self):
        plan = p.manifest(p.options(["--suite", "prompt"]))
        plan.update(suite="reuse", waves=plan["waves"][:4], workerStarts=["cold", "warm", "warm", "cold"])
        rows, observations, starts = [], [], {}
        for i, wave in enumerate(plan["waves"]):
            case = wave["cases"][0]
            case.update(load="echo44", promptChars=44)
            case["promptSha256"] = p.digest(p.material(case)[0].encode())
            key = str(i)
            rows.append(dict(requestId=key, wave=wave["wave"], config={}, elapsedMs=100+i, load="echo44"))
            starts[key] = dict(windowId=1 if i < 3 else 2, tabId=10 if i < 3 else 11, generation=i+1)
            observations.append(dict(starts[key], requestId=key, mode=plan["workerStarts"][i], before=[1] if i in (1,2) else []))
        stats = audit.audit_controls(plan, rows, observations, starts)
        self.assertEqual(stats["echo44:warm"]["n"], 2)
        for field, value in [("tabId", 20), ("generation", 1)]:
            observations[1][field] = starts["1"][field] = value
            with self.assertRaisesRegex(p.Stop, "WARM_START_MISMATCH"):
                audit.audit_controls(plan, rows, observations, starts)
            observations[1][field] = starts["1"][field] = 10 if field == "tabId" else 2

    def test_reply_wait_peak_excludes_local_tools_and_touching_intervals(self):
        def job(*pairs):
            return dict(phases=[dict(phase=name, timestamp=f"2026-01-01T00:00:{sec:02d}Z")
                                for pair in pairs for name, sec in zip(("ack", "extract"), pair)])
        first = job((1, 5), (10, 20))
        gap = job((5, 10))
        self.assertEqual(audit.reply_wait_peak([first, gap]), 1)
        self.assertEqual(audit.reply_wait_peak([first, gap, job((7, 11))]), 2)
        with self.assertRaisesRegex(p.Stop, "TURN_PHASE_MISMATCH"):
            audit.reply_wait_peak([job((7, 4))])

    def test_sampling_peak_alone_cannot_prove_eight_active_workers(self):
        from datetime import timedelta
        args = ["--suite", "gradient", "--lanes", "4", "--target", "a:p:auto", "--target", "b:q:auto"]
        plan = p.manifest(p.options(args))
        rows = [dict(wave=1, completeWave=True, peakInFlight=8) for _ in range(8)]
        spans = [(timedelta(seconds=i), timedelta(seconds=i+8)) for i in range(8)]
        self.assertEqual(audit.wave_overlap(plan, rows, {1: spans}), [1000])
        spans[-1] = (timedelta(seconds=8), timedelta(seconds=16))
        with self.assertRaisesRegex(p.Stop, "NO_WORKER_OVERLAP"):
            audit.wave_overlap(plan, rows, {1: spans})

    def test_later_or_still_running_baseline_cannot_qualify_an_earlier_wave(self):
        cfg = dict(accountId="a", profileId="p")
        base = dict(config=cfg, cohort="c", suite="gradient", load="echo44", topology="1x1", lane=1,
                    admitted=True, code="OK", completeWave=True, peakInFlight=1, peakGeneratingSampled=1,
                    waveMs=100, elapsedMs=90)
        screen = dict(base, suite="screen", wave=1, runId="initial", startedUnixMs=0)
        single = [dict(base, wave=i, runId="single", startedUnixMs=100*i) for i in (1, 2, 3)]
        multi = dict(base, wave=1, runId="multi", topology="1x2", startedUnixMs=400)
        audit.audit_ladder([multi, *single, screen], "1x2", ["p"])
        for start in (150, 399):
            with self.assertRaisesRegex(p.Stop, "LOWER_TIER_REQUIRED"):
                audit.audit_ladder([screen, *single, dict(multi, startedUnixMs=start)], "1x2", ["p"])

    def test_capacity_replays_every_profile_and_load_without_pooling_lanes(self):
        cfgs = [dict(accountId="a"+pid, profileId=pid) for pid in ("p", "q")]
        cohort = p.digest(p.encode(cfgs).encode())
        rows = []
        for load in p.LOADS:
            for i in range(6):
                for cfg in cfgs:
                    for lane in range(1, 5):
                        rows.append(dict(config=cfg, cohort=cohort, suite="gradient", load=load, topology="2x4",
                                         startedUnixMs=(i//3)*3600000, runId=f"{load}-{i//3}", wave=i%3+1, lane=lane,
                                         admitted=True, code="OK", peakInFlight=8, completeWave=True, waveMs=60,
                                         elapsedMs=50, peakGeneratingSampled=5, requestId=str(len(rows)), jobId=str(len(rows))))
        def release(group):
            return audit.capacity(group, "2x4", ["p", "q"])
        self.assertEqual(len(release(rows)["cumulative"]), 12)
        for group, reason in [(rows[:-8], "INCOMPLETE_WAVE"), (rows[:-9], "INCOMPLETE_WAVE"),
                              (rows[:-48], "INCOMPLETE_LOADS"), (rows[:-16], "INSUFFICIENT_EVIDENCE")]:
            if len(group) == len(rows)-8:
                group = group + [dict(r, lane=1) for r in rows[-8:]]
            with self.assertRaisesRegex(p.Stop, reason):
                release(group)
        rows[-1]["code"] = "STALE_REPLY"
        with self.assertRaisesRegex(p.Stop, "BUILD_FROZEN"):
            release(rows)

    def test_release_requires_two_windows_and_zero_hard_errors(self):
        rows = [dict(config={}, cohort="ab", suite="gradient", load="echo44", topology="4x2", admitted=True,
                     startedUnixMs=i//10*3600000, runId="a", wave=i//2, code="OK", peakInFlight=8,
                     waveMs=50, elapsedMs=40, completeWave=True, peakGeneratingSampled=4) for i in range(20)]
        self.assertFalse(p.stats(rows)["releaseEligible"])
        for row in rows[10:]:
            row["runId"] = "b"
        rows[0].update(code="INEXACT_REPLY", completeWave=False)
        self.assertTrue(p.stats(rows)["releaseEligible"])
        rows[0].update(code="STALE_REPLY")
        self.assertFalse(p.stats(rows)["releaseEligible"])


if __name__ == "__main__":
    unittest.main()
