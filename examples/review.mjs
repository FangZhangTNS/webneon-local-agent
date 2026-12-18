import { spawnSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';

function call(...args) {
  const proc = spawnSync(process.env.WLA_EXE || 'wla', ['--contract', 'v1', '--non-interactive', ...args],
    { encoding: 'utf8', maxBuffer: 32 * 1024 * 1024, windowsHide: true });
  if (proc.error) throw proc.error;
  const doc = JSON.parse(proc.stdout);
  if (proc.status !== 0 || !doc.ok) {
    console.error(doc.error.code, doc.error.nextAction);
    process.exit(proc.status || 1);
  }
  return doc.data;
}

const key = process.argv[2] ?? randomUUID();
console.error('requestId:', key);
if (process.argv.length === 2) {
  const account = process.env.WLA_EXAMPLE_ACCOUNT?.trim();
  const pin = account ? ['--account', account] : [];
  const ready = call('doctor', '--ready', '--preset', 'review', ...pin);
  if (!ready.ready || !ready.accountId || !ready.profileId || (account && ready.accountId !== account)) {
    throw new Error('Check account readiness');
  }
  call('run', '--preset', 'review', '--account', ready.accountId, '--budget', '20m', '--async', '--request-id', key,
    'Read README.md and summarize the setup steps.');
}
const job = call('jobs', 'wait', '--request-id', key, '--wait-timeout', '2m');
console.log(job.result.summary || job.result.lastReply);
