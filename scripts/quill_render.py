"""Opt-in Windows diagnostic for a new single-tab Quill worker. Requires pywin32.

Call prime_quill before dispatch, then use the same fresh slot and profile. The
caller owns the returned binding and must release it if dispatch is abandoned.
No prompt, attachment or submission is sent by this module.
"""
import ctypes
import json
import threading
import time

from reliability_probe import Stop, TOKEN, cli, require


def inside(rect, work):
    x, y, right, bottom = rect
    return work[0] <= x < right <= work[2] and work[1] <= y < bottom <= work[3]


def check_page(page, binding):
    require(all(page.get(k) == binding[k] for k in ('generation', 'tabId', 'windowId', 'actualAuthUser')),
            'SLOT_CHANGED')
    require(page.get('alive') and not any(page.get(k) for k in ('captcha', 'signedOut', 'chatId')) and
            all(page.get(k) == 0 for k in ('userCount', 'respCount', 'modelCount')), 'WORKER_PAGE_CHANGED')
    d = page['diagnostics']
    require(d.get('quill') and d.get('nativeRender') and d.get('documentFocused') is False and
            d.get('previews') == d.get('dialogs') == 0 and d.get('readyState') == 'complete' and
            (d.get('editorLength') == 0 or d.get('probeDraft') is True), 'EDITOR_CHANGED')
    return d


def check_render(before, visible, after):
    require(before['visibility'] == after['visibility'] == 'hidden' and visible['visibility'] == 'visible',
            'WORKER_WINDOW_VISIBLE')
    for sample in (before, visible, after):
        require(sample.get('taskSelected') and not sample.get('chatSelected') and
                sample['scheduling'].get('failedScripts') == 0 and
                sample['editorLength'] == before['editorLength'] and
                all(sample['nativeRender'][k] == before['nativeRender'][k] for k in ('mount', 'startMs')),
                'EDITOR_CHANGED')
    render = visible['nativeRender']
    require(render.get('intersecting') and all(render.get(k) for k in ('frameMs', 'resizeMs', 'intersectionMs'))
            and visible['paint'].get('timelineMs') and visible['paint'].get('contentMs')
            and visible['paint']['contentMs'] == after['paint'].get('contentMs'), 'QUILL_RENDER_PENDING')


def check_idle(exe):
    require(cli(exe, 'ps')['count'] == cli(exe, 'jobs', 'list', '--status', 'running')['count'] == 0, 'JOB_BUSY')


def prime_quill(profile, slot, auth_user, emit, exe='wla'):
    import win32api as api
    import win32con as con
    import win32gui as gui
    import win32process as proc

    require(TOKEN.fullmatch(slot) and TOKEN.fullmatch(profile) and type(auth_user) is int and auth_user >= 0,
            'BAD_BINDING')

    def rpc(method, **params):
        payload = dict(method=method, params=dict(profileId=profile, **params), timeoutMs=45000)
        return cli(exe, 'api', 'POST', '/api/ext/rpc', json.dumps(payload), timeout=50)['data']

    def handles():
        found = set()

        def visit(hwnd, _):
            if gui.IsWindowVisible(hwnd) and gui.GetClassName(hwnd) == 'Chrome_WidgetWin_1' and 'Google Chrome' in gui.GetWindowText(hwnd):
                found.add(hwnd)
            return True
        gui.EnumWindows(visit, None)
        return found

    def window(state):
        owned = [w for w in rpc('windows.summary')['windows'] if w['isWorkerWindow']]
        require(len(owned) == 1 and owned[0]['id'] == opened['windowId'] and not owned[0]['focused'] and
                owned[0]['state'] == state and owned[0]['tabCount'] == 1, 'WORKER_WINDOW_CHANGED')

    def sample(phase):
        d = check_page(call('worker.inspect'), opened)
        emit(dict(phase=phase, nativeRender=d['nativeRender'], scheduling=d['scheduling'],
                  paint={k: v for k, v in d['paint'].items() if k != 'slowScripts'},
                  visibility=d['visibility'], taskSelected=d['taskSelected'], editorLength=d['editorLength'],
                  documentFocused=d['documentFocused'], dimensions=[d['innerWidth'], d['innerHeight']]))
        return d

    def call(method, **params):
        return rpc(method, slot=slot, generation=opened['generation'], **params)

    ping = rpc('ping')
    require(ping['buildId'] == cli(exe, 'version')['expectedExtensionBuildId'] and not ping['slots'] and
            not ping['workerWindowIds'] and not ping['warmPoolCount'], 'WORKER_NOT_IDLE')
    check_idle(exe)
    dpi = ctypes.windll.user32.SetThreadDpiAwarenessContext
    dpi.argtypes, dpi.restype = [ctypes.c_void_p], ctypes.c_void_p
    old_dpi = dpi(-4)
    require(old_dpi, 'DPI_UNAVAILABLE')
    opened = None
    passed = False
    try:
        monitors = [api.GetMonitorInfo(m[0]) for m in api.EnumDisplayMonitors()]
        secondary = [m['Work'] for m in monitors if not m['Flags'] and m['Monitor'][:2] == m['Work'][:2]]
        require(len(secondary) == 1, 'SECONDARY_DISPLAY_AMBIGUOUS')
        work = secondary[0]
        l, t, r, b = work
        require(r-l >= 1024 and b-t >= 630, 'SECONDARY_DISPLAY_TOO_SMALL')
        baseline = handles()
        started = time.monotonic()
        opened = rpc('worker.open', slot=slot, authUser=auth_user, freshWorker=True, windowState='minimized')
        elapsed = round((time.monotonic()-started)*1000)
        require(opened.get('ownsWindow') and not opened.get('reused') and not opened.get('chatId') and
                opened.get('actualAuthUser') == auth_user and opened.get('slot') == slot and
                opened.get('generation') and opened.get('windowState') == 'minimized', 'SLOT_CHANGED')
        window('minimized')
        new = handles() - baseline
        require(len(new) == 1, 'AMBIGUOUS_WORKER')
        hwnd = next(iter(new))
        pid = proc.GetWindowThreadProcessId(hwnd)[1]
        require(any(gui.IsWindow(h) and proc.GetWindowThreadProcessId(h)[1] == pid for h in baseline), 'UNKNOWN_HOST')

        def same_window():
            return (gui.IsWindow(hwnd) and proc.GetWindowThreadProcessId(hwnd)[1] == pid and
                    gui.GetClassName(hwnd) == 'Chrome_WidgetWin_1' and 'Gemini' in gui.GetWindowText(hwnd))

        sample('baseline')
        prep = call('worker.prepareNeon', maxAttempts=18)
        require(prep.get('ready') and prep.get('isNeon') and prep.get('isTaskMode') and
                all(prep.get(k) == opened[k] for k in ('generation', 'windowId', 'tabId')), 'TASK_NOT_READY')
        before = sample('minimized')
        require(before['visibility'] == 'hidden' and before['taskSelected'] and not before['chatSelected'] and
                before['scheduling'].get('failedScripts') == 0, 'QUILL_NOT_READY')
        window('minimized')
        require(same_window() and gui.IsIconic(hwnd) and handles()-baseline == new, 'AMBIGUOUS_WORKER')
        _, _, mi, ma, _ = gui.GetWindowPlacement(hwnd)
        gui.SetWindowPlacement(hwnd, (0, con.SW_SHOWMINNOACTIVE, mi, ma, (l+38, t+19, r-38, b-19)))
        fg = gui.GetForegroundWindow()
        require(fg and fg != hwnd and gui.IsIconic(hwnd) and inside(gui.GetWindowPlacement(hwnd)[4], work),
                'SECONDARY_DISPLAY_UNVERIFIED')
        done, interrupted = threading.Event(), threading.Event()
        other_switches = []

        def guard():
            until = time.monotonic() + 3
            last = fg
            while not done.wait(.01) and time.monotonic() < until:
                current = gui.GetForegroundWindow()
                if current == hwnd or not same_window():
                    interrupted.set()
                    break
                if current and current != last:
                    other_switches.append(time.monotonic())
                    last = current
            if same_window() and not gui.IsIconic(hwnd):
                gui.ShowWindow(hwnd, con.SW_SHOWMINNOACTIVE)

        watcher = threading.Thread(target=guard)
        shown = time.monotonic()
        watcher.start()
        try:
            gui.ShowWindow(hwnd, con.SW_SHOWNOACTIVATE)
            require(inside(gui.GetWindowRect(hwnd), work) and gui.GetForegroundWindow() != hwnd, 'WINDOW_CHANGED')
            window('normal')
            for offset in (.5, 2.5):
                require(not interrupted.wait(max(0, shown+offset-time.monotonic())), 'FOREGROUND_CHANGED')
                visible = sample('normal')
            watcher.join(3.2)
        finally:
            done.set()
            watcher.join(1)
            if same_window() and not gui.IsIconic(hwnd):
                gui.ShowWindow(hwnd, con.SW_SHOWMINNOACTIVE)
        duration = round((time.monotonic()-shown)*1000)
        time.sleep(.25)
        window('minimized')
        after = sample('minimizedAgain')
        require(not interrupted.is_set() and same_window() and gui.IsIconic(hwnd) and gui.GetForegroundWindow() != hwnd,
                'FOREGROUND_CHANGED')
        check_render(before, visible, after)
        passed = True
        return dict(openMs=elapsed, displayMs=duration, otherSwitches=len(other_switches),
                    **{k: opened[k] for k in ('generation', 'windowId', 'tabId')})
    finally:
        dpi(old_dpi)
        if not passed and opened and opened.get('generation') and opened.get('ownsWindow') and opened.get('reused') is False and opened.get('slot') == slot:
            window('minimized')
            check_page(call('worker.inspect'), opened)
            result = call('worker.close', recycle=False)
            require(result.get('closed') and result.get('tabId') == opened['tabId'], 'CLEANUP_UNVERIFIED')
