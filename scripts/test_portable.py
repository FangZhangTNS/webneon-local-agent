"""Exercise a portable ZIP and optional previous ZIP; each needs an adjacent SHA256SUMS.txt."""

import argparse
import hashlib
import http.client
import json
import os
import shutil
import sqlite3
import subprocess
import tempfile
import threading
import time
import zipfile
from contextlib import closing, contextmanager
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path, PureWindowsPath

from test_cli_offline import ROOT, check, contract, invoke, isolated_env, mock_ipc, replay_legacy, verify_contract, verify_examples


EXTENSION = ('manifest.json', 'background.js', 'dom_contracts.js', 'dom_adapter.js', 'page_hook.js')
LOCALES = ('extension/_locales/en/messages.json', 'extension/_locales/zh_CN/messages.json')
HOST_SKILL = 'host-skills/webneon/SKILL.md'
HOST_REFS = tuple('host-skills/webneon/references/' + name + '.md' for name in ('setup', 'advanced', 'recovery'))
RELEASE_DOCS = ('README.zh-CN.md', 'RELEASE.md', 'SECURITY.md', 'SUPPORT.md', 'docs/host-agent.md', 'THIRD-PARTY-NOTICES.txt', HOST_SKILL,
                'Start WebNeon.cmd', *HOST_REFS)
REQUIRED = {
    'bin/wla.exe', 'bin/wla-desktop.exe', 'LICENSE', 'README.md',
    'skills/webllm-bridge/SKILL.md', 'skills/webllm-local-agent/SKILL.md',
    'extension/popup.html', 'extension/popup.js', *('extension/' + name for name in EXTENSION),
}


def unpack(archive, dest, current=False, require_guides=False):
    rows = (archive.parent / 'SHA256SUMS.txt').read_text(encoding='ascii').splitlines()
    sums = [row.split()[0] for row in rows if row.split()[1:] == [archive.name]]
    with archive.open('rb') as f:
        check(sums == [hashlib.file_digest(f, 'sha256').hexdigest()], f'checksum mismatch: {archive.name}')
    with zipfile.ZipFile(archive) as z:
        names = set()
        for entry in z.infolist():
            name = entry.filename.replace('\\', '/').rstrip('/')
            path = PureWindowsPath(name)
            check(path.parts and not path.anchor and path.as_posix() == name and '..' not in path.parts
                  and ':' not in name and not any(p.endswith((' ', '.')) for p in path.parts),
                  f'invalid ZIP path: {name}')
            if entry.is_dir():
                continue
            check(name.casefold() not in names, f'duplicate ZIP file: {name}')
            names.add(name.casefold())
            check(name in REQUIRED or name in RELEASE_DOCS or name in LOCALES or name in ('wla.ico', 'docs/cli-contract.md', 'host-skills/webneon/LICENSE')
                  or name.startswith(('extension/icons/', 'examples/')), f'unexpected ZIP file: {name}')
            check(not name.lower().endswith(('.log', '.db', '.sqlite', '.pyc', '.env', 'runtime.json',
                                             'webllm-accounts.json', 'capacity.json')), f'private ZIP file: {name}')
        z.extractall(dest)
    for name in REQUIRED:
        check((dest / name).stat().st_size > 0, f'empty ZIP file: {name}')
    if current:
        for worker in ('webllm-bridge', 'webllm-local-agent'):
            manual = Path(worker) / 'SKILL.md'
            check((dest / 'skills' / manual).read_bytes() == (ROOT / 'skill' / manual).read_bytes(),
                  f'stale packaged worker manual: {worker}')
        notices = (dest / 'THIRD-PARTY-NOTICES.txt').read_text(encoding='utf8')
        for notice in ('Copyright (C) Microsoft Corporation', 'Vita Nuova Holdings', 'Developed at SunPro',
                       'Copyright (C) 2004 by Sun Microsystems'):
            check(notice in notices, f'missing embedded component notice: {notice}')
        manifest = json.loads((dest / 'extension/manifest.json').read_bytes())
        check(manifest['default_locale'] == 'en' and manifest['description'] == '__MSG_bridgeDescription__', 'extension locale fallback')
        for name in (*LOCALES, 'extension/popup.html', 'extension/popup.js'):
            check((dest / name).read_bytes() == (ROOT / name).read_bytes(), f'stale extension UI: {name}')
        en, zh = [json.loads((dest / name).read_bytes())['bridgeDescription']['message'] for name in LOCALES]
        check(en.isascii() and en and not zh.isascii(), 'missing translated extension description')
        skill_zip = archive.parent / 'webneon-skill.zip'
        sums = [line.split()[0] for line in rows if line.split()[1:] == [skill_zip.name]]
        check(sums == [hashlib.sha256(skill_zip.read_bytes()).hexdigest()], 'host skill checksum mismatch')
        with zipfile.ZipFile(skill_zip) as bundle:
            files = [e.filename for e in bundle.infolist() if not e.is_dir()]
            expected = ['webneon/LICENSE', 'webneon/SKILL.md', *(n.split('/', 1)[1] for n in HOST_REFS)]
            check(sorted(files) == sorted(expected), 'unexpected host skill layout')
            for item in files:
                check(bundle.read(item) == (dest / 'host-skills' / item).read_bytes(), 'host skill package differs')
        skill = (dest / HOST_SKILL).read_text(encoding='utf8').splitlines()
        check(skill[0:2] == ['---', 'name: webneon'] and skill[2].startswith('description: ') and skill[3] == '---'
              and len(skill[2]) <= 1037 and ': ' not in skill[2][13:], 'invalid host skill metadata')
        check(len('\n'.join(skill)) < 3800 and 'accounts list' not in '\n'.join(skill), 'host fast path expanded')
        check('Workers must never call `wla`' in '\n'.join(skill), 'missing host/worker boundary')
        setup = (dest / HOST_REFS[0]).read_text(encoding='utf8')
        for term in ['chrome://extensions', 'Load unpacked', 'data.extensionDir', 'manifest.json', 'EXT_NOT_CONNECTED',
                     'accounts scan --profile', 'Start WebNeon.cmd']:
            check(term in setup, f'missing setup guidance: {term}')
        for term in ['doctor --ready', '--with-agents', 'run --dry-run', 'run --async', 'jobs wait', 'SUBMIT_UNKNOWN',
                     *(p.split('webneon/')[1] for p in HOST_REFS)]:
            check(any(term in line for line in skill), f'missing host guidance: {term}')
        print('PASS standalone host skill: digest, layout, deployment and recovery guide')
        guides = ['README.md', 'LICENSE', *RELEASE_DOCS]
        if require_guides or (ROOT / 'docs/cli-contract.md').is_file():
            guides.append('docs/cli-contract.md')
        examples = [p for p in (ROOT / 'examples').rglob('*') if p.is_file()
                    and not {'__pycache__', 'node_modules', '.venv'}.intersection(p.parts)
                    and not p.name.startswith('.env') and p.suffix not in ('.pyc', '.log', '.db', '.sqlite')
                    and p.name not in ('runtime.json', 'webllm-accounts.json', 'capacity.json')]
        check(not require_guides or examples, 'missing CLI examples')
        for name in guides + [p.relative_to(ROOT) for p in examples]:
            check((ROOT / name).read_bytes() == (dest / name).read_bytes(), f'stale packaged file: {name}')
    print('PASS ZIP: checksum, layout, guides:', archive.name)


def check_version(folder, home, env):
    result = invoke(folder / 'bin/wla.exe', ['--json', 'version'], home, env)
    check(result.returncode == 0, 'version command failed')
    info = json.loads(result.stdout.decode())
    ext = folder / 'extension'
    manifest = json.loads((ext / 'manifest.json').read_text(encoding='utf-8'))
    check(info['expectedExtensionVersion'] == manifest['version'], 'extension version mismatch')
    for icon in manifest['icons'].values():
        check((ext / icon).is_file(), f'missing icon: {icon}')
    if info.get('expectedExtensionBuildId'):
        digest = hashlib.sha256(b''.join((ext / name).read_bytes() for name in EXTENSION))
        check(digest.hexdigest() == info['expectedExtensionBuildId'], 'extension build mismatch')
    return info


def api(runtime, path, method='GET'):
    with closing(http.client.HTTPConnection(runtime['addr'], timeout=3)) as client:
        client.request(method, path, headers={'X-WLA-Token': runtime['token']})
        response = client.getresponse()
        return response.status, json.loads(response.read())


@contextmanager
def packaged_service(folder, home, env, phase):
    info = check_version(folder, home, env)
    runtime_file = home / 'data/runtime.json'
    stale = None
    if phase == 'recovery':
        stale = runtime_file.read_bytes()
    else:
        check(not runtime_file.exists(), 'unexpected existing runtime')
    cmd = [folder / 'bin/wla.exe', 'serve', '--port', '0', '--ext-port=-1']
    with subprocess.Popen(cmd, env=env, cwd=home, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                          stderr=subprocess.DEVNULL, creationflags=subprocess.CREATE_NO_WINDOW) as process:
        try:
            deadline = time.monotonic() + 10
            while not runtime_file.exists() or runtime_file.read_bytes() == stale:
                check(process.poll() is None and time.monotonic() < deadline, f'{phase}: daemon did not start')
                time.sleep(0.05)
            runtime = json.loads(runtime_file.read_text(encoding='utf-8'))
            host, port = runtime['addr'].split(':')
            check(runtime['pid'] == process.pid and host == '127.0.0.1' and int(port) not in (0, 7543, 17325)
                  and not runtime.get('extPort') and runtime['token'], 'unexpected runtime identity')
            status, doc = api(runtime, '/health')
            health = doc['data']
            check(status == 200 and doc['ok'] and health['pid'] == process.pid and health['status'] == 'ok'
                  and health['version'] == info['version'] and not health['extConnected'], 'invalid daemon health')
            if phase == 'upgrade':
                check(health.get('cliContract') == 'v1', 'packaged daemon does not advertise v1')
            if phase in ('upgrade', 'rollback'):
                status, doc = api(runtime, '/api/bridge/jobs/status?id=job-offline')
                check(status == 409 and doc['error']['code'] == 'JOB_STATE_UNKNOWN', 'legacy receipt lost')
            yield info, process
            if phase == 'interruption':
                check(process.poll() is not None, 'expected an interrupted test service')
                return
            status, doc = api(runtime, '/api/quit', 'POST')
            check(status == 200 and doc['ok'] and process.wait(timeout=6) == 0, 'daemon did not quit')
        finally:
            if process.poll() is None:
                process.kill()
                process.wait(timeout=5)
    check(not runtime_file.exists(), 'daemon left a stale runtime')
    print(f"PASS {phase}: {info['version']} ({info['commit']})")


def smoke_start(folder, home, env, phase):
    with packaged_service(folder, home, env, phase) as (info, _):
        return info


def exercise_setup(folder, home):
    env = isolated_env(home)
    exe = folder / 'bin/wla.exe'
    alternate = home / 'extension override'
    shutil.copytree(folder / 'extension', alternate)
    env['WLA_EXTENSION_DIR'] = str(alternate)
    check(not (home / 'data/runtime.json').exists(), 'setup requires an empty home')
    check(contract(exe, home, env, ['--non-interactive', 'init'], 3)['data']['code'] == 'SERVICE_OFFLINE',
          'offline setup should report the missing service')
    with packaged_service(folder, home, env, 'first use'):
        opened = invoke(exe, ['open'], home, env)
        check(opened.returncode != 0 and b'DESKTOP_UNAVAILABLE' in opened.stderr, 'headless service claimed a visible window')
        runtime = json.loads((home / 'data/runtime.json').read_bytes())
        status, prefs = api(runtime, '/api/prefs')
        report = contract(exe, home, env, ['--non-interactive', 'init'], 3)['data']
        check(Path(report['extensionDir']).samefile(alternate) and Path(prefs['data']['extensionDir']).samefile(alternate),
              'CLI and desktop must honor the same service extension directory')
        check(status == 200 and Path(prefs['data']['cliPath']).samefile(exe)
              and Path(prefs['data']['hostSkillDir']).samefile(folder / 'host-skills/webneon'), 'wrong handoff paths')
        pool = contract(exe, home, env, ['--non-interactive', 'accounts', 'list'])['data']
        check(pool['stats']['healthy'] == pool['stats']['active'] == 0 and all(
            a['status'] == 'unverified' for a in pool['accounts']), 'fresh account was presented as ready')
        exported = contract(exe, home, env, ['accounts', 'export', '--show-emails'])
        backup = home / 'backup.json'
        backup.write_text(json.dumps(exported), encoding='utf8')
        imported = contract(exe, home, env, ['accounts', 'import', str(backup)])['data']
        check(imported['updated'] == len(pool['accounts']) > 0, 'v1 backup restored no accounts')
        backup.write_text('{"schemaVersion":"v1","ok":true,"data":{}}', encoding='utf8')
        check(contract(exe, home, env, ['accounts', 'import', str(backup)], 2)['error']['code'] == 'INVALID_INPUT',
              'accepted invalid backup')
        print('PASS account export: v1 round trip and invalid envelope rejection')
        check(contract(exe, home, env, ['jobs', 'list'])['data']['count'] == 0, 'setup sent a job')
    for cmd, data, expected in [
            (['profiles'], {'profiles': [{'connected': True, 'buildId': 'fixture', 'buildVerified': False}]},
             b'buildVerified=false buildId=fixture'),
            (['probe', 'test'], {'results': [{'signedIn': True, 'isNeon': True, 'error': 'ACCOUNT_MISMATCH'}]},
             b'error=ACCOUNT_MISMATCH'),
            (['scan'], {'discovered': [{'error': 'GEMINI_LOGIN_REQUIRED'}]}, b'error=GEMINI_LOGIN_REQUIRED')]:
        with mock_ipc(home, [{'data': data}]) as (requests, _):
            result = invoke(exe, ['accounts', *cmd], home, env)
            check(result.returncode == 0 and expected in result.stdout and len(requests) == 1, f'missing {cmd} diagnostic')
    print('PASS setup: shared extension override, profile build and per-account errors')
    with mock_ipc(home, [{'data': {'applied': True}}]) as (requests, _):
        result = subprocess.run([env['COMSPEC'], '/d', '/c', 'call', 'Start WebNeon.cmd'], cwd=folder, env=env,
                                input=b'\n', capture_output=True, timeout=12, creationflags=subprocess.CREATE_NO_WINDOW)
        check(result.returncode == 0 and len(requests) == 1 and requests[0]['path'] == '/api/window/mode'
              and requests[0]['body']['activate'], 'launcher must request a visible window')
    pwsh = shutil.which('pwsh')
    check(pwsh, 'PowerShell 7 required for host examples')
    other = home / 'other installation'
    other.mkdir()
    shutil.copyfile(exe, other / 'wla.exe')
    env['PATH'] = os.pathsep.join([str(other), str(Path(pwsh).parent), str(Path(env['SystemRoot']) / 'System32')])
    env['WLA_EXE'] = str(exe.resolve())
    env['POWERSHELL_UPDATECHECK'] = 'Off'
    env['POWERSHELL_TELEMETRY_OPTOUT'] = '1'
    blocks = [part.split('```')[0] for part in (folder / HOST_SKILL).read_text('utf8').split('```powershell\n')[1:]]
    check(len(blocks) == 4, 'review host examples after changing skill structure')
    (home / 'README.md').write_text('Example', encoding='utf8')
    ready = {'data': {'ready': True, 'accountId': 'example', 'profileId': 'default'}}
    ps = [pwsh, '-NoProfile', '-NonInteractive', '-Command']
    with mock_ipc(home, [ready]) as (requests, _):
        missing = subprocess.run([*ps, blocks[0]], cwd=home, env=env, capture_output=True, timeout=18,
                                 creationflags=subprocess.CREATE_NO_WINDOW)
        check(missing.returncode != 0 and b'Check setup' in missing.stderr and not requests,
              'host used PATH without a verified CLI path')
    preview = '\n'.join(['$wla = $env:WLA_EXE', blocks[0], 'if ($wla -ne $env:WLA_EXE) { exit 9 }', blocks[1]])
    with mock_ipc(home, [ready]) as (requests, _):
        result = subprocess.run([*ps, preview],
                                cwd=home, env=env, capture_output=True, timeout=18, creationflags=subprocess.CREATE_NO_WINDOW)
        check(result.returncode == 0 and b'"readOnly":true' in result.stdout and b'"accountId":"example"' in result.stdout
              and b'"agentsMd":false' in result.stdout and len(requests) == 1 and requests[0]['method'] == 'GET'
              and requests[0]['path'].startswith('/api/bridge/ready?'), 'host preview made unexpected calls or lost scope')
    pinned = "Set-StrictMode -Version Latest\n$accountId='example'\n$profileId='default'\n" + preview
    for account, profile, ok in [('example', 'default', True), ('other', 'default', False),
                                 ('example', 'other', False), ('example', '', False), ('', 'default', False)]:
        with mock_ipc(home, [{'data': {'ready': True, 'accountId': account, 'profileId': profile}}]) as (requests, _):
            result = subprocess.run([*ps, pinned], cwd=home, env=env, capture_output=True, timeout=18,
                                    creationflags=subprocess.CREATE_NO_WINDOW)
            check(len(requests) == 1 and requests[0]['method'] == 'GET' and 'accountId=example' in requests[0]['path'],
                  'host preflight lost the explicit account or submitted a job')
            check((result.returncode == 0) == ok and (b'"accountId":"example"' in result.stdout) == ok,
                  'host preflight must stop before preview if the account or profile changes')
    print('PASS first use: visible launch, clean pool, package paths, account and profile pins, zero submissions')


def exercise_agent_rules(folder, home):
    env = isolated_env(home)
    env['PATH'] = str(Path(shutil.which('pwsh')).parent)
    exe = folder / 'bin/wla.exe'
    marker = 'RULE_FIXTURE_42'
    (home / 'AGENTS.md').write_text(marker, encoding='utf-8')
    requests = []

    class Model(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_POST(self):
            requests.append(json.loads(self.rfile.read(int(self.headers['Content-Length']))))
            body = b'{"choices":[{"message":{"role":"assistant","content":"fixture answer"}}]}'
            self.send_response(200)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(body)))
            self.end_headers()
            self.wfile.write(body)

    with HTTPServer(('127.0.0.1', 0), Model) as model, packaged_service(folder, home, env, 'rules'):
        thread = threading.Thread(target=model.serve_forever, args=(0.02,), daemon=True)
        thread.start()
        try:
            contract(exe, home, env, ['provider', 'add', 'test-rules', '--kind', 'ollama', '--model', 'fixture',
                                      '--base-url', f'http://127.0.0.1:{model.server_port}/v1'])
            reads = {'list_files', 'stat_file', 'read_file', 'read_files', 'glob_files', 'search_files',
                     'preview_patch', 'check_patch'}
            edits = reads | {'write_file', 'append_file', 'edit_file', 'move_file', 'recycle_file'}
            tools = {'ask': set(), 'review': reads, 'edit': edits, 'shell': edits | {'shell'}}
            commands = [['run', '--preset', name] for name in tools]
            commands.extend([['chat', '--project', 'test', '--ephemeral'], ['subagent', 'spawn', '--cwd', str(home)]])
            for command in commands:
                preset = command[-1] if command[0] == 'run' else None
                pair = []
                for with_agents in (False, True):
                    flags = ['--with-agents'] if with_agents else []
                    before = len(requests)
                    if command[0] == 'run':
                        report = contract(exe, home, env, ['doctor', '--ready', '--provider', 'test-rules', '--preset', preset])['data']
                        plan = contract(exe, home, env, [*command, '--dry-run', '--provider', 'test-rules', *flags, 'host task'])['data']
                        check(report['ready'] and plan['context']['agentsMd'] == with_agents and marker not in str(plan)
                              and len(plan['tools']) == len(tools[preset]) and len(requests) == before,
                              f'{preset}: preview and readiness inconsistent')
                        if preset == 'shell':
                            check(plan['localShellDetected'], 'local PowerShell missing from preview')
                    result = invoke(exe, [*command, '--provider', 'test-rules', *flags, 'host task'], home, env)
                    check(result.returncode == 0 and len(requests) == before + 1,
                          f'{command}: expected a single model call, got exit {result.returncode}: {result.stderr[:200]!r}')
                    req = requests[-1]
                    text = '\n'.join(m.get('content', '') for m in req['messages'])
                    check((marker in text) == with_agents and 'host task' in text, f'{command}: wrong rule context')
                    if command[0] == 'run':
                        check({d['function']['name'] for d in req.get('tools', [])} == tools[preset],
                              f'{preset}: incorrect provider tools')
                    if command[0] != 'run' or preset == 'shell':
                        check('Registered Skills' in text, f'{command}: missing skills')
                    pair.append(req.get('tools'))
                check(pair[0] == pair[1], f'{command}: rule choice changed tool permissions')
        finally:
            model.shutdown()
            thread.join(timeout=5)
    print('PASS packaged rule selection: twelve local fixture calls, four exact tool sets')


def exercise_missing_shell(folder, home):
    env = isolated_env(home)
    exe = folder / 'bin/wla.exe'
    with packaged_service(folder, home, env, 'missing shell'):
        plan = contract(exe, home, env, ['run', '--dry-run', '--preset', 'shell', 'fixture'])['data']
        check(plan['localShellDetected'] is False, 'empty shell environment was not detected')
        contract(exe, home, env, ['provider', 'add', 'fixture', '--kind', 'ollama', '--model', 'fixture',
                                 '--base-url', 'http://127.0.0.1:1/v1'])
        for backend in [[], ['--provider', 'fixture']]:
            ready = contract(exe, home, env, ['doctor', '--ready', '--preset', 'shell', *backend], 3)['data']
            check(ready['code'] == 'SHELL_UNAVAILABLE' and ready['tools'] == [], 'false shell readiness')
            result = contract(exe, home, env, ['run', '--preset', 'shell', *backend, '--async', 'fixture'], 3)
            check(result['error']['code'] == 'SHELL_UNAVAILABLE', 'missing shell was silently downgraded')
        check(contract(exe, home, env, ['jobs', 'list'])['data']['count'] == 0,
              'unavailable shell created jobs')


def exercise_recovery(folder, home):
    env = isolated_env(home)
    env['WLA_JOB_RETAIN_EPHEMERAL'] = 'true'
    exe = folder / 'bin/wla.exe'
    requests, entered, release = [], threading.Event(), threading.Event()
    after_write, interrupted = threading.Event(), threading.Event()

    class Model(BaseHTTPRequestHandler):
        timeout = 8

        def log_message(self, *args):
            pass

        def do_POST(self):
            requests.append(json.loads(self.rfile.read(int(self.headers['Content-Length']))))
            if len(requests) == 4:
                after_write.set()
                interrupted.wait(10)
                return
            if len(requests) in (1, 3):
                entered.set()
                if not release.wait(10):
                    self.send_error(408)
                    return
                message = {'role': 'assistant', 'tool_calls': [{'id': 'op-1', 'type': 'function',
                           'function': {'name': 'append_file', 'arguments': json.dumps({'path': 'once.txt', 'content': 'once'})}}]}
            else:
                message = {'role': 'assistant', 'content': 'finished'}
            raw = json.dumps({'choices': [{'message': message}]}).encode()
            self.send_response(200)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

    args = ['run', '--provider', 'local-test', '--preset', 'edit', '--budget', '1m', '--request-id', 'once',
            '--out-report', 'result.md', '--non-interactive', 'Append once and finish']
    selector = ['--request-id', 'once']
    with HTTPServer(('127.0.0.1', 0), Model) as model:
        worker = threading.Thread(target=model.serve_forever, args=(0.02,), daemon=True)
        worker.start()
        try:
            with packaged_service(folder, home, env, 'fresh'):
                for setup in (['init'], ['doctor', '--ready', '--preset', 'ask']):
                    report = contract(exe, home, env, ['--non-interactive', *setup], 3)['data']
                    check(report['running'] and not report['ready'] and report['code'] == 'EXT_NOT_CONNECTED'
                          and Path(report['extensionDir']).samefile(folder / 'extension'),
                          f'{setup}: missing or incorrect portable extension path')
                jobs = contract(exe, home, env, ['--non-interactive', 'jobs', 'list'])['data']
                check(jobs['count'] == 0 and not (home / 'data/receipts').exists(), 'setup submitted a job')
                print('PASS setup: disconnected extension, portable path, no submission')
                contract(exe, home, env, ['provider', 'add', 'local-test', '--kind', 'ollama', '--model', 'fixture',
                                         '--base-url', f'http://127.0.0.1:{model.server_port}/v1'])
                contract(exe, home, env, ['doctor', '--ready', '--provider', 'local-test', '--preset', 'edit'])
                check(not requests, 'readiness contacted the model')
                with subprocess.Popen([exe, '--contract', 'v1', *args], env=env, cwd=home, stdin=subprocess.DEVNULL,
                                      stdout=subprocess.PIPE, stderr=subprocess.PIPE, creationflags=subprocess.CREATE_NO_WINDOW) as client:
                    try:
                        check(entered.wait(7) and client.poll() is None, 'synchronous client never reached provider')
                    finally:
                        if client.poll() is None:
                            client.kill()
                        client.wait(timeout=4)
                        release.set()
                done = contract(exe, home, env, ['jobs', 'wait', *selector, '--wait-timeout', '7s'])['data']
                check(done['opsExecuted'] == 1 and done['turn'] == 2 and done['result']['summary'] == 'finished'
                      and done['steps'][0]['status'] == 'completed', 'lost operation after client termination')
            with packaged_service(folder, home, env, 'restart'):
                old = contract(exe, home, env, ['jobs', 'get', *selector])['data']
                dup = contract(exe, home, env, [*args, '--async'])['data']
                check(old['id'] == done['id'] == dup['id'] and old['deadlineUnixMs'] == dup['deadlineUnixMs']
                      and old['lastSeq'] == done['lastSeq'] == dup['lastSeq'], 'duplicate reset history or deadline')
                contract(exe, home, env, ['jobs', 'artifacts', *selector, '--export', 'report.md', '--out', 'copy.md'])
                check((home / 'copy.md').read_bytes() == (home / 'result.md').read_bytes() == b'finished\n', 'report changed')
                stream = invoke(exe, ['--contract', 'v1', 'jobs', 'logs', *selector, '--jsonl'], home, env)
                events = [json.loads(line) for line in stream.stdout.splitlines()]
                check(stream.returncode == 0 and [e['seq'] for e in events] == list(range(1, done['lastSeq'] + 1))
                      and [e['data']['status'] for e in events if e['type'] == 'operation'] == ['started', 'completed']
                      and events[-1]['type'] == 'terminal', 'incomplete journal after restart')
            check(len(requests) == 2 and (home / 'once.txt').read_bytes() == b'once', 'repeated model call or write')
            print('PASS packaged recovery: terminated client, one write, restart, identical receipt, events and report')
            crash = [arg if arg != 'once' else 'interrupted' for arg in args] + ['--async']
            with packaged_service(folder, home, env, 'interruption') as (_, service):
                accepted = contract(exe, home, env, crash)['data']
                check(after_write.wait(7) and (home / 'once.txt').read_bytes() == b'onceonce', 'missing second job effect')
                service.kill()
                service.wait(timeout=5)
                interrupted.set()
            with packaged_service(folder, home, env, 'recovery'):
                for sub in ('get', 'wait'):
                    doc = contract(exe, home, env, ['jobs', sub, '--request-id', 'interrupted'], 6)
                    check(doc['error']['code'] == 'JOB_STATE_UNKNOWN' and doc['data']['reviewRequired']
                          and doc['data']['id'] == accepted['id'] and doc['data']['opsExecuted'] == 1,
                          'interrupted job missing or misattributed')
                doc = contract(exe, home, env, crash, 6)
                check(doc['error']['code'] == 'JOB_STATE_UNKNOWN' and doc['data']['id'] == accepted['id'],
                      'duplicate after crash did not return original identity')
                stream = invoke(exe, ['--contract', 'v1', 'jobs', 'logs', accepted['id'], '--jsonl'], home, env)
                events = [json.loads(line) for line in stream.stdout.splitlines()]
                check(stream.returncode == 0 and events[-1]['type'] == 'recovery' and
                      [e['data']['status'] for e in events if e['type'] == 'operation'] == ['started', 'completed'],
                      'recovery lost committed operation')
                by_key = invoke(exe, ['--contract', 'v1', '--non-interactive', 'jobs', 'logs',
                                      '--request-id', 'interrupted', '--jsonl'], home, env)
                check(by_key.returncode == 0 and not by_key.stderr and by_key.stdout == stream.stdout,
                      'recovered journal differs between job and request IDs')
        finally:
            release.set()
            interrupted.set()
            model.shutdown()
            worker.join(timeout=5)
    check(len(requests) == 4 and (home / 'once.txt').read_bytes() == b'onceonce', 'replayed after service crash')
    print('PASS service crash after write: original receipt, review state, no repeated call or write')
    return done['id'], accepted['id']


def retry_windows_lock(operation, *args):
    # Windows may briefly keep a mapped executable locked after process.wait().
    deadline = time.monotonic() + 5
    while True:
        try:
            return operation(*args)
        except PermissionError as exc:
            if getattr(exc, 'winerror', None) not in (5, 32) or time.monotonic() >= deadline:
                raise
            time.sleep(0.1)


@contextmanager
def portable_directory():
    sandbox = tempfile.TemporaryDirectory(prefix='wla portable ')
    try:
        yield sandbox.name
    finally:
        retry_windows_lock(sandbox.cleanup)


def lifecycle(archive, previous, require_guides):
    with portable_directory() as tmp:
        base = Path(tmp)
        home, active, upgrade, backup = (base / name for name in ('profile', 'app \u6d4b\u8bd5', 'candidate', 'backup'))
        env = isolated_env(home)
        unpack(previous or archive, active)
        unpack(archive, upgrade, current=True, require_guides=require_guides)
        old = smoke_start(active, home, env, 'install')
        # Seed a pre-journal receipt. Downgrades must retain the do-not-resubmit marker.
        database = home / 'data/wla.db'
        check(database.is_file(), 'daemon did not create SQLite state')
        key = 'bridge.request.' + hashlib.sha256(b'offline-request').hexdigest()
        value = 'job-offline:' + hashlib.sha256(b'offline-input').hexdigest()
        with closing(sqlite3.connect(database)) as db:
            db.execute('INSERT INTO meta_kv(key,value) VALUES (?,?)', (key, value))
            db.commit()
        retry_windows_lock(active.rename, backup)
        retry_windows_lock(upgrade.rename, active)
        new = smoke_start(active, home, env, 'upgrade')
        manifest = json.loads((active / 'extension/manifest.json').read_bytes())
        check(new['displayName'] == 'WebNeon' and new['release'] == manifest['version_name']
              and new['version'] == manifest['version'] and new['cli'] == 'wla', 'mismatched release identity')
        check(new.get('buildId') and new.get('expectedExtensionBuildId'), 'missing build IDs')
        if previous:
            check(old != new, 'previous ZIP must be a distinct build')
        else:
            print('Same-build portable replacement; use --previous-zip for cross-build verification.')
        exe = active / 'bin/wla.exe'
        exercise_setup(active, base / 'clean first use')
        replay_legacy(exe)
        check(verify_contract(exe)['buildId'] == new['buildId'], 'v1 build mismatch')
        if require_guides:
            verify_examples(exe, active)
        exercise_agent_rules(active, base / 'isolated rules')
        exercise_missing_shell(active, base / 'no shell')
        recovery = base / 'isolated recovery'
        completed, interrupted = exercise_recovery(active, recovery)
        retry_windows_lock(active.rename, upgrade)
        retry_windows_lock(backup.rename, active)
        check(smoke_start(active, home, env, 'rollback') == old, 'wrong rollback build')
        recovery_env = isolated_env(recovery)
        with packaged_service(active, recovery, recovery_env, 'downgrade'):
            runtime = json.loads((recovery / 'data/runtime.json').read_bytes())
            for job, expected in [(completed, 'completed'), (interrupted, 'unknown')]:
                status, reply = api(runtime, '/api/bridge/jobs/status?id=' + job)
                if previous and status == 409:
                    check(reply['error']['code'] == 'JOB_STATE_UNKNOWN', 'old service lost the v1 receipt')
                else:
                    check(status == (200 if expected == 'completed' else 409) and reply['data']['id'] == job
                          and reply['data']['status'] == expected, 'rollback lost known job state')
        with packaged_service(upgrade, recovery, recovery_env, 're-upgrade'):
            exe = upgrade / 'bin/wla.exe'
            for key_name, job, code in [('once', completed, 0), ('interrupted', interrupted, 6)]:
                doc = contract(exe, recovery, recovery_env, ['jobs', 'get', '--request-id', key_name], code)
                check(doc['data']['id'] == job and doc['data']['opsExecuted'] == 1, 'v1 job lost after re-upgrade')
            check((recovery / 'once.txt').read_bytes() == b'onceonce', 'rollback replayed an operation')
        print('PASS downgrade and re-upgrade: completed and interrupted v1 receipts preserved')
        with closing(sqlite3.connect(database)) as db:
            check(db.execute('PRAGMA integrity_check').fetchall() == [('ok',)], 'database corruption')
            check(db.execute('SELECT value FROM meta_kv WHERE key=?', (key,)).fetchone() == (value,),
                  'legacy receipt changed')
        print('PASS SQLite: integrity and receipt retention')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('zip', type=Path)
    parser.add_argument('--previous-zip', type=Path)
    parser.add_argument('--require-guides', action='store_true')
    args = parser.parse_args()
    lifecycle(args.zip, args.previous_zip, args.require_guides)
