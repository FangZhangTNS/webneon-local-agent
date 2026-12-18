"""Load the packaged MV3 extension in disposable Chromium profiles without signing in."""

import argparse
import json
from pathlib import Path
import socket
import subprocess
import time

from playwright.sync_api import sync_playwright

from test_portable import api, check, check_version, isolated_env, portable_directory, unpack


def wait_until(test, stage):
    deadline = time.monotonic() + 15
    while not test():
        check(time.monotonic() < deadline, f'timeout: {stage}')
        time.sleep(0.1)


def check_page(page, extension, language):
    if language == 'en':
        label, send, stop, quota = 'Describe your task', 'Send', 'Stop generating', 'Quota exceeded'
    else:
        label, send = '\u63cf\u8ff0\u4f60\u7684\u4efb\u52a1', '\u53d1\u9001'
        stop, quota = '\u505c\u6b62\u751f\u6210', '\u989d\u5ea6\u5df2\u7528\u5b8c'
    page.set_content(f'<html lang="{language}"><body><input-area-v2>'
                     f'<div role="textbox" contenteditable="true" aria-label="{label}" style="width:600px;height:65px"></div>'
                     f'<button aria-label="{send}">{send}</button><bard-mode-switcher>Neon</bard-mode-switcher>'
                     '</input-area-v2></body></html>')
    for script in ['dom_contracts.js', 'dom_adapter.js']:
        page.add_script_tag(path=extension / script)
    actual = page.evaluate('''([stop, quota]) => {
        const adapter = window[Symbol.for('wla.rt.v1')].domAdapter;
        const probe = adapter.probeGeminiTab(), gate = adapter.sendGate();
        const button = document.createElement('button');
        button.setAttribute('aria-label', stop);
        button.innerText = stop;
        document.querySelector('input-area-v2').append(button);
        const stopped = adapter.pollWorker(false).hasStop;
        button.remove();
        const alerts = [];
        for (const role of ['dialog', 'status', 'alert', 'banner']) {
            const node = document.createElement('div');
            if (role === 'banner') node.className = 'quota-banner';
            else node.setAttribute('role', role);
            node.innerText = quota;
            document.body.append(node);
            alerts.push(adapter.pollWorker(false).alerts[0]);
            node.remove();
        }
        return [probe.signedIn, probe.layout, probe.isNeon, gate.ok, stopped, alerts];
    }''', [stop, quota])
    check(actual == [True, 'input-v2', True, True, True, ['QUOTA_EXHAUSTED'] * 4], f'page {language}: {actual}')


def check_profiles(work, extension, runtime, version):
    def verified():
        status = api(runtime, '/api/ext/status')[1]['data']
        return (status['connected'] and status['serverBuildId'] == version['buildId'] and
                any(p.get('buildVerified') and p.get('buildId') == version['expectedExtensionBuildId']
                    for p in status.get('profiles', [])))

    with sync_playwright() as pw:
        for ui in ['en-US', 'zh-CN']:
            context = pw.chromium.launch_persistent_context(
                str(work / ui), channel='chromium', locale=ui, headless=True, timeout=20000,
                args=['--disable-background-networking', '--disable-sync', '--no-first-run', '--lang=' + ui,
                      '--disable-extensions-except=' + str(extension), '--load-extension=' + str(extension)])
            try:
                context.route('**/*', lambda route: route.abort() if route.request.url.startswith(('http:', 'https:'))
                              else route.continue_())
                worker = (context.service_workers or [context.wait_for_event('serviceworker', timeout=12000)])[0]
                popup = context.new_page()
                popup.goto(worker.url.rsplit('/', 1)[0] + '/popup.html', timeout=10000)
                languages = popup.evaluate('[chrome.i18n.getUILanguage(), document.documentElement.lang]')
                check(all(v.startswith(ui[:2]) for v in languages), f'popup language: {languages}')
                popup.locator('#err').filter(has_text='Start WebNeon.cmd').wait_for(state='visible', timeout=15000)
                check('wla serve' not in popup.locator('#err').text_content(), 'headless desktop guidance')
                reply = popup.evaluate('port => chrome.runtime.sendMessage({type:"set_port", port})', runtime['extPort'])
                check(reply['ok'] and reply['port'] == runtime['extPort'], 'extension port mismatch')
                wait_until(verified, 'MV3 build verification')
                for language in ['en', 'zh']:
                    page = context.new_page()
                    check_page(page, extension, language)
                    page.close()
                    print('PASS', ui, language, 'MV3 handshake, synthetic page, stop and four quota notices')
                check(api(runtime, '/api/bridge/jobs')[1]['data']['count'] == 0, 'unexpected job')
            finally:
                context.close()
            wait_until(lambda: not api(runtime, '/api/ext/status')[1]['data']['connected'], 'profile disconnect')


def run(archive):
    # A fresh extension attempts its default port before the popup can select a test service.
    with socket.socket() as guard, portable_directory() as tmp:
        guard.bind(('127.0.0.1', 17325))
        work = Path(tmp)
        package, home = work / 'package', work / 'profile'
        unpack(archive, package)
        env = isolated_env(home)
        version = check_version(package, home, env)
        with socket.socket() as slot:
            slot.bind(('127.0.0.1', 0))
            port = slot.getsockname()[1]
        check(port not in (7543, 17325), 'expected an isolated port')
        cmd = [package / 'bin/wla.exe', 'serve', '--port', '0', '--ext-port', str(port)]
        with subprocess.Popen(cmd, cwd=home, env=env, creationflags=subprocess.CREATE_NO_WINDOW,
                              stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL) as proc:
            try:
                runtime_file = home / 'data/runtime.json'
                wait_until(runtime_file.is_file, 'isolated service startup')
                runtime = json.loads(runtime_file.read_bytes())
                check(runtime['pid'] == proc.pid and runtime['extPort'] == port and runtime['addr'].startswith('127.0.0.1:'),
                      'service identity mismatch')
                check_profiles(work, package / 'extension', runtime, version)
                check(api(runtime, '/api/quit', 'POST')[0] == 200 and proc.wait(timeout=8) == 0, 'service exit')
            finally:
                if proc.poll() is None:
                    proc.kill()
                    proc.wait(timeout=6)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('zip', type=Path)
    run(parser.parse_args().zip.resolve(strict=True))
