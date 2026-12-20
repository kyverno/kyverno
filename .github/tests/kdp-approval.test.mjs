// Tests for the script of .github/workflows/kdp-approval.yaml.
// Run with: node .github/tests/kdp-approval.test.mjs
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { fakeCore, inlineScript, runScript } from './inline-script.mjs';

const source = inlineScript('.github/workflows/kdp-approval.yaml');
process.env.WRITE_DELAY_MS = '0';

const APPROVERS = '# core maintainers\n@alice\nBob  # lead\n\nrenovate[bot]\n';
const review = (login, state, type = 'User') => ({ state, author: { login, __typename: type } });
const pr = (number, files, { reviews = [], current = null, moreFiles = false } = {}) => ({
  number, headRefOid: `sha${number}`,
  files: { pageInfo: { hasNextPage: moreFiles }, nodes: files.map(path => ({ path })) },
  reviews: { nodes: reviews },
  commits: { nodes: [{ commit: { status: current ? { context: current } : null } }] },
});

/**
 * @param event      'pull_request_target' (uses prs[0]) or 'schedule'
 * @param approvers  contents of .github/KDP_APPROVERS on the default branch (null: missing)
 * @param prs        GraphQL pull request nodes
 * @param restFiles  number -> files from the REST API, for PRs with more than 100 files
 */
async function run({ event = 'schedule', approvers = APPROVERS, prs = [], restFiles = {} }) {
  const core = fakeCore();
  const statuses = [];
  const github = {
    paginate: async (fn, args) => (await fn(args)).data,
    graphql: async (query, vars) => {
      if (query.includes('pullRequest(number')) {
        return { repository: { pullRequest: prs.find(p => p.number === vars.number) } };
      }
      return { repository: { pullRequests: { pageInfo: { hasNextPage: false, endCursor: null }, nodes: prs } } };
    },
    rest: {
      repos: {
        get: async () => ({ data: { default_branch: 'main' } }),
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
        listFiles: async a => ({ data: (restFiles[a.pull_number] || []).map(filename => ({ filename })) }),
      },
    },
  };
  const context = {
    eventName: event, repo: { owner: 'kyverno', repo: 'kyverno' },
    payload: event === 'pull_request_target' ? { pull_request: { number: prs[0].number } } : {},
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
    review('coderabbitai', 'APPROVED', 'Bot'),
    review('renovate[bot]', 'APPROVED', 'Bot'),
    review('alice', 'APPROVED', 'Bot'),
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
