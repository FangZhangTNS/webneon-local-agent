"""Smoke-test a portable ZIP on Windows with Explorer and WebView2; requires adjacent SHA256SUMS.txt."""

import argparse
import ctypes as ct
import json
import os
import subprocess
import time
from contextlib import contextmanager
from ctypes import wintypes as wt
from pathlib import Path

from test_cli_offline import check, contract, isolated_env
from test_portable import api, portable_directory, unpack


class NotifyIconIdentifier(ct.Structure):
    _fields_ = [('cbSize', wt.DWORD), ('hWnd', wt.HWND), ('uID', wt.UINT), ('guidItem', ct.c_byte * 16)]


if os.name == 'nt':
    find_window = ct.windll.user32.FindWindowExW
    find_window.argtypes = [wt.HWND, wt.HWND, wt.LPCWSTR, wt.LPCWSTR]
    find_window.restype = wt.HWND
    window_pid = ct.windll.user32.GetWindowThreadProcessId
    window_pid.argtypes = [wt.HWND, ct.POINTER(wt.DWORD)]
    window_pid.restype = wt.DWORD
    visible = ct.windll.user32.IsWindowVisible
    visible.argtypes = [wt.HWND]
    visible.restype = wt.BOOL
    icon_rect = ct.windll.shell32.Shell_NotifyIconGetRect
    icon_rect.argtypes = [ct.POINTER(NotifyIconIdentifier), ct.POINTER(wt.RECT)]
    icon_rect.restype = ct.c_long


def stage_window(pid):
    hwnd = None
    owner = wt.DWORD()
    while hwnd := find_window(None, hwnd, 'WebLLMLocalAgentWindowClass', None):
        if window_pid(hwnd, ct.byref(owner)) and owner.value == pid:
            check(not visible(hwnd), 'background desktop became visible')
            return hwnd


def tray_present(hwnd):
    icon = NotifyIconIdentifier(ct.sizeof(NotifyIconIdentifier), hwnd, 1)
    rect = wt.RECT()
    if icon_rect(ct.byref(icon), ct.byref(rect)) < 0:
        return False
    check(rect.right > rect.left and rect.bottom > rect.top, 'empty tray icon rectangle')
    return True


def wait_for(probe, message, process=None, timeout=20):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if process is not None:
            check(process.poll() is None, f'{message}: desktop exited with {process.returncode}')
        if result := probe():
            return result
        time.sleep(0.1)
    raise TimeoutError(message)


def check_health(runtime, process):
    check(process.poll() is None, 'desktop stopped unexpectedly')
    status, doc = api(runtime, '/health')
    data = doc['data']
    check(status == 200 and doc['ok'] and data['status'] == 'ok' and data['pid'] == process.pid
          and data['addr'] == runtime['addr'] and not data['extConnected'] and data['extPort'] == 0,
          'unexpected desktop health or extension listener')


@contextmanager
def background_desktop(cmd, options, runtime_file):
    with subprocess.Popen(cmd, **options) as process:
        try:
            wait_for(runtime_file.is_file, 'missing runtime.json', process)
            runtime = json.loads(runtime_file.read_bytes())
            host, port = runtime['addr'].split(':')
            check(runtime['pid'] == process.pid and Path(runtime['desktopExe']).samefile(cmd[0])
                  and runtime['launchState'] == 'background' and runtime['token'] and not runtime.get('extPort')
                  and host == '127.0.0.1' and 0 < int(port) <= 65535 and int(port) not in (7543, 17325),
                  'unexpected desktop runtime identity')
            check_health(runtime, process)
            try:
                yield process, runtime
                check(process.poll() is None, 'desktop exited before the quit request')
            finally:
                if process.poll() is None:
                    status, doc = api(runtime, '/api/quit', 'POST')
                    check(status == 200 and doc['ok'] and doc['data']['quitting'], 'desktop refused to quit')
                    check(process.wait(timeout=8) == 0, 'desktop shutdown failed')
        finally:
            if process.poll() is None:
                process.kill()
                process.wait(timeout=5)
    check(not runtime_file.exists(), 'desktop left a stale runtime')


def smoke(archive):
    check(os.name == 'nt', 'requires an interactive Windows session with Explorer and WebView2')
    with portable_directory() as tmp:
        folder, home = Path(tmp) / 'app \u6d4b\u8bd5', Path(tmp) / 'user \u6d4b\u8bd5'
        unpack(archive, folder)
        env = isolated_env(home)
        env['PATH'] = str(Path(env['SystemRoot']) / 'System32')
        # The desktop treats --port 0 as unspecified; WLA_PORT=0 asks the OS for a free port.
        env['WLA_PORT'] = '0'
        env['WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS'] = (
            '--disable-background-networking --disable-component-update --no-proxy-server '
            '--host-resolver-rules="MAP * ~NOTFOUND, EXCLUDE 127.0.0.1"')
        data = home / 'data'
        runtime_file = data / 'runtime.json'
        desktop, cli = folder / 'bin/wla-desktop.exe', folder / 'bin/wla.exe'
        cmd = [desktop, '--data-dir', data, '--launch-state', 'background', '--ext-port=-1']
        options = dict(cwd=home, env=env, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                       stderr=subprocess.DEVNULL, creationflags=subprocess.CREATE_NO_WINDOW)
        with background_desktop(cmd, options, runtime_file) as (process, runtime):
            # Both runtime.json and the tray icon can precede WebView2 embedding.
            hwnd = wait_for(lambda: stage_window(process.pid), 'missing hidden stage window', process)
            profile = data / 'webview2-data/EBWebView/Local State'
            wait_for(lambda: profile.is_file() and find_window(hwnd, None, 'Chrome_WidgetWin_0', None),
                     'missing WebView2 profile or native child window', process)
            wait_for(lambda: tray_present(hwnd), 'tray icon 1 not registered', process)
            print('PASS background desktop: hidden window, isolated WebView2, tray icon 1')

            duplicate = subprocess.run(cmd, **options, timeout=8)
            check(duplicate.returncode == 0 and json.loads(runtime_file.read_bytes()) == runtime,
                  'second launch failed or replaced the runtime')
            check_health(runtime, process)
            check(stage_window(process.pid) == hwnd and tray_present(hwnd), 'second launch changed the window or tray')
            print('PASS single instance: same process, hidden window and tray')

            for args in (['init'], ['doctor', '--ready', '--preset', 'review']):
                report = contract(cli, home, env, ['--non-interactive', *args], 3)['data']
                check(report['running'] and not report['ready'] and report['code'] == 'EXT_NOT_CONNECTED'
                      and Path(report['extensionDir']).samefile(folder / 'extension'), f'{args}: wrong readiness')
            jobs = contract(cli, home, env, ['--non-interactive', 'jobs', 'list'])['data']
            check(jobs['count'] == 0 and not (data / 'receipts').exists(), 'unexpected job or receipt')
            print('PASS diagnostics: EXT_NOT_CONNECTED, zero jobs and receipts')
        wait_for(lambda: not tray_present(hwnd), 'tray icon 1 survived shutdown', timeout=5)
    print('PASS shutdown: runtime, tray icon and temporary profile removed')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('zip', type=Path)
    smoke(parser.parse_args().zip)
