// Tests for the script of .github/workflows/issue-triage-label.yaml and triage state invariants.
// Run with: node .github/tests/issue-triage-label.test.mjs
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { fakeCore, inlineScript, runScript } from './inline-script.mjs';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', '..');
const source = inlineScript('.github/workflows/issue-triage-label.yaml');

async function run({ number = 101, state = 'open', labels = [], pullRequest = false } = {}) {
  const added = [];
  const core = fakeCore();
  const github = {
    rest: {
      issues: {
        get: async a => {
          assert.equal(a.issue_number, number);
          return {
            data: {
              number,
              state,
              labels: labels.map(name => ({ name })),
              ...(pullRequest ? { pull_request: {} } : {}),
            },
          };
        },
        addLabels: async a => {
          added.push({ issue_number: a.issue_number, labels: a.labels });
        },
      },
    },
  };
  const context = {
    repo: { owner: 'kyverno', repo: 'kyverno' },
    payload: { issue: { number } },
  };
  await runScript(source, { github, core, context });
  return { added, log: core.log, failure: core.failure };
}

test('adds triage to an opened issue with no labels', async () => {
  const r = await run({ labels: [] });
  assert.deepEqual(r.added, [{ issue_number: 101, labels: ['triage'] }]);
});

test('adds triage to an opened issue created with non-triage labels only', async () => {
  const r = await run({ labels: ['bug', 'type:cli'] });
  assert.deepEqual(r.added, [{ issue_number: 101, labels: ['triage'] }]);
});

test('skips an issue that already has triage', async () => {
  const r = await run({ labels: ['bug', 'triage'] });
  assert.deepEqual(r.added, []);
});

test('skips an issue that already has a triage:* queue label', async () => {
  const r = await run({ labels: ['triage:decision'] });
  assert.deepEqual(r.added, []);
});

test('skips an issue that already has an exempt label', async () => {
  const config = JSON.parse(fs.readFileSync(path.join(root, '.github/issue-management.json'), 'utf8'));
  for (const label of config.exempt_labels) {
    const r = await run({ labels: [label] });
    assert.deepEqual(r.added, [], `expected exempt label ${label} to skip adding triage`);
  }
});

test('skips a closed issue or pull request', async () => {
  assert.deepEqual((await run({ state: 'closed', labels: [] })).added, []);
  assert.deepEqual((await run({ pullRequest: true, labels: [] })).added, []);
});

test('EXEMPT labels and queue-triage query stay aligned across config and workflows', () => {
  const config = JSON.parse(fs.readFileSync(path.join(root, '.github/issue-management.json'), 'utf8'));
  for (const label of config.exempt_labels) {
    assert.ok(source.includes(`'${label}'`), `missing exempt label ${label} in issue-triage-label.yaml`);
  }
  const triageMd = fs.readFileSync(path.join(root, '.github/workflows/issue-queue-triage.md'), 'utf8');
  assert.match(triageMd, /--search",\s*f"sort:created-desc label:triage \{skip\}"/);
  assert.match(triageMd, /elif "triage" not in names:/);
  assert.match(triageMd, /"--remove-label",\s*"triage"/);
});
