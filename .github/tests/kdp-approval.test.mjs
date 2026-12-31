// Tests for the script of .github/workflows/kdp-approval.yaml.
// Run with: node .github/tests/kdp-approval.test.mjs
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { fakeCore, inlineScript, runScript } from './inline-script.mjs';

const source = inlineScript('.github/workflows/kdp-approval.yaml');
process.env.WRITE_DELAY_MS = '0';

const APPROVERS = '# core maintainers\n@alice\nBob  # lead\n\nrenovate[bot]\n';
const review = (login, state, { type = 'User', oid = null, at = null } = {}) => ({ state, oid, at, author: { login, __typename: type } });
const pr = (number, files, { reviews = [], current = null, moreFiles = false, moreReviews = false, sha = `sha${number}`, renamed = [], currentOid = null } = {}) => ({
  number, headRefOid: sha, baseRefOid: 'basesha',
  files: { pageInfo: { hasNextPage: moreFiles }, nodes: [...files.map(path => ({ path, changeType: 'MODIFIED' })), ...renamed.map(path => ({ path, changeType: 'RENAMED' }))] },
  reviews: { pageInfo: { hasPreviousPage: moreReviews }, nodes: reviews.map((r, i) => ({ state: r.state, submittedAt: r.at ?? new Date(Date.UTC(2026, 0, 1, 0, i)).toISOString(), author: r.author, commit: { oid: r.oid ?? sha } })) },
  commits: { nodes: [{ commit: { oid: currentOid ?? sha, status: current ? { context: current } : null } }] },
});

/**
 * @param event      'pull_request_target' (uses prs[0]) or 'schedule'
 * @param approvers  contents of .github/KDP_APPROVERS on the default branch (null: missing)
 * @param prs        GraphQL pull request nodes
 * @param restFiles  number -> files from the REST API, for PRs with more than 100 files
 */
async function run({ event = 'schedule', approvers = APPROVERS, prs = [], restFiles = {}, restReviews = {}, associated = [], movedHeads = {}, payload = {}, listedFiles = {}, restHead = {}, trees = {} }) {
  const core = fakeCore();
  const statuses = [];
  const github = {
    paginate: async (fn, args, map) => { const res = await fn(args); return map ? map(res) : res.data; },
    graphql: async (query, vars) => {
      if (query.includes('pullRequest(number')) {
        const node = prs.find(p => p.number === vars.number);
        return { repository: { pullRequest: movedHeads[vars.number] ? { ...node, headRefOid: movedHeads[vars.number] } : node } };
      }
      return { repository: { pullRequests: { pageInfo: { hasNextPage: false, endCursor: null }, nodes: prs } } };
    },
    rest: {
      git: {
        getTree: async a => {
          assert.equal(a.recursive, 'true');
          const t = trees[a.tree_sha];
          if (t === 'truncated') return { data: { truncated: true, tree: [] } };
          return { data: { truncated: false, tree: Object.entries(t || {}).map(([path, v]) => {
            const [sha, mode = '100644'] = v.split('@');
            return { path, sha, mode, type: 'blob' };
          }) } };
        },
      },
      repos: {
        get: async () => ({ data: { default_branch: 'main' } }),
        compareCommitsWithBasehead: async a => {
          const [base, head] = a.basehead.split('...');
          assert.equal(base, 'basesha');
          const node = prs.find(p => p.headRefOid === head);
          const files = restFiles[node.number] || [];
          return { data: { merge_base_commit: { sha: 'mergebase' }, files: (typeof files === 'number' ? Array.from({ length: files }, (_, i) => `f${i}`) : files).map(f => (typeof f === 'string' ? { filename: f } : f)) } };
        },
        getContent: async a => {
          assert.equal(a.ref, 'main');
          assert.equal(a.path, '.github/KDP_APPROVERS');
          if (approvers === null) throw Object.assign(new Error('Not Found'), { status: 404 });
          return { data: { content: Buffer.from(approvers).toString('base64'), encoding: 'base64' } };
        },
        createCommitStatus: async a => {
          assert.equal(a.context, 'KDP approval');
          statuses.push({ sha: a.sha, state: a.state, description: a.description });
        },
      },
      pulls: {
        listReviews: async a => ({ data: restReviews[a.pull_number] || [] }),
        unusedListFiles: async a => {
          const files = listedFiles[a.pull_number] || [];
          return { data: (typeof files === 'number' ? Array.from({ length: files }, (_, i) => `g${i}`) : files).map(f => (typeof f === 'string' ? { filename: f } : f)) };
        },
        get: async a => ({ data: { head: { sha: restHead[a.pull_number] || prs.find(p => p.number === a.pull_number).headRefOid } } }),
        list: async a => {
          assert.equal(a.state, 'open');
          return { data: associated };
        },
      },
    },
  };
  const context = {
    eventName: event, repo: { owner: 'kyverno', repo: 'kyverno' },
    payload: event === 'pull_request_target' ? { pull_request: { number: prs[0].number }, ...payload } : payload,
  };
  await runScript(source, { github, context, core, Buffer, process });
  return { statuses, log: core.log };
}

const KDP = 'docs/dev/kdp/123-idea/README.md';

test('a pull request without KDP changes gets success', async () => {
  const { statuses } = await run({ prs: [pr(1, ['pkg/engine/x.go'])] });
  assert.deepEqual(statuses, [{ sha: 'sha1', state: 'success', description: 'No KDP changes' }]);
});

test('a KDP pull request without approvals is pending', async () => {
  const { statuses } = await run({ prs: [pr(1, [KDP])] });
  assert.equal(statuses[0].state, 'pending');
  assert.match(statuses[0].description, /Needs an approval from a KDP approver/);
});

test('an approval from a listed approver succeeds, case-insensitively', async () => {
  const { statuses } = await run({ prs: [pr(1, [KDP], { reviews: [review('BOB', 'APPROVED')] })] });
  assert.deepEqual(statuses[0], { sha: 'sha1', state: 'success', description: 'Approved by KDP approver @BOB' });
});

test('an approval from someone not listed does not count', async () => {
  const { statuses } = await run({ prs: [pr(1, [KDP], { reviews: [review('carol', 'APPROVED')] })] });
  assert.equal(statuses[0].state, 'pending');
});

test('bot approvals never count, even when listed', async () => {
  const { statuses } = await run({ prs: [pr(1, [KDP], { reviews: [
    review('coderabbitai', 'APPROVED', { type: 'Bot' }),
    review('renovate[bot]', 'APPROVED', { type: 'Bot' }),
    review('alice', 'APPROVED', { type: 'Bot' }),
  ] })] });
  assert.equal(statuses[0].state, 'pending');
});

test('a later dismissal or change request replaces an approval', async () => {
  const { statuses } = await run({ prs: [
    pr(1, [KDP], { reviews: [review('alice', 'APPROVED'), review('alice', 'DISMISSED')] }),
    pr(2, [KDP], { reviews: [review('alice', 'APPROVED'), review('alice', 'CHANGES_REQUESTED')] }),
  ] });
  assert.deepEqual(statuses.map(s => s.state), ['pending', 'pending']);
});

test('comments after an approval keep it', async () => {
  const { statuses } = await run({ prs: [pr(1, [KDP], { reviews: [review('alice', 'APPROVED'), review('alice', 'COMMENTED')] })] });
  assert.equal(statuses[0].state, 'success');
});

test('changes to the approver list and this workflow are gated too', async () => {
  const { statuses } = await run({ prs: [pr(1, ['.github/KDP_APPROVERS']), pr(2, ['.github/workflows/kdp-approval.yaml'])] });
  assert.deepEqual(statuses.map(s => s.state), ['pending', 'pending']);
});

test('without an approver list, KDP pull requests fail', async () => {
  const { statuses } = await run({ approvers: null, prs: [pr(1, [KDP]), pr(2, ['README.md'])] });
  assert.deepEqual(statuses.map(s => s.state), ['failure', 'success']);
});

test('an unchanged status is not written again', async () => {
  const { statuses } = await run({ prs: [pr(1, ['README.md'], { current: { state: 'SUCCESS', description: 'No KDP changes' } })] });
  assert.deepEqual(statuses, []);
});

test('pull requests with more than 100 files are read through the REST API', async () => {
  const { statuses } = await run({ prs: [pr(1, ['a.go'], { moreFiles: true })], restFiles: { 1: ['a.go', KDP] } });
  assert.equal(statuses[0].state, 'pending');
});

test('a pull_request_target run checks only that pull request', async () => {
  const { statuses } = await run({ event: 'pull_request_target', prs: [pr(7, [KDP], { reviews: [review('alice', 'APPROVED')] })] });
  assert.deepEqual(statuses, [{ sha: 'sha7', state: 'success', description: 'Approved by KDP approver @alice' }]);
});

test('an approval of an earlier commit does not count', async () => {
  const { statuses } = await run({ prs: [pr(1, [KDP], { reviews: [review('alice', 'APPROVED', { oid: 'oldsha' })] })] });
  assert.equal(statuses[0].state, 'pending');
});

test('renaming a gated file out of its path still needs approval', async () => {
  const { statuses } = await run({
    prs: [pr(1, [], { renamed: ['docs/old/README.md'] })],
    restFiles: { 1: [{ filename: 'docs/old/README.md', previous_filename: KDP }] },
  });
  assert.equal(statuses[0].state, 'pending');
});

test('pull requests that share a head commit get the strictest status', async () => {
  const { statuses } = await run({ prs: [pr(1, [KDP], { sha: 'same' }), pr(2, ['README.md'], { sha: 'same' })] });
  assert.deepEqual(statuses, [{ sha: 'same', state: 'pending', description: 'Needs an approval from a KDP approver (.github/KDP_APPROVERS)' }]);
});

test('a pull_request_target run also checks open pull requests on the same commit', async () => {
  const { statuses } = await run({
    event: 'pull_request_target',
    prs: [pr(1, ['README.md'], { sha: 'same' }), pr(2, [KDP], { sha: 'same' })],
    associated: [{ number: 2, state: 'open', head: { sha: 'same' } }, { number: 3, state: 'closed', head: { sha: 'same' } }],
  });
  assert.deepEqual(statuses.map(s => s.state), ['pending']);
});

test('more than 100 reviews are read through the REST API', async () => {
  const { statuses } = await run({
    prs: [pr(1, [KDP], { moreReviews: true })],
    restReviews: { 1: [{ state: 'APPROVED', commit_id: 'sha1', user: { login: 'alice', type: 'User' } }] },
  });
  assert.equal(statuses[0].state, 'success');
});

test('a status read from the previous head commit is ignored', async () => {
  const { statuses } = await run({ prs: [pr(1, ['README.md'], { current: { state: 'SUCCESS', description: 'No KDP changes' }, currentOid: 'oldsha' })] });
  assert.deepEqual(statuses, [{ sha: 'sha1', state: 'success', description: 'No KDP changes' }]);
});

test('reviews are ordered by submission time, not by API order', async () => {
  const { statuses } = await run({ prs: [pr(1, [KDP], { reviews: [
    review('alice', 'CHANGES_REQUESTED', { at: '2026-02-01T00:00:00Z' }),
    review('alice', 'APPROVED', { at: '2026-01-01T00:00:00Z' }),
  ] })] });
  assert.equal(statuses[0].state, 'pending');
});

test('a pull request whose head moves before the status is written is skipped', async () => {
  const { statuses } = await run({ prs: [pr(1, ['README.md'])], movedHeads: { 1: 'newsha' } });
  assert.deepEqual(statuses, []);
});

test('a large diff with a gated path in the first 300 files needs approval', async () => {
  const { statuses } = await run({ prs: [pr(1, ['a.go'], { moreFiles: true })], restFiles: { 1: [KDP, ...Array.from({ length: 299 }, (_, i) => `f${i}`)] } });
  assert.equal(statuses[0].state, 'pending');
});

test('beyond the compare limit, the merge base and head trees decide', async () => {
  const base = { 'a.go': '1', [KDP]: 'k1', 'old.go': '2' };
  const gated = await run({ prs: [pr(1, ['a.go'], { moreFiles: true })], restFiles: { 1: 300 },
    trees: { mergebase: base, sha1: { 'a.go': '1', [KDP]: 'k2', 'old.go': '2' } } });
  assert.equal(gated.statuses[0].state, 'pending');
  const deleted = await run({ prs: [pr(2, ['a.go'], { moreFiles: true })], restFiles: { 2: 300 },
    trees: { mergebase: base, sha2: { 'a.go': '1', 'old.go': '2' } } });
  assert.equal(deleted.statuses[0].state, 'pending');
  const clean = await run({ prs: [pr(3, ['a.go'], { moreFiles: true })], restFiles: { 3: 300 },
    trees: { mergebase: base, sha3: { 'a.go': '9', [KDP]: 'k1', 'old.go': '2', 'new.go': '3' } } });
  assert.equal(clean.statuses[0].state, 'success');
});

test('a truncated tree fails closed', async () => {
  const { statuses } = await run({ prs: [pr(1, ['a.go'], { moreFiles: true })], restFiles: { 1: 300 }, trees: { mergebase: 'truncated', sha1: {} } });
  assert.equal(statuses[0].state, 'pending');
});

test('changes to the review event workflow are gated', async () => {
  const { statuses } = await run({ prs: [pr(1, ['.github/workflows/kdp-review-event.yaml'])] });
  assert.equal(statuses[0].state, 'pending');
});

test('a workflow_run matches the reviewed pull request by head branch and repository', async () => {
  const { statuses } = await run({
    event: 'workflow_run',
    payload: { workflow_run: { head_sha: 'mergesha', head_branch: 'feature', head_repository: { full_name: 'fork/kyverno' } } },
    prs: [pr(5, [KDP], { reviews: [review('alice', 'DISMISSED')], current: { state: 'SUCCESS', description: 'Approved by KDP approver @alice' } })],
    associated: [
      { number: 5, state: 'open', head: { sha: 'sha5', ref: 'feature', repo: { full_name: 'fork/kyverno' } } },
      { number: 6, state: 'open', head: { sha: 'other', ref: 'feature', repo: { full_name: 'other/kyverno' } } },
    ],
  });
  assert.deepEqual(statuses.map(s => [s.sha, s.state]), [['sha5', 'pending']]);
});

test('a workflow_run from a review re-checks the open pull requests on that commit', async () => {
  const { statuses } = await run({
    event: 'workflow_run',
    payload: { workflow_run: { head_sha: 'sha5' } },
    prs: [pr(5, [KDP], { reviews: [review('alice', 'DISMISSED')], current: { state: 'SUCCESS', description: 'Approved by KDP approver @alice' } })],
    associated: [{ number: 5, state: 'open', head: { sha: 'sha5' } }, { number: 6, state: 'open', head: { sha: 'other' } }],
  });
  assert.deepEqual(statuses.map(s => [s.sha, s.state]), [['sha5', 'pending']]);
});

test('files beyond the first 100 are read by comparing the base and head commits', async () => {
  const { statuses } = await run({ prs: [pr(1, ['a.go'], { moreFiles: true })], restFiles: { 1: ['a.go', 'b.go'] } });
  assert.equal(statuses[0].state, 'success');
});

test('a mode-only change to a gated path counts in the tree diff', async () => {
  const { statuses } = await run({ prs: [pr(1, ['a.go'], { moreFiles: true })], restFiles: { 1: 300 },
    trees: { mergebase: { [KDP]: 'k1' }, sha1: { [KDP]: 'k1@100755' } } });
  assert.equal(statuses[0].state, 'pending');
});
