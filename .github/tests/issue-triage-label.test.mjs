// Tests for .github/workflows/issue-triage-label.yaml and .github/workflows/issue-queue-triage.md.
// Run with: node .github/tests/issue-triage-label.test.mjs
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { fakeCore, inlineScript, runScript } from './inline-script.mjs';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', '..');
const source = inlineScript('.github/workflows/issue-triage-label.yaml');

/** Extracts the embedded Python script for the `Label and comment` step of issue-queue-triage.md. */
function extractQueueIssuePython() {
  const md = fs.readFileSync(path.join(root, '.github/workflows/issue-queue-triage.md'), 'utf8');
  const match = md.match(/- name: Label and comment[\s\S]*?run: \|\n([\s\S]*?)\n\s+PY\n/);
  assert.ok(match, 'could not locate Label and comment Python block in issue-queue-triage.md');
  const lines = match[1].split('\n');
  const pyStart = lines.findIndex(l => l.includes("python3 - <<'PY'"));
  assert.ok(pyStart >= 0, 'could not locate python3 heredoc start');
  const bodyLines = lines.slice(pyStart + 1);
  const nonEmpty = bodyLines.filter(l => l.trim() !== '');
  const indent = Math.min(...nonEmpty.map(l => l.match(/^ */)[0].length));
  return bodyLines.map(l => l.slice(indent)).join('\n');
}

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

/** Runs the extracted queue-issue Python script against a stubbed `gh` CLI. */
function runQueueIssueScript({ liveIssues, selectedIds, items }) {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'kyverno-triage-test-'));
  try {
    const factsFile = path.join(tmp, 'facts.json');
    const agentOutput = path.join(tmp, 'agent-output.json');
    const summaryFile = path.join(tmp, 'summary.md');
    const ghLog = path.join(tmp, 'gh-calls.log');
    const liveFile = path.join(tmp, 'live.json');
    const binDir = path.join(tmp, 'bin');
    fs.mkdirSync(binDir);

    fs.writeFileSync(factsFile, JSON.stringify(selectedIds.map(issue => ({ issue }))));
    fs.writeFileSync(agentOutput, JSON.stringify({ items }));
    fs.writeFileSync(liveFile, JSON.stringify(liveIssues));
    fs.writeFileSync(summaryFile, '');
    fs.writeFileSync(ghLog, '');

    const fakeGh = path.join(binDir, 'gh');
    fs.writeFileSync(
      fakeGh,
      `#!/usr/bin/env python3
import json, os, sys
args = sys.argv[1:]
with open(${JSON.stringify(ghLog)}, "a") as f:
    f.write(json.dumps(args) + "\\n")
if args[0] == "api" and args[1].startswith("repos/"):
    n = args[1].rsplit("/", 1)[-1]
    with open(${JSON.stringify(liveFile)}) as f:
        live = json.load(f)
    if n not in live:
        sys.exit(1)
    print(json.dumps(live[n]))
elif args[:2] == ["issue", "edit"] or args[:2] == ["issue", "comment"]:
    pass
else:
    sys.exit(1)
`,
      { mode: 0o755 },
    );

    const pySource = extractQueueIssuePython();
    const stdout = execFileSync('python3', ['-c', pySource], {
      env: {
        ...process.env,
        PATH: `${binDir}:${process.env.PATH}`,
        GITHUB_REPOSITORY: 'kyverno/kyverno',
        FACTS_FILE: factsFile,
        GH_AW_AGENT_OUTPUT: agentOutput,
        GITHUB_STEP_SUMMARY: summaryFile,
        GH_AW_SAFE_OUTPUTS_STAGED: 'false',
      },
      encoding: 'utf8',
    });
    const calls = fs
      .readFileSync(ghLog, 'utf8')
      .trim()
      .split('\n')
      .filter(Boolean)
      .map(line => JSON.parse(line));
    const edits = calls.filter(c => c[0] === 'issue' && c[1] === 'edit');
    const comments = calls.filter(c => c[0] === 'issue' && c[1] === 'comment');
    return { stdout, edits, comments };
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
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

test('EXEMPT labels stay aligned across config and workflows', () => {
  const config = JSON.parse(fs.readFileSync(path.join(root, '.github/issue-management.json'), 'utf8'));
  const openedExemptMatches = [...source.matchAll(/EXEMPT = new Set\(\[([\s\S]*?)\]\)/g)];
  assert.equal(openedExemptMatches.length, 1);
  const openedExempt = [...openedExemptMatches[0][1].matchAll(/'([^']+)'/g)].map(m => m[1]);
  assert.deepEqual(openedExempt, config.exempt_labels);

  const triageMd = fs.readFileSync(path.join(root, '.github/workflows/issue-queue-triage.md'), 'utf8');
  const mdExemptMatches = [...triageMd.matchAll(/^\s*EXEMPT = (\[[^\]]+\])/gm)];
  assert.equal(mdExemptMatches.length, 2, 'expected EXEMPT list in both queue-issue and facts jobs');
  for (const match of mdExemptMatches) {
    assert.deepEqual(JSON.parse(match[1]), config.exempt_labels);
  }
  assert.match(triageMd, /--search",\s*f"sort:created-desc label:triage \{skip\}"/);
  assert.match(triageMd, /not any\(name\.startswith\("triage:"\) for name in lbls\)/);
});

test('queue-issue swaps triage for queue atomically and skips cleared or triage:* issues', () => {
  const res = runQueueIssueScript({
    selectedIds: [10, 11, 12, 13],
    liveIssues: {
      10: { state: 'open', labels: [{ name: 'bug' }, { name: 'triage' }] },
      11: { state: 'open', labels: [{ name: 'bug' }] },
      12: { state: 'open', labels: [{ name: 'triage' }, { name: 'triage:custom' }] },
      13: { state: 'open', labels: [{ name: 'triage' }, { name: 'hold' }] },
    },
    items: [
      { type: 'queue_issue', issue: '10', queue: 'triage:needs-repro', reason: 'Repro needed.' },
      { type: 'queue_issue', issue: '11', queue: 'triage:decision', reason: 'Cleared meanwhile.' },
      { type: 'queue_issue', issue: '12', queue: 'triage:decision', reason: 'Has custom triage:* label.' },
      { type: 'queue_issue', issue: '13', queue: 'triage:decision', reason: 'Exempt meanwhile.' },
    ],
  });

  assert.deepEqual(res.edits, [
    ['issue', 'edit', '10', '-R', 'kyverno/kyverno', '--add-label', 'triage:needs-repro', '--remove-label', 'triage'],
  ]);
  assert.equal(res.comments.length, 1);
  assert.equal(res.comments[0][2], '10');
  assert.match(res.stdout, /- labelled #10 `triage:needs-repro`/);
  assert.match(res.stdout, /- skipped: #11 already left triage/);
  assert.match(res.stdout, /- skipped: #12 was queued or exempted meanwhile/);
  assert.match(res.stdout, /- skipped: #13 was queued or exempted meanwhile/);
});
