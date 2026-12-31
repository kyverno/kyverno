// Tests for the script of .github/workflows/kdp-stale.yaml.
// Run with: node .github/tests/kdp-stale.test.mjs
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { fakeCore, inlineScript, runScript } from './inline-script.mjs';

const source = inlineScript('.github/workflows/kdp-stale.yaml');

const NOW = Date.parse('2026-12-17T00:00:00Z');
const DAY = 24 * 60 * 60 * 1000;
const ago = d => new Date(NOW - d * DAY).toISOString();

const issue = (number, labels = ['kdp-required'], extra = {}) => ({
  number, labels: labels.map(name => ({ name })), user: { login: 'author' },
  created_at: ago(400), ...extra,
});
const labeled = (name, d) => ({ event: 'labeled', label: { name }, created_at: ago(d) });
const commented = (d, user = { login: 'alice', type: 'User' }, body = 'still on it') =>
  ({ event: 'commented', user, body, created_at: ago(d) });

/**
 * @param issues    open issues with kdp-required
 * @param timeline  timeline events by issue number
 * @param folders   names under docs/dev/kdp on the default branch (null: 404)
 * @param pulls     open pull requests, each { number, labels, files }
 */
async function run({ issues = [], timeline = {}, folders = [], pulls = [], dryRun = false, failComment = false }) {
  const writes = [], fileReads = [];
  const core = fakeCore();
  const github = {
    paginate: async (fn, args) => (await fn(args)).data,
    rest: {
      repos: {
        getContent: async a => {
          assert.equal(a.path, 'docs/dev/kdp');
          if (folders === null) throw Object.assign(new Error('Not Found'), { status: 404 });
          return { data: folders.map(name => ({ name, type: name.includes('.') ? 'file' : 'dir' })) };
        },
      },
      pulls: {
        list: async a => {
          assert.equal(a.state, 'open');
          return { data: pulls.map(p => ({ number: p.number, labels: p.labels.map(name => ({ name })) })) };
        },
        listFiles: async a => {
          fileReads.push(a.pull_number);
          return { data: pulls.find(p => p.number === a.pull_number).files.map(filename => ({ filename })) };
        },
      },
      issues: {
        listForRepo: async a => {
          assert.equal(a.labels, 'kdp-required');
          assert.equal(a.state, 'open');
          return { data: issues };
        },
        listEventsForTimeline: async a => ({ data: timeline[a.issue_number] || [] }),
        addLabels: async a => writes.push(['add', a.issue_number, ...a.labels]),
        removeLabel: async a => writes.push(['remove', a.issue_number, a.name]),
        createComment: async a => {
          if (failComment) throw Object.assign(new Error('Bad Gateway'), { status: 502 });
          writes.push(['comment', a.issue_number, a.body]);
        },
      },
    },
  };
  const context = { repo: { owner: 'o', repo: 'r' } };
  const realNow = Date.now;
  const realDry = process.env.DRY_RUN;
  Date.now = () => NOW;
  process.env.DRY_RUN = dryRun ? 'true' : 'false';
  let error = null;
  try {
    await runScript(source, { github, core, context });
  } catch (e) {
    if (!failComment) throw e;
    error = e;
  } finally {
    Date.now = realNow;
    if (realDry === undefined) delete process.env.DRY_RUN; else process.env.DRY_RUN = realDry;
  }
  return { writes, fileReads, log: core.log, failure: core.failure, error };
}
const actions = writes => writes.map(w => (w[0] === 'comment' ? w.slice(0, 2) : w).join(' '));

test('a recent kdp-required label is left alone', async () => {
  const r = await run({ issues: [issue(1)], timeline: { 1: [labeled('kdp-required', 59)] } });
  assert.deepEqual(r.writes, []);
});

test('after 60 idle days the issue is warned and labelled kdp-stale', async () => {
  const r = await run({ issues: [issue(1)], timeline: { 1: [labeled('kdp-required', 60)] } });
  assert.deepEqual(actions(r.writes), ['comment 1', 'add 1 kdp-stale']);
  const body = r.writes[0][2];
  assert.ok(body.startsWith('<!-- kdp-stale -->'));
  assert.ok(body.includes('@author'));
  assert.ok(body.includes('docs/dev/kdp/1-<short-name>/README.md'));
});

test('a recent human comment postpones the warning', async () => {
  const r = await run({ issues: [issue(1)], timeline: { 1: [labeled('kdp-required', 100), commented(10)] } });
  assert.deepEqual(r.writes, []);
});

test('a human comment after the warning clears kdp-stale', async () => {
  const r = await run({
    issues: [issue(1, ['kdp-required', 'kdp-stale'])],
    timeline: { 1: [labeled('kdp-required', 100), labeled('kdp-stale', 40), commented(5)] },
  });
  assert.deepEqual(actions(r.writes), ['remove 1 kdp-stale']);
});

test('30 days after the warning both labels are removed and the issue stays open', async () => {
  const r = await run({
    issues: [issue(1, ['kdp-required', 'kdp-stale'])],
    timeline: { 1: [labeled('kdp-required', 100), labeled('kdp-stale', 30), commented(30, { login: 'github-actions[bot]', type: 'Bot' }, '<!-- kdp-stale -->\nwarn')] },
  });
  assert.deepEqual(actions(r.writes), ['remove 1 kdp-stale', 'remove 1 kdp-required', 'comment 1']);
  assert.ok(r.writes[2][2].includes('stays open'));
});

test('kdp-required added again after a leftover kdp-stale clears kdp-stale', async () => {
  const r = await run({
    issues: [issue(1, ['kdp-required', 'kdp-stale'])],
    timeline: { 1: [labeled('kdp-required', 200), labeled('kdp-stale', 100), labeled('kdp-required', 5)] },
  });
  assert.deepEqual(actions(r.writes), ['remove 1 kdp-stale']);
});

test('a failed warning comment leaves the issue unlabelled for a retry', async () => {
  const r = await run({ issues: [issue(1)], timeline: { 1: [labeled('kdp-required', 61)] }, failComment: true });
  assert.equal(r.error?.status, 502);
  assert.deepEqual(r.writes, []);
});

test('within the grace period nothing changes', async () => {
  const r = await run({
    issues: [issue(1, ['kdp-required', 'kdp-stale'])],
    timeline: { 1: [labeled('kdp-required', 100), labeled('kdp-stale', 29)] },
  });
  assert.deepEqual(r.writes, []);
});

test('bot comments and marked comments do not count as activity', async () => {
  const r = await run({
    issues: [issue(1, ['kdp-required', 'kdp-stale']), issue(2)],
    timeline: {
      1: [labeled('kdp-required', 100), labeled('kdp-stale', 40), commented(5, { login: 'renovate[bot]', type: 'User' })],
      2: [labeled('kdp-required', 90), commented(5, { login: 'kyverno-bot', type: 'User' }, '<!-- kdp-stale -->\nhi')],
    },
  });
  assert.deepEqual(actions(r.writes), ['remove 1 kdp-stale', 'remove 1 kdp-required', 'comment 1', 'comment 2', 'add 2 kdp-stale']);
});

test('a KDP folder on the default branch counts as started and clears kdp-stale', async () => {
  const r = await run({
    issues: [issue(19301, ['kdp-required', 'kdp-stale']), issue(5)],
    folders: ['README.md', '0000-template', '19301-cool-thing'],
    timeline: { 5: [labeled('kdp-required', 10)] },
  });
  assert.deepEqual(actions(r.writes), ['remove 19301 kdp-stale']);
});

test('an open kind/kdp pull request counts as started; other PRs are not read', async () => {
  const r = await run({
    issues: [issue(7)],
    folders: null,
    pulls: [
      { number: 100, labels: ['kind/kdp'], files: ['docs/dev/kdp/7-idea/README.md'] },
      { number: 101, labels: [], files: ['docs/dev/kdp/8-other/README.md'] },
    ],
    timeline: { 7: [labeled('kdp-required', 200)] },
  });
  assert.deepEqual(r.writes, []);
  assert.deepEqual(r.fileReads, [100]);
});

test('no-stale issues and pull requests are skipped', async () => {
  const r = await run({
    issues: [issue(1, ['kdp-required', 'no-stale']), { ...issue(2), pull_request: {} }],
    timeline: { 1: [labeled('kdp-required', 200)], 2: [labeled('kdp-required', 200)] },
  });
  assert.deepEqual(r.writes, []);
  assert.ok(r.log.includes('info: #1: skipped, labelled no-stale'));
});

test('a preview run logs actions without writing', async () => {
  const r = await run({ dryRun: true, issues: [issue(1)], timeline: { 1: [labeled('kdp-required', 61)] } });
  assert.deepEqual(r.writes, []);
  assert.ok(r.log.some(l => l.includes('[preview] #1: add kdp-stale')));
  assert.equal(r.failure, null);
});
