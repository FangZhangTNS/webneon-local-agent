"""Replay the Windows CLI against synthetic loopback IPC, without a desktop or account."""

import argparse
import hashlib
import json
import os
import secrets
import shutil
import subprocess
import sys
import tempfile
import threading
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path


ROOT = Path(__file__).resolve().parents[1]
FIXTURES = ROOT / 'cmd/wla/testdata/legacy'


def check(condition, message):
    if not condition:
        raise AssertionError(message)


def isolated_env(home):
    home.mkdir(parents=True, exist_ok=True)
    env = {k: os.environ[k] for k in ('SystemRoot', 'WINDIR', 'COMSPEC', 'PATHEXT') if k in os.environ}
    env.update({k: str(home) for k in ('HOME', 'USERPROFILE', 'LOCALAPPDATA', 'APPDATA', 'TMP', 'TEMP')})
    env.update(WLA_HOME=str(home / 'config'), WLA_DISABLE_PI_HOME='1',
               WLA_DATA_DIR=str(home / 'data'), WLA_STATE_DIR=str(home / 'data'))
    (home / 'data').mkdir(exist_ok=True)
    return env


def invoke(exe, args, cwd, env, stdin=''):
    # If the health check fails, EnsureRunning must never find the bundled desktop.
    return subprocess.run([exe, '--desktop-exe', exe, *args], cwd=cwd, env=env,
                          input=stdin.encode(), capture_output=True, timeout=10,
                          creationflags=subprocess.CREATE_NO_WINDOW)


@contextmanager
def mock_ipc(home, replies):
    token = secrets.token_hex(16)
    calls = []
    requests = []

    class Handler(BaseHTTPRequestHandler):
        timeout = 3

        def log_message(self, *args):
            pass

        def do_GET(self):
            calls.append(self.path)
            if self.headers.get('X-WLA-Token') != token:
                self.send_error(403)
                return
            if self.path == '/health':
                reply = {'data': {'product': 'webllm-local-agent', 'status': 'ok', 'cliContract': 'v1', 'agentRulesOption': True}}
            elif self.path == '/api/ext/status':
                reply = {'data': {'connected': False}}
            else:
                raw = self.rfile.read(int(self.headers.get('Content-Length', 0)))
                request = {'method': self.command, 'path': self.path}
                if raw:
                    request['body'] = json.loads(raw)
                requests.append(request)
                if len(requests) > len(replies):
                    self.send_error(404)
                    return
                reply = replies[len(requests) - 1]
                if callable(reply):
                    reply = reply(request)
                if reply.get('disconnect'):
                    self.close_connection = True
                    return
            status = reply.get('status', 200)
            payload = {'ok': status < 400, 'data': reply['data']}
            if 'error' in reply:
                payload['error'] = reply['error']
            body = json.dumps(payload).encode()
            self.send_response(status)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        do_POST = do_GET

    with HTTPServer(('127.0.0.1', 0), Handler) as server:
        runtime = {'pid': os.getpid(), 'addr': '127.0.0.1:%d' % server.server_port, 'token': token}
        (home / 'data/runtime.json').write_text(json.dumps(runtime), encoding='utf-8')
        worker = threading.Thread(target=server.serve_forever, args=(0.02,), daemon=True)
        worker.start()
        try:
            yield requests, calls
        finally:
            server.shutdown()
            worker.join()


def replay(exe, case, cwd, env):
    args = [arg.replace('$CWD', str(cwd)) for arg in case['args']]
    with mock_ipc(cwd, case['replies']) as (requests, _):
        result = invoke(exe, args, cwd, env, case.get('stdin', ''))
    stdout = result.stdout.decode()
    if case.get('json'):
        stdout = json.loads(stdout)
        # A snapshot from an older service has no journal cursor. The new CLI may emit its zero value.
        if case['name'] in ('jobs-status-full', 'jobs-wait-failure'):
            snapshot = stdout.get('data', stdout)
            cursor = snapshot.pop('lastSeq', 0)
            check(type(cursor) is int and cursor == 0, 'unexpected legacy cursor')
    requests = json.loads(json.dumps(requests).replace(json.dumps(str(cwd))[1:-1], '$CWD'))
    return {'exit': result.returncode, 'stdout': stdout, 'stderr': result.stderr.decode(), 'requests': requests}


def replay_legacy(exe):
    cases = json.loads((FIXTURES / 'cases.json').read_text(encoding='utf-8'))
    check(len(cases) >= 8, 'incomplete legacy fixtures')
    with tempfile.TemporaryDirectory(prefix='wla replay ') as tmp:
        # The CLI expands 8.3 aliases in the workspace root but preserves them in attachment paths.
        cwd = Path(tmp).resolve(strict=True)
        env = isolated_env(cwd)
        (cwd / 'input file.md').write_text('fixture', encoding='utf-8')
        for case in cases:
            actual = replay(exe, case, cwd, env)
            check(json.dumps(actual, sort_keys=True) == json.dumps(case['expected'], sort_keys=True),
                  f"{case['name']} mismatch: {actual!r}")
            print('PASS legacy:', case['name'])

        (cwd / 'src').mkdir()
        for root, flags, reply in [('.', [], {'summary': 'ok'}),
                                   ('src', ['--async', '--request-id', 'legacy'], {'id': 'job-1'})]:
            args = ['--json', 'run', '--root', root, '--out-report', 'result.md', *flags, 'review']
            with mock_ipc(cwd, [{'data': reply}]) as (requests, _):
                preview = invoke(exe, [*args, '--dry-run'], cwd, env)
                result = invoke(exe, args, cwd, env)
            check(preview.returncode == result.returncode == 0 and json.loads(result.stdout) == reply
                  and len(requests) == 1 and requests[0]['path'] == '/api/bridge/run', 'legacy run shape changed')
            for body in (json.loads(preview.stdout), requests[0]['body']):
                check(Path(body['root']) == cwd / root and Path(body['outReport']) == cwd / 'result.md'
                      and body['async'] is bool(flags), 'legacy run paths depend on the service directory')
        print('PASS legacy: relative workspace and report paths match preview')

        for spec, total, indices in [('19-21', 40, [19, 20, 21]), ('19', 40, [19]),
                                     ('19-99', 21, [19, 20]), ('', 203, [201, 202])]:
            steps = [dict(op='read', ok=True, command='a.txt' if i % 2 else '') for i in indices]
            job = dict(id='job-42', status='completed', steps=steps, stepCount=total)
            with mock_ipc(cwd, [{'data': job}]) as (requests, _):
                flags = ['--steps', spec] if spec else []
                result = invoke(exe, ['jobs', 'status', 'job-42', *flags], cwd, env)
            labels = [line.split()[0] for line in result.stdout.decode().splitlines() if line.startswith('  #')]
            check(result.returncode == 0 and labels == [f'#{i}' for i in indices] and len(requests) == 1,
                  f'wrong absolute step labels for {spec}: {labels}')
        print('PASS CLI: absolute step numbers for slices and retained tails')


def contract(exe, cwd, env, args, code=0):
    result = invoke(exe, ['--contract', 'v1', *args], cwd, env)
    check(result.returncode == code, f'{args}: exit {result.returncode}, {result.stdout!r}, {result.stderr!r}')
    doc = json.loads(result.stdout.decode())
    check(doc['schemaVersion'] == 'v1' and doc['ok'] is (code == 0) and 'data' in doc,
          f'{args}: invalid envelope')
    if code:
        check(all(doc['error'][key] for key in ('code', 'stage', 'retryScope', 'nextAction')), 'incomplete error')
    else:
        check(doc['error'] is None, f'{args}: unexpected error')
    return doc


def verify_contract(exe):
    with tempfile.TemporaryDirectory(prefix='wla contract ') as tmp:
        cwd = Path(tmp) / 'workspace \u6d4b\u8bd5'
        env = isolated_env(cwd)
        zh = dict(env, WLA_LANG='zh-CN')
        check('\u5feb\u901f\u5165\u95e8' in invoke(exe, ['help'], cwd, zh).stdout.decode(), 'missing Chinese setup help')
        init = invoke(exe, ['init'], cwd, zh)
        check(init.returncode and 'SERVICE_OFFLINE \u672c\u5730\u670d\u52a1' in init.stderr.decode(), 'missing Chinese startup guidance')
        for args in (['--json', 'init'], ['--contract', 'v1', 'doctor', '--ready'], ['--json', 'help']):
            original, localized = (invoke(exe, args, cwd, e) for e in (env, zh))
            check((original.returncode, original.stdout, original.stderr) == (localized.returncode, localized.stdout, localized.stderr),
                  f'language changed machine output: {args}')
        print('PASS CLI: Chinese setup help, unchanged JSON and v1 output')
        offline = contract(exe, cwd, env, ['--non-interactive', 'jobs', 'list'], 3)
        check(offline['error']['code'] == 'SERVICE_OFFLINE', 'wrong offline error')
        check(not any((cwd / 'data').iterdir()), 'offline call created runtime state')
        attachment = cwd / 'input file.md'
        attachment.write_bytes(b'fixture')
        with mock_ipc(cwd, []) as (_, calls):
            info = contract(exe, cwd, env, ['version'])['data']
            check(info['cli'] == 'wla' and info['version'], 'missing CLI version')
            preview = contract(exe, cwd, env, ['run', '--preset', 'review', '--dry-run', '--budget', '2m',
                                               '--file', attachment.name, '--', '--json'])['data']
            check(preview['dryRun'] and preview['preset'] == 'review' and preview['readOnly']
                  and preview['restrictRoot'] and preview['budgetMs'] == 120000, 'wrong preview policy')
            check(preview['prompt']['sha256'] == hashlib.sha256(b'--json').hexdigest(), 'literal flag lost')
            file = preview['attachments'][0]
            check(Path(file['path']) == attachment and file['sha256'] == hashlib.sha256(b'fixture').hexdigest(),
                  'incorrect file manifest')
            invalid = contract(exe, cwd, env, ['run', '--dry-run', '--budget', 'bad', 'review'], 2)
            check(invalid['error']['code'] == 'INVALID_DURATION', 'wrong duration error')
            check(not calls, f'offline commands made IPC calls: {calls}')
            check(not (cwd / 'data/receipts').exists(), 'preview created a receipt')
        print('PASS v1: version, offline, dry-run, invalid input')

        for flags in (['--file','a/report.txt','--file','b/report.txt'],
                      ['--file','a/music.flac','--file','b/music.wav','--transcode-audio','mp3'],
                      ['--file','a/wla-pack.md','--pack',attachment.name]):
            doc = contract(exe, cwd, env, ['run','--dry-run',*flags,'compare'], 2)
            check('UPLOAD_DUPLICATE' in doc['error']['message'], 'duplicate browser upload name accepted')
        print('PASS v1: upload names checked before reading, packing or transcoding')

        for flags, expected in [([], False), (['--with-agents'], True)]:
            for preset in ['', 'ask', 'review', 'edit', 'shell']:
                args = ['--preset', preset] if preset else []
                plan = contract(exe, cwd, env, ['run', '--dry-run', *args, *flags, 'inspect'])['data']
                check(plan['context']['agentsMd'] is expected and plan['withAgents'] is expected
                      and plan['context']['bootstrap'] == (preset in ('', 'shell'))
                      and ('sh' in (plan['tools'] or [])) == (preset in ('', 'shell')), 'rule mode changed tools')
            for prefix, reply in [(['ask', '--project', 'demo'], {'assistantMessage': {'content': 'ok'}}),
                                  (['chat', '--project', 'demo'], {'assistantMessage': {'content': 'ok'}}),
                                  (['run'], {'summary': 'ok'}), (['subagent', 'spawn'], {'summary': 'ok'})]:
                lookup = [{'data': {'projects': []}}] if '--project' in prefix else []
                with mock_ipc(cwd, [*lookup, {'data': reply}]) as (calls, _):
                    result = invoke(exe, [*prefix, *flags, 'inspect'], cwd, env)
                    check(result.returncode == 0 and len(calls) == 1+len(lookup) and calls[-1]['body']['withAgents'] is expected
                          and not calls[-1]['body'].get('clean'), f'{prefix}: wrong rule mode')
        print('PASS CLI: explicit rule selection on run, chat, ask and subagent spawn')

        projects = {'data': {'projects': [dict(id='project-b', name='Project B', defaultMode='sandbox')]}}
        sessions = [dict(room='a', actor='other', updatedAt='2026-01-03T00:00:00Z'),
                    dict(room='project-b', actor='pinned', pinned=True, updatedAt='2026-01-01T00:00:00Z'),
                    dict(room='project-b', actor='recent', updatedAt='2026-01-02T00:00:00Z')]
        for action in ('--abort', '--history', 'prompt'):
            args = ['chat', '-c', '--project', 'Project B', action]
            with mock_ipc(cwd, [projects, {'data': {'sessions': sessions[:1]}}]) as (calls, _):
                result = invoke(exe, args, cwd, env)
                check(result.returncode and len(calls) == 2 and b'SESSION_NOT_FOUND' in result.stderr, 'cross-project fallback')
        with mock_ipc(cwd, [projects, {'data': {'sessions': sessions}}, {'data': {}}]) as (calls, _):
            result = invoke(exe, ['ask', '--project', 'Project B', '-c', '--abort'], cwd, env)
            check(result.returncode == 0 and calls[-1]['body'] == {'room':'project-b', 'actor':'recent'}, 'wrong session selected')
        print('PASS CLI: scoped continuation, canonical ID and most recent session')

        mount = cwd / 'mount'
        mount.mkdir()
        for action in ('add', 'rm'):
            saved = contract(exe, cwd, env, ['skill', 'roots', action, './mount'])['data']
            check(Path(saved['path']) == mount, 'relative mount not normalized')
            listing = contract(exe, cwd.parent, env, ['skill', 'roots', 'list'])['data']
            check((str(mount) in listing['resolvedRoots']) == (action == 'add'), 'skill roots differ across directories')
        print('PASS CLI: v1 skill root changes and cross-directory resolution')

        with mock_ipc(cwd, [{'disconnect': True}]) as (requests, _):
            doc = contract(exe, cwd, env, ['run', '--async', '--request-id', 'request-42', 'review'], 6)
            check(doc['error']['code'] == 'SUBMIT_UNKNOWN' and doc['data']['requestId'] == 'request-42',
                  'lost request ID on disconnect')
            check(len(requests) == 1 and requests[0]['method'] == 'POST'
                  and requests[0]['path'] == '/api/bridge/run', 'wrong call count after disconnect')
            receipts = list((cwd / 'data/receipts').glob('*.json'))
            check(len(receipts) == 1 and json.loads(receipts[0].read_bytes())['requestId'] == 'request-42',
                  'missing durable submission receipt')
        print('PASS v1: lost acknowledgement, one POST and one receipt')

        failure = {'id': 'job-42', 'status': 'failed', 'errorCode': 'SUBMIT_UNKNOWN',
                   'error': 'lost acknowledgement', 'stage': 'SUBMIT', 'mayHaveSubmitted': True}
        with mock_ipc(cwd, [{'data': failure}]) as (requests, _):
            doc = contract(exe, cwd, env, ['jobs', 'wait', 'job-42'], 6)
            check(doc['error']['code'] == 'SUBMIT_UNKNOWN' and doc['error']['retryScope'] == 'observe'
                  and doc['data']['id'] == 'job-42', 'lost uncertain submission status')
            check(len(requests) == 1 and requests[0]['method'] == 'GET', 'unexpected replay after failure')
        print('PASS v1: uncertain submission is observation-only')

        running = {'id': 'job-42', 'requestId': 'request-42', 'status': 'running'}
        with mock_ipc(cwd, [{'data': running}]) as (requests, _):
            doc = contract(exe, cwd, env, ['jobs', 'wait', '--request-id', 'request-42', '--wait-timeout', '250ms'], 4)
            check(doc['error']['code'] == 'WAIT_TIMEOUT' and doc['error']['retryScope'] == 'observe'
                  and doc['data']['id'] == 'job-42', 'timeout lost the running job')
            check(requests == [{'method': 'GET', 'path': '/api/bridge/jobs/status?requestId=request-42'}],
                  'timeout must not cancel or submit')
        print('PASS v1: wait timeout only ends observation')

        events = [{'jobId': 'job-42', 'seq': i, 'type': 'phase', 'time': '2026-01-01T00:00:00Z',
                   'data': {'phase': phase}} for i, phase in enumerate(('observe', 'done'), 3)]
        pages = [{'data': {'id': 'job-42', 'status': 'completed', 'nextSeq': row['seq'],
                           'hasMore': row['seq'] == 3, 'events': [row]}} for row in events]
        with mock_ipc(cwd, pages) as (requests, _):
            result = invoke(exe, ['--contract', 'v1', 'jobs', 'logs', '--jsonl', '--since', '2', 'job-42'], cwd, env)
            check(result.returncode == 0 and [json.loads(line) for line in result.stdout.decode().splitlines()] == events,
                  'incorrect JSONL event stream')
            check(requests == [{'method': 'GET', 'path': f'/api/bridge/jobs/events?id=job-42&since={n}'}
                               for n in (2, 3)], 'incorrect event cursor')
        print('PASS v1: JSONL cursor and pagination')
        gap = {'status': 409, 'data': {'id': 'job-42', 'earliestSeq': 9},
               'error': {'code': 'EVENT_GAP', 'message': 'missing prefix'}}
        with mock_ipc(cwd, [gap]) as (requests, _):
            result = invoke(exe, ['--contract', 'v1', 'jobs', 'logs', '--jsonl', 'job-42'], cwd, env)
            doc = json.loads(result.stderr)
            check(result.returncode == 1 and not result.stdout and doc['data']['earliestSeq'] == 9
                  and doc['error']['code'] == 'EVENT_GAP', 'gap must not fabricate an event')
        unknown = dict(running, status='unknown', causeCode='OP_INTERRUPTED', reviewRequired=True,
                       errorCode='JOB_STATE_UNKNOWN', detail='x' * 1600, lastSeq=123)
        interrupted = {'status': 409, 'data': unknown, 'error': {'code': 'JOB_STATE_UNKNOWN'}}
        selector = ['--request-id', 'request-42']
        for sub in ('get', 'wait'):
            with mock_ipc(cwd, [interrupted]) as (requests, _):
                doc = contract(exe, cwd, env, ['jobs', sub, *selector], 6)
                check(doc['data']['lastSeq'] == 123 and doc['data']['detail'] == unknown['detail']
                      and len(requests) == 1, 'unknown job lost evidence')
        recovery = dict(events[0], seq=123, type='recovery', data={'status': 'unknown'})
        page = dict(id='job-42', status='unknown', nextSeq=123, events=[recovery])
        logs = dict(id='job-42', status='unknown', nextSeq=1, logs=[dict(seq=1, stream='phase', message='prepare')])
        with mock_ipc(cwd, [interrupted, {'data': page}, interrupted, {'data': logs}]) as (requests, _):
            result = invoke(exe, ['--contract', 'v1', 'jobs', 'logs', *selector, '--since', '122', '--jsonl'], cwd, env)
            check(result.returncode == 0 and not result.stderr and json.loads(result.stdout) == recovery,
                  'unknown job lost its recovery event')
            doc = contract(exe, cwd, env, ['jobs', 'logs', *selector])
            check(doc['data']['logs'][0]['message'] == 'prepare' and len(requests) == 4
                  and all(r['method'] == 'GET' for r in requests)
                  and requests[1]['path'] == '/api/bridge/jobs/events?id=job-42&since=122'
                  and requests[3]['path'] == '/api/bridge/jobs/logs?id=job-42&since=0', 'incorrect recovery lookup')
        for invalid in (dict(unknown, requestId='another'), dict(unknown, id=''), dict(unknown, status='running')):
            with mock_ipc(cwd, [dict(interrupted, data=invalid)]) as (requests, _):
                result = invoke(exe, ['--contract', 'v1', 'jobs', 'logs', *selector, '--jsonl'], cwd, env)
                check(result.returncode == 6 and not result.stdout and len(requests) == 1
                      and json.loads(result.stderr)['error']['code'] == 'JOB_STATE_UNKNOWN', 'unverified journal lookup')
        with mock_ipc(cwd, [{'data': failure}, {'data': dict(running, status='completed', resultOmitted=True)},
                            {'status': 410, 'data': None, 'error': {'code': 'JOB_EXPIRED'}}]):
            check(contract(exe, cwd, env, ['jobs', 'get', 'job-42'])['data']['status'] == 'failed', 'get failed job')
            for sub, code in [('wait', 'RESULT_NOT_RETAINED'), ('get', 'JOB_EXPIRED')]:
                check(contract(exe, cwd, env, ['jobs', sub, 'job-42'], 1)['error']['code'] == code, code)
        print('PASS v1: event gap, unknown receipt, failed, omitted and expired results')

        resume = ['jobs', 'resume', '--async=false', '--prompt', 'continue', '--out-report', 'next.md', 'old']
        with mock_ipc(cwd, [{'data': {'id': 'child', 'status': 'running'}},
                            {'data': {'id': 'child', 'status': 'completed', 'result': {'summary': 'ok'}}}]) as (requests, _):
            reply = contract(exe, cwd, env, resume)
            check(reply['data']['summary'] == 'ok' and len(requests) == 2 and requests[0]['body']['async'] is True
                  and Path(requests[0]['body']['outReport']) == cwd / 'next.md'
                  and requests[1]['method'] == 'GET' and 'id=child' in requests[1]['path'], 'resume did not detach or pin observation')
        with mock_ipc(cwd, [{'disconnect': True}]) as (requests, _):
            doc = contract(exe, cwd, env, resume, 6)
            check(doc['error']['code'] == 'SUBMIT_UNKNOWN' and len(requests) == 1, 'resume repeated a lost acknowledgement')
        print('PASS resume: detached admission, caller report path and lost acknowledgement')

        binary = cwd / 'artifact.bin'
        binary.write_bytes(b'\xff\x01')
        ref = dict(destPath=binary.name, bytes=2, sha256=hashlib.sha256(binary.read_bytes()).hexdigest())
        job = dict(running, root=str(cwd), status='completed', result={'summary': 'summary', 'report': 'report\n'},
                   steps=[dict(op='save_from_sandbox', ok=True, output=json.dumps(ref)),
                          dict(op='read', status='not_started', output='null')], stepCount=2)
        dest = cwd / 'copy \u6587.bin'
        args = ['jobs', 'artifacts', '--request-id', 'request-42', '--export', 'web-0.bin', '--out', str(dest)]
        for path, allowed in [(binary, True), (cwd.parent / 'outside.bin', False)]:
            ssh = dict(job, steps=[dict(op='save_from_sandbox', ok=True, output=json.dumps(dict(ref, destPath=path.as_posix())))], stepCount=1)
            with mock_ipc(cwd, [{'data': ssh}]):
                target = cwd / 'legacy-copy.bin'
                doc = contract(exe, cwd, env, [*args[:-1], str(target)], 0 if allowed else 1)
                if allowed:
                    check(target.read_bytes() == binary.read_bytes(), 'legacy SSH artifact bytes changed')
                else:
                    check(doc['error']['code'] == 'ARTIFACT_NOT_FOUND', 'outside artifact was advertised')
        with mock_ipc(cwd, [{'data': job}] * 3) as (requests, _):
            doc = contract(exe, cwd, env, args)
            check({a['name'] for a in doc['data']['artifacts']} == {'report.md', 'summary.txt', 'step-0.txt', 'web-0.bin'}
                  and dest.read_bytes() == binary.read_bytes(), 'artifact list or bytes incorrect')
            check(contract(exe, cwd, env, args, 1)['error']['code'] == 'EXPORT_FAILED', 'overwrote file')
            binary.write_bytes(b'XX')
            check(contract(exe, cwd, env, args, 1)['error']['code'] == 'ARTIFACT_CHANGED'
                  and dest.read_bytes() == b'\xff\x01' and all(r['method'] == 'GET' for r in requests), 'changed artifact')
        with mock_ipc(cwd, [{'data': {'ready': True, 'preset': 'review'}}]) as (requests, _):
            contract(exe, cwd, env, ['doctor', '--ready', '--preset', 'review'])
            check(len(requests) == 1 and requests[0]['method'] == 'GET'
                  and requests[0]['path'].startswith('/api/bridge/ready?'), 'readiness dispatched work')
        with subprocess.Popen([exe, '--contract', 'v1', 'help'], cwd=cwd, env=env,
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, bufsize=0,
                              creationflags=subprocess.CREATE_NO_WINDOW, pipesize=1) as proc:
            proc.stdout.close()
            check(proc.wait(timeout=10) != 0, 'closed output pipe was ignored')
        print('PASS v1: artifact integrity, no overwrite, read-only readiness and broken pipe')
        return info


def verify_examples(exe, folder):
    with tempfile.TemporaryDirectory(prefix='wla examples ') as tmp:
        cwd = Path(tmp) / 'workspace \u6d4b\u8bd5'
        env = isolated_env(cwd)
        env.update(WLA_EXE=str(exe), PYTHONUTF8='1', POWERSHELL_TELEMETRY_OPTOUT='1',
                   POWERSHELL_UPDATECHECK='Off', PATH=os.environ['PATH'])
        shutil.copyfile(folder / 'README.md', cwd / 'README.md')
        examples = folder / 'examples'
        tools = examples / 'tools'
        for name, code in [('review', 0), ('rejected', 2)]:
            contract(exe, cwd, env, ['tools', 'validate', '--preset', 'review', '--file', str(tools / (name+'.json'))], code)
        result = contract(exe, cwd, env, ['tools', 'call', 'read', '--input-file', str(tools / 'read.json')])
        check(result['data']['data']['endLine'] == 3, 'read example')
        def run(cmd, child_env=env):
            return subprocess.run(cmd, cwd=cwd, env=child_env, stdin=subprocess.DEVNULL, capture_output=True,
                                  timeout=18, creationflags=subprocess.CREATE_NO_WINDOW)
        pwsh = [shutil.which('pwsh'), '-NoProfile', '-NonInteractive', '-File']
        for name, prefix in [('review.py', [sys.executable, '-B']), ('review.mjs', [shutil.which('node')]),
                             ('review.ps1', pwsh), ('ask.ps1', pwsh)]:
            key = None
            def accept(req):
                nonlocal key
                key = req['body']['requestId']
                return {'data': dict(id='job-demo', requestId=key, status='running')}
            def complete(req):
                return {'data': dict(id='job-demo', requestId=key, status='completed', result={'summary': 'sample'})}
            cmd = [*prefix, examples / name]
            ready = {'data': {'ready': True, 'accountId': 'chosen', 'profileId': 'demo'}}
            pinned = dict(env, WLA_EXAMPLE_ACCOUNT='chosen')
            for scope in [env, pinned]:
                with mock_ipc(cwd, [ready, accept, complete]) as (requests, _):
                    r = run(cmd, scope)
                    check(r.returncode == 0 and r.stdout.strip() == b'sample' and key and
                          [x['method'] for x in requests] == ['GET', 'POST', 'GET'] and requests[1]['body']['nonInteractive']
                          and requests[1]['body']['accountId'] == 'chosen'
                          and ('accountId=chosen' in requests[0]['path']) == (scope is pinned),
                          f'{name} submit: {r.stdout!r} {r.stderr!r}')
            with mock_ipc(cwd, [ready]) as (requests, _):
                r = run(cmd, dict(env, WLA_EXAMPLE_ACCOUNT='other'))
                check(r.returncode != 0 and [x['method'] for x in requests] == ['GET']
                      and 'accountId=other' in requests[0]['path'], f'{name}: account mismatch was ignored')
            if name == 'ask.ps1':
                continue
            if name == 'review.py':
                saved, answer = 'key-\u4e2d\u6587', '\u4e2d\u6587\u6458\u8981'
                job = dict(id='job-demo', requestId=saved, status='completed', result={'lastReply': answer})
                with mock_ipc(cwd, [{'data': job}]) as (requests, _):
                    r = run([*cmd, saved], dict(env, PYTHONUTF8='0', PYTHONIOENCODING='cp1252:strict'))
                    check(r.returncode == 0 and r.stdout.strip() == answer.encode('utf-8')
                          and r.stderr.strip() == ('requestId: ' + saved).encode('utf-8')
                          and [x['method'] for x in requests] == ['GET'], 'Python redirected output is not UTF-8')
            with mock_ipc(cwd, [{'data': dict(id='job-demo', requestId=key, status='failed', errorCode='SUBMIT_UNKNOWN')}]) as (requests, _):
                r = run([*cmd, key])
                check(r.returncode == 6 and b'SUBMIT_UNKNOWN' in r.stderr and not r.stdout.strip()
                      and [x['method'] for x in requests] == ['GET'], f'{name} observe: {r.stderr!r}')
        print('PASS examples: ask, PowerShell, Python, Node, offline tool calls and rejected batch')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--exe', type=Path, required=True)
    parser.add_argument('--contract', action='store_true', help='also check the new v1 interface')
    args = parser.parse_args()
    exe = args.exe.resolve(strict=True)
    replay_legacy(exe)
    if args.contract:
        verify_contract(exe)
