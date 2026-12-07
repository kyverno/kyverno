// Tests for the script of .github/workflows/pr-size-check.yaml.
// Run with: node .github/tests/pr-size-check.test.mjs
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { fakeCore, inlineScript, runScript } from './inline-script.mjs';

const source = inlineScript('.github/workflows/pr-size-check.yaml');
const MARKER = '<!-- pr-size-check -->';

const file = (filename, additions, deletions = 0) => ({ filename, additions, deletions });

async function run({ files, labels = [], comments = [] }) {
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
      },
    },
  };
  const context = {
    repo: { owner: 'o', repo: 'r' },
    payload: { pull_request: { number: 1, labels: labels.map(name => ({ name })) } },
  };
  await runScript(source, { github, context, core });
  return { writes, core };
}

test('a PR under the limit is left alone', async () => {
  const { writes } = await run({ files: [file('pkg/a.go', 300, 200)] });
  assert.deepEqual(writes, []);
});

test('a PR that shrinks under the limit loses needs-demo', async () => {
  const { writes } = await run({ files: [file('pkg/a.go', 10)], labels: ['needs-demo'] });
  assert.deepEqual(writes, [['removeLabel', 'needs-demo']]);
});

test('a PR over the limit gets needs-demo and one comment', async () => {
  const { writes } = await run({ files: [file('pkg/a.go', 400, 101)] });
  assert.deepEqual(writes.map(w => w[0]), ['addLabels', 'createComment']);
  assert.deepEqual(writes[0][1], ['needs-demo']);
  assert.ok(writes[1][1].includes(MARKER));
  assert.ok(writes[1][1].includes('**501**'));
});

test('the comment is not posted twice', async () => {
  const { writes } = await run({
    files: [file('pkg/a.go', 600)],
    labels: ['needs-demo'],
    comments: [{ body: `${MARKER}\nearlier` }],
  });
  assert.deepEqual(writes, []);
});

test('demo-done clears needs-demo on an oversized PR', async () => {
  const { writes } = await run({ files: [file('pkg/a.go', 600)], labels: ['needs-demo', 'demo-done'] });
  assert.deepEqual(writes, [['removeLabel', 'needs-demo']]);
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
