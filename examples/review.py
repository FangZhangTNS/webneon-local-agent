"""Run from a workspace containing README.md. Pass a saved request ID to observe only."""

import json
import os
import subprocess
import sys
import uuid


def call(*args):
    proc = subprocess.run([os.getenv('WLA_EXE', 'wla'), '--contract', 'v1', '--non-interactive', *args],
                          stdout=subprocess.PIPE, check=False)
    doc = json.loads(proc.stdout)
    if proc.returncode or not doc['ok']:
        error = doc['error']
        print(error['code'], error['nextAction'], file=sys.stderr)
        raise SystemExit(proc.returncode or 1)
    return doc['data']


sys.stdout.reconfigure(encoding='utf-8')
sys.stderr.reconfigure(encoding='utf-8', errors='backslashreplace')
key = sys.argv[1] if len(sys.argv) > 1 else str(uuid.uuid4())
print('requestId:', key, file=sys.stderr, flush=True)
if len(sys.argv) == 1:
    account = os.getenv('WLA_EXAMPLE_ACCOUNT', '').strip()
    pin = ['--account', account] if account else []
    ready = call('doctor', '--ready', '--preset', 'review', *pin)
    if (not ready.get('ready') or not ready.get('accountId') or not ready.get('profileId')
            or account and ready['accountId'] != account):
        raise SystemExit('Check account readiness')
    call('run', '--preset', 'review', '--account', ready['accountId'], '--budget', '20m', '--async', '--request-id', key,
         'Read README.md and summarize the setup steps.')
job = call('jobs', 'wait', '--request-id', key, '--wait-timeout', '2m')
print(job['result'].get('summary') or job['result']['lastReply'])
