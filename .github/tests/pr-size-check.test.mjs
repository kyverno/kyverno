// Tests for the script of .github/workflows/pr-size-check.yaml.
// Run with: node .github/tests/pr-size-check.test.mjs
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { fakeCore, inlineScript, runScript } from './inline-script.mjs';

const source = inlineScript('.github/workflows/pr-size-check.yaml');
const MARKER = '<!-- pr-size-check -->';
const BOT = 'github-actions[bot]';

const file = (filename, additions, deletions = 0) => ({ filename, additions, deletions });
const comment = (id, body, login = BOT) => ({ id, body, user: { login } });

async function run({ files, labels = [], comments = [], changedFiles = files.length }) {
  const writes = [];
  const core = fakeCore();
  const github = {
    paginate: async (fn, args) => (await fn(args)).data,
    rest: {
      pulls: {
        listFiles: async () => ({ data: files }),
      },
      issues: {
        listComments: async () => ({ data: comments }),
        addLabels: async a => { writes.push(['addLabels', a.labels]); },
        removeLabel: async a => { writes.push(['removeLabel', a.name]); },
        createComment: async a => { writes.push(['createComment', a.body]); },
        updateComment: async a => { writes.push(['updateComment', a.comment_id, a.body]); },
      },
    },
  };
  const context = {
    repo: { owner: 'o', repo: 'r' },
    payload: { pull_request: { number: 1, changed_files: changedFiles, labels: labels.map(name => ({ name })) } },
  };
  await runScript(source, { github, context, core });
  return { writes, core };
}

test('a PR under the limit is left alone', async () => {
  const { writes } = await run({ files: [file('pkg/a.go', 300, 200)] });
  assert.deepEqual(writes, []);
});

test('a PR over the limit gets needs-demo and one comment', async () => {
  const { writes } = await run({ files: [file('pkg/a.go', 400, 101)] });
  assert.deepEqual(writes.map(w => w[0]), ['addLabels', 'createComment']);
  assert.deepEqual(writes[0][1], ['needs-demo']);
  assert.ok(writes[1][1].includes(MARKER));
  assert.ok(writes[1][1].includes('**501**'));
});

test('an up-to-date comment is not posted or edited again', async () => {
  const first = await run({ files: [file('pkg/a.go', 600)] });
  const body = first.writes[1][1];
  const { writes } = await run({ files: [file('pkg/a.go', 600)], labels: ['needs-demo'], comments: [comment(7, body)] });
  assert.deepEqual(writes, []);
});

test('a stale count is updated in place', async () => {
  const { writes } = await run({
    files: [file('pkg/a.go', 900)],
    labels: ['needs-demo'],
    comments: [comment(7, `${MARKER}\nThis PR changes **600** hand-written lines`)],
  });
  assert.equal(writes.length, 1);
  assert.equal(writes[0][0], 'updateComment');
  assert.equal(writes[0][1], 7);
  assert.ok(writes[0][2].includes('**900**'));
});

test('a PR that shrinks under the limit loses needs-demo and its comment is resolved', async () => {
  const { writes } = await run({
    files: [file('pkg/a.go', 10)],
    labels: ['needs-demo'],
    comments: [comment(7, `${MARKER}\nold`)],
  });
  assert.deepEqual(writes[0], ['removeLabel', 'needs-demo']);
  assert.equal(writes[1][0], 'updateComment');
  assert.ok(writes[1][2].includes('within the ~500-line limit'));
});

test('demo-done clears needs-demo and resolves the comment', async () => {
  const { writes } = await run({
    files: [file('pkg/a.go', 600)],
    labels: ['needs-demo', 'demo-done'],
    comments: [comment(7, `${MARKER}\nold`)],
  });
  assert.deepEqual(writes[0], ['removeLabel', 'needs-demo']);
  assert.equal(writes[1][0], 'updateComment');
  assert.ok(writes[1][2].includes('has been demoed'));
});

test('a marker posted by someone else does not suppress the comment', async () => {
  const { writes } = await run({
    files: [file('pkg/a.go', 600)],
    comments: [comment(7, `${MARKER}\nspoofed`, 'someone')],
  });
  assert.deepEqual(writes.map(w => w[0]), ['addLabels', 'createComment']);
});

test('a PR the API cannot list in full is treated as oversized', async () => {
  const { writes } = await run({ files: [file('pkg/a.go', 10)], changedFiles: 3500 });
  assert.deepEqual(writes.map(w => w[0]), ['addLabels', 'createComment']);
  assert.ok(writes[1][1].includes('too many for the GitHub API to list'));
});

test('generated files, go.sum and test fixtures are not counted', async () => {
  const { writes, core } = await run({
    files: [
      file('pkg/client/clientset/x.go', 1000),
      file('api/kyverno/v1/zz_generated.deepcopy.go', 1000),
      file('config/crds/kyverno/x.yaml', 1000),
      file('docs/user/cli/commands/kyverno_apply.md', 1000),
      file('docs/user/cli/crd/index.html', 1000),
      file('charts/kyverno/charts/crds/README.md', 1000),
      file('go.sum', 1000),
      file('test/conformance/chainsaw/x/chainsaw-test.yaml', 1000),
      file('pkg/a.go', 10),
    ],
  });
  assert.deepEqual(writes, []);
  assert.ok(core.log.some(l => l.startsWith('info: 10 hand-written changed lines')));
});

test('Go code under test/ is counted', async () => {
  const { writes } = await run({ files: [file('test/integration/framework/x.go', 501)] });
  assert.deepEqual(writes.map(w => w[0]), ['addLabels', 'createComment']);
});
